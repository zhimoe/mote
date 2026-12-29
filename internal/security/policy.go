package security

import (
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

// Decision is the result of evaluating PolicyEngine on a tool call.
type Decision string

const (
	DecisionAllow Decision = "allow"
	DecisionAsk   Decision = "ask"
	DecisionDeny  Decision = "deny"
)

var dangerousShellSubstrings = []string{
	"rm -rf /",
	"rm -fr /",
	"mkfs.",
	"dd if=",
	":(){:|:&};:",
	"chmod -r 777 /",
	"shutdown ",
	"reboot",
	"rd /s /q",
	"rmdir /s /q",
	"del /f /s /q",
	"diskpart",
	"remove-item -recurse -force",
}

// PolicyEngine evaluates tool calls against permission modes, rules, protected paths, and session grants.
type PolicyEngine struct {
	mu            sync.RWMutex
	modes         map[string]string
	mode          string
	workspace     string
	allowRules    []string
	askRules      []string
	denyRules     []string
	protected     []string
	sessionGrants map[string]map[string]bool
}

func NewPolicyEngine(workspace string, cfg config.PermissionsConfig) *PolicyEngine {
	absWS := ""
	if workspace != "" {
		absWS, _ = filepath.Abs(workspace)
		absWS = resolveCanonicalPath("", absWS)
	}
	mode, err := config.ParsePermissionMode(cfg.Mode)
	if err != nil {
		mode = "plan"
	}
	protected := make([]string, 0, len(cfg.ProtectedPaths))
	for _, p := range cfg.ProtectedPaths {
		protected = append(protected, policyPath(config.ExpandHome(p)))
	}
	return &PolicyEngine{
		modes: map[string]string{}, mode: mode,
		workspace:     absWS,
		allowRules:    slices.Clone(cfg.Allow),
		askRules:      slices.Clone(cfg.Ask),
		denyRules:     slices.Clone(cfg.Deny),
		protected:     protected,
		sessionGrants: make(map[string]map[string]bool),
	}
}

func (p *PolicyEngine) Mode() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.mode
}

func (p *PolicyEngine) SetMode(mode string) error {
	normalized, err := config.ParsePermissionMode(mode)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = normalized
	return nil
}

func (p *PolicyEngine) GrantSession(sessionID, toolName string, args map[string]any) {
	sessionID = strings.TrimSpace(sessionID)
	toolName = strings.TrimSpace(toolName)
	if sessionID == "" || toolName == "" {
		return
	}
	if toolName == "web_fetch" {
		if origins, ok := WebFetchOrigins(args); ok {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.sessionGrants[sessionID] == nil {
				p.sessionGrants[sessionID] = make(map[string]bool)
			}
			for _, origin := range origins {
				p.sessionGrants[sessionID]["web_fetch:origin:"+origin] = true
			}
			return
		}
	}
	if toolName == "browser" {
		if action, _ := args["action"].(string); strings.TrimSpace(action) == "open" {
			if origin, ok := BrowserOrigin(args); ok {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.sessionGrants[sessionID] == nil {
					p.sessionGrants[sessionID] = make(map[string]bool)
				}
				p.sessionGrants[sessionID]["browser:origin:"+origin] = true
				return
			}
		}
	}
	key := grantKey(toolName, args)
	if key == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessionGrants[sessionID] == nil {
		p.sessionGrants[sessionID] = make(map[string]bool)
	}
	p.sessionGrants[sessionID][key] = true
}

// HasSessionGrant reports whether the tool call is covered by a persistent approval in this session.
func (p *PolicyEngine) HasSessionGrant(sessionID, toolName string, args map[string]any) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.hasSessionGrant(sessionID, toolName, args)
}

func (p *PolicyEngine) hasSessionGrant(sessionID, toolName string, args map[string]any) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	grants := p.sessionGrants[sessionID]
	if len(grants) == 0 {
		return false
	}
	if toolName == "web_fetch" {
		if origins, ok := WebFetchOrigins(args); ok {
			for _, origin := range origins {
				if !grants["web_fetch:origin:"+origin] {
					return false
				}
			}
			return true
		}
	}
	if toolName == "browser" {
		if action, _ := args["action"].(string); strings.TrimSpace(action) == "open" {
			if origin, ok := BrowserOrigin(args); ok {
				return grants["browser:origin:"+origin]
			}
			return false
		}
	}
	return grants[grantKey(toolName, args)]
}

func grantKey(name string, args map[string]any) string {
	// Scope non-navigation browser session grants per action (e.g. eval, click,
	// download) while action=="open" navigation grants are scoped by canonical origin above.
	if name == "browser" {
		if action, ok := args["action"].(string); ok {
			action = strings.TrimSpace(action)
			if action != "" && action != "open" {
				return "browser:action:" + action
			}
		}
	}
	b, err := json.Marshal(args, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s:%x", name, sha256.Sum256(b))
}

// WebFetchOrigin normalizes an HTTP(S) URL to its canonical scheme://host[:port]
// origin (dropping default ports 80/443 and trailing hostname dots).
func WebFetchOrigin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", false
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port), true
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]", true
	}
	return scheme + "://" + host, true
}

// BrowserOrigin extracts the canonical HTTP(S) origin when browser arguments
// specify a target URL (such as action="open").
func BrowserOrigin(args map[string]any) (string, bool) {
	raw, _ := args["url"].(string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	return WebFetchOrigin(raw)
}

// WebFetchOrigins returns the sorted unique canonical origins for all URLs in
// web_fetch arguments. It returns ok=false when no URLs are present or any URL
// does not have a valid HTTP(S) origin.
func WebFetchOrigins(args map[string]any) ([]string, bool) {
	urls := extractWebFetchURLs(args)
	if len(urls) == 0 {
		return nil, false
	}
	origins := make([]string, 0, len(urls))
	for _, raw := range urls {
		origin, ok := WebFetchOrigin(raw)
		if !ok {
			return nil, false
		}
		origins = append(origins, origin)
	}
	slices.Sort(origins)
	return slices.Compact(origins), true
}

func extractWebFetchURLs(args map[string]any) []string {
	var urls []string
	if raw, ok := args["url"].(string); ok {
		if u := strings.TrimSpace(raw); u != "" {
			urls = append(urls, u)
		}
	}
	if rawList, ok := args["urls"].([]any); ok {
		for _, item := range rawList {
			if s, ok := item.(string); ok {
				if u := strings.TrimSpace(s); u != "" {
					urls = append(urls, u)
				}
			}
		}
	}
	if rawList, ok := args["urls"].([]string); ok {
		for _, s := range rawList {
			if u := strings.TrimSpace(s); u != "" {
				urls = append(urls, u)
			}
		}
	}
	slices.Sort(urls)
	return slices.Compact(urls)
}

// IsReadOnlyAllowed reports whether a tool with the given risk level is permitted in read-only mode.
func IsReadOnlyAllowed(riskLevel string) bool {
	return riskLevel == protocol.RiskRead
}

// Evaluate determines whether a tool call is allowed, denied, or requires human approval.
func (p *PolicyEngine) Evaluate(sessionID, toolName, riskLevel string, args map[string]any) (Decision, string) {
	return p.EvaluateTool(sessionID, toolName, riskLevel, args, false)
}

// EvaluateTool allows MCP configuration to waive only the mode's default prompt.
func (p *PolicyEngine) EvaluateTool(sessionID, toolName, riskLevel string, args map[string]any, skipDefault bool) (Decision, string) {
	return p.EvaluateMode("", sessionID, toolName, riskLevel, args, skipDefault)
}

func (p *PolicyEngine) SetSessionMode(id, mode string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("session_id required")
	}
	normalized, err := config.ParsePermissionMode(mode)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modes[id] = normalized
	return nil
}

func (p *PolicyEngine) SessionMode(id string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if mode := p.modes[id]; mode != "" {
		return mode
	}
	return p.mode
}

func (p *PolicyEngine) EvaluateMode(mode, sessionID, toolName, riskLevel string, args map[string]any, skipDefault bool) (Decision, string) {
	decision, reason, _ := p.EvaluateModeDetailed(mode, sessionID, toolName, riskLevel, args, skipDefault)
	return decision, reason
}

// EvaluateModeDetailed returns the decision, human-readable reason, and the
// deterministic policy stage/rule that produced it.
func (p *PolicyEngine) EvaluateModeDetailed(mode, sessionID, toolName, riskLevel string, args map[string]any, skipDefault bool) (Decision, string, protocol.PermissionProvenance) {
	provenance := func(stage, rule, detail string) protocol.PermissionProvenance {
		return protocol.PermissionProvenance{Stage: stage, Rule: rule, Detail: detail}
	}
	if _, err := protocol.ParseRiskLevel(riskLevel); err != nil {
		return DecisionDeny, "invalid tool risk", provenance("invalid_risk", "", riskLevel)
	}
	if mode == "" {
		mode = p.SessionMode(sessionID)
	}
	normalized, err := config.ParsePermissionMode(mode)
	if err != nil {
		return DecisionDeny, "invalid permission mode", provenance("invalid_mode", "", mode)
	}
	mode = normalized

	p.mu.RLock()
	defer p.mu.RUnlock()

	shellCmd := shellCommandArg(toolName, args)
	shell := isShellTool(toolName)

	// 1. Protected paths and Git metadata boundary (enforced in auto and plan modes;
	// yolo mode grants full unrestricted access like Claude --dangerously-skip-permissions).
	if mode != "yolo" {
		if riskLevel == protocol.RiskWrite || riskLevel == protocol.RiskExec {
			for _, target := range extractPathArgs(args) {
				if p.isProtectedGitPath(target) {
					return DecisionDeny, "target path is protected: Git metadata (" + target + ")", provenance("protected_path", "builtin:git_metadata", target)
				}
				if p.isProtectedPath(target) {
					return DecisionDeny, "target path is protected: " + target, provenance("protected_path", "", target)
				}
			}
		}
		if shell && shellCmd != "" {
			if why, matched := classifyProtectedGitCommand(shellCmd); matched {
				return DecisionDeny, why, provenance("protected_path", "builtin:git_metadata", why)
			}
		}
	}

	// 2. Catastrophic OS-destroying shell commands are denied in every mode.
	if shell && shellCmd != "" {
		if bad, matched := isDangerousShellCommand(shellCmd); matched {
			return DecisionDeny, "command matches dangerous blocklist: " + bad, provenance("dangerous_command", bad, "")
		}
	}

	// 3. Explicit user-configured deny rules always win.
	if rule, ok := p.matchAnyRule(p.denyRules, toolName, args, false); ok {
		return DecisionDeny, "matched deny rule: " + rule, provenance("deny_rule", rule, "")
	}

	// 4. Hard read-only boundary overrides ask/allow rules for mutating/exec tools.
	if config.IsReadOnlyMode(mode) && !IsReadOnlyAllowed(riskLevel) {
		return DecisionDeny, "plan mode blocks mutating/exec tools", provenance("plan_boundary", "", mode)
	}

	// 5. Explicit user-configured ask rules apply even in yolo mode.
	if rule, ok := p.matchAnyRule(p.askRules, toolName, args, false); ok {
		return DecisionAsk, "matched ask rule: " + rule, provenance("ask_rule", rule, "")
	}

	// 6. Yolo mode grants full unrestricted access.
	if mode == "yolo" {
		return DecisionAllow, "yolo mode", provenance("mode_default", "", "yolo")
	}

	// 7. Sensitive paths and credential-access commands require approval in auto mode.
	if riskLevel == protocol.RiskWrite || riskLevel == protocol.RiskExec {
		for _, target := range extractPathArgs(args) {
			if sensitive, why := p.isSensitivePath(target); sensitive {
				return DecisionAsk, "sensitive file: " + why, provenance("sensitive_path", "", why)
			}
		}
	}
	if shell {
		if why, sensitive := classifyCredentialCommand(shellCmd); sensitive {
			return DecisionAsk, "sensitive command: " + why, provenance("sensitive_command", "", why)
		}
	}

	// 8. Destructive shell commands (git reset --hard, force-push, ...) require
	// approval in auto and are not waived by allow rules.
	if shell && !p.hasSessionGrant(sessionID, toolName, args) {
		if why, destructive := classifyDestructiveCommand(shellCmd); destructive {
			return DecisionAsk, "destructive command: " + why, provenance("destructive_command", "", why)
		}
	}

	// 9. Browser eval and downloads require confirmation in auto mode (unless granted).
	if toolName == "browser" && !p.hasSessionGrant(sessionID, toolName, args) {
		switch args["action"] {
		case "eval":
			return DecisionAsk, "JavaScript can access browser data and network", provenance("browser_guard", "", "eval")
		case "download":
			return DecisionAsk, "browser downloads write files from untrusted origins", provenance("browser_guard", "", "download")
		}
	}

	// 10. Explicit allow rules.
	if rule, ok := p.matchAnyRule(p.allowRules, toolName, args, true); ok {
		return DecisionAllow, "matched allow rule: " + rule, provenance("allow_rule", rule, "")
	}

	// 11. Mode-based evaluation.
	switch mode {
	case "plan":
		if IsReadOnlyAllowed(riskLevel) {
			return DecisionAllow, "plan mode allows read tools", provenance("mode_default", "", "plan")
		}
		return DecisionDeny, "plan mode blocks mutating/exec tools", provenance("plan_boundary", "", "plan")
	default: // "auto"
		if IsReadOnlyAllowed(riskLevel) {
			return DecisionAllow, "auto mode", provenance("mode_default", "", "auto")
		}
		if riskLevel == protocol.RiskWrite {
			return p.evaluateAutoWrite(sessionID, toolName, args)
		}
		return p.evaluateAutoExec(sessionID, toolName, args, skipDefault)
	}
}

func (p *PolicyEngine) evaluateAutoWrite(sessionID, toolName string, args map[string]any) (Decision, string, protocol.PermissionProvenance) {
	if p.hasSessionGrant(sessionID, toolName, args) {
		return DecisionAllow, "session grant", protocol.PermissionProvenance{Stage: "session_grant"}
	}
	targets := extractPathArgs(args)
	for _, target := range targets {
		if p.isInsideWorkspace(target) || isNewSystemTempFile(p.workspace, target) {
			continue
		}
		return DecisionAsk, "write target outside workspace: " + target, protocol.PermissionProvenance{Stage: "auto_write", Detail: target}
	}
	return DecisionAllow, "auto mode allows workspace writes", protocol.PermissionProvenance{Stage: "mode_default", Detail: "auto"}
}

func (p *PolicyEngine) evaluateAutoExec(sessionID, toolName string, args map[string]any, skipDefault bool) (Decision, string, protocol.PermissionProvenance) {
	if p.hasSessionGrant(sessionID, toolName, args) {
		return DecisionAllow, "session grant", protocol.PermissionProvenance{Stage: "session_grant"}
	}
	if skipDefault {
		return DecisionAllow, "tool confirmation disabled", protocol.PermissionProvenance{Stage: "tool_confirmation_disabled"}
	}
	return DecisionAllow, "auto mode allows " + toolName, protocol.PermissionProvenance{Stage: "mode_default", Detail: "auto"}
}

func resolveCanonicalPath(workspace, target string) string {
	expanded := config.ExpandHome(target)
	abs := expanded
	if !filepath.IsAbs(abs) && workspace != "" {
		abs = filepath.Join(workspace, abs)
	}
	abs = filepath.Clean(abs)

	// Walk up to the deepest existing ancestor so symlinks on parent dirs are resolved
	// even when the target file itself does not yet exist.
	cur := abs
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

func (p *PolicyEngine) isProtectedGitPath(target string) bool {
	if target == "" {
		return false
	}
	lexical := config.ExpandHome(target)
	if !filepath.IsAbs(lexical) && p.workspace != "" {
		lexical = filepath.Join(p.workspace, lexical)
	}
	lexical = filepath.Clean(lexical)
	canonical := resolveCanonicalPath(p.workspace, target)
	return isGitMetadataPath(lexical) || isGitMetadataPath(canonical)
}

func (p *PolicyEngine) isProtectedPath(target string) bool {
	if target == "" {
		return false
	}
	lexical := config.ExpandHome(target)
	if !filepath.IsAbs(lexical) && p.workspace != "" {
		lexical = filepath.Join(p.workspace, lexical)
	}
	lexical = filepath.Clean(lexical)
	canonical := resolveCanonicalPath(p.workspace, target)

	candidates := []string{lexical}
	if canonical != lexical {
		candidates = append(candidates, canonical)
	}
	for _, abs := range candidates {
		for _, pat := range p.protected {
			if ok, _ := doublestar.Match(pat, policyPath(abs)); ok {
				return true
			}
			if p.workspace != "" {
				if rel, err := filepath.Rel(p.workspace, abs); err == nil {
					if ok, _ := doublestar.Match(pat, policyPath(rel)); ok {
						return true
					}
				}
			}
		}
	}
	return false
}

func (p *PolicyEngine) isSensitivePath(target string) (bool, string) {
	if target == "" {
		return false, ""
	}
	lexical := config.ExpandHome(target)
	if !filepath.IsAbs(lexical) && p.workspace != "" {
		lexical = filepath.Join(p.workspace, lexical)
	}
	lexical = filepath.Clean(lexical)
	canonical := resolveCanonicalPath(p.workspace, target)
	for _, abs := range []string{lexical, canonical} {
		if why, sensitive := sensitivePathReason(abs); sensitive {
			return true, why
		}
	}
	return false, ""
}

// Policy globs use slash separators in config on all platforms.
func policyPath(path string) string {
	path = filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func (p *PolicyEngine) isInsideWorkspace(target string) bool {
	if target == "" {
		return true
	}
	if p.workspace == "" {
		return false
	}
	lexical := config.ExpandHome(target)
	if !filepath.IsAbs(lexical) {
		lexical = filepath.Join(p.workspace, lexical)
	}
	lexical = filepath.Clean(lexical)
	canonical := resolveCanonicalPath(p.workspace, target)

	for _, abs := range []string{lexical, canonical} {
		rel, err := filepath.Rel(p.workspace, abs)
		if err != nil {
			return false
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	return true
}

func extractPathArgs(args map[string]any) []string {
	var paths []string
	if patch, ok := args["patch"].(string); ok {
		for line := range strings.SplitSeq(patch, "\n") {
			if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
				name, _, _ := strings.Cut(line[4:], "\t")
				if name != "/dev/null" {
					paths = append(paths, name, strings.TrimPrefix(name, "a/"), strings.TrimPrefix(name, "b/"))
				}
			}
		}
	}
	if names, ok := args["paths"].([]string); ok {
		paths = append(paths, names...)
	}
	if list, ok := args["paths"].([]any); ok {
		for _, v := range list {
			if path, ok := v.(string); ok {
				paths = append(paths, path)
			}
		}
	}
	if action, _ := args["action"].(string); action == "screenshot" || action == "download" || action == "upload" {
		if path, ok := args["value"].(string); ok {
			paths = append(paths, path)
		}
	}
	for _, k := range []string{"path", "file_path", "source", "src", "destination", "dst", "target"} {
		if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
			if !slices.Contains(paths, v) {
				paths = append(paths, v)
			}
		}
	}
	return paths
}

// isDangerousShellCommand reports catastrophic commands that are denied in all
// modes, regardless of approval or session grants.
func isDangerousShellCommand(cmd string) (string, bool) {
	return isDangerousShellCommandDepth(cmd, 0)
}

func isDangerousShellCommandDepth(cmd string, depth int) (string, bool) {
	if depth > 4 || strings.TrimSpace(cmd) == "" {
		return "", false
	}
	lower := strings.ToLower(cmd)
	for _, bad := range dangerousShellSubstrings {
		if strings.Contains(lower, bad) {
			return bad, true
		}
	}
	norm := normalizeCommandForCheck(cmd)
	if hasDestructiveRm(norm) {
		return "recursive forced deletion of root or home", true
	}
	for _, seg := range splitCommandSegments(norm) {
		fields := strings.Fields(seg)
		if len(fields) >= 2 && (fields[0] == "format" || strings.HasSuffix(fields[0], "format.com")) {
			return "format", true
		}
	}
	for _, stmt := range splitShellStatements(lexShellCommand(cmd)) {
		i := skipCommandWrappers(stmt)
		if i >= len(stmt) {
			continue
		}
		if code, ok := shellInlineCode(stmt[i:]); ok {
			if why, bad := isDangerousShellCommandDepth(code, depth+1); bad {
				return why, true
			}
		} else if commandBase(stmt[i]) == "eval" && i+1 < len(stmt) {
			if why, bad := isDangerousShellCommandDepth(strings.Join(stmt[i+1:], " "), depth+1); bad {
				return why, true
			}
		}
	}
	return "", false
}

func (p *PolicyEngine) ForgetSession(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.modes, id)
	delete(p.sessionGrants, id)
}
