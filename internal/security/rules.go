package security

import (
	"net/url"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/zhimoe/mote/internal/config"
)

// parsePermissionRule parses `tool`, `*`, or `tool(pattern)`.
func parsePermissionRule(raw string) (tool, pattern string, hasPattern, ok bool) {
	r := strings.TrimSpace(raw)
	if r == "" {
		return "", "", false, false
	}
	if open := strings.IndexByte(r, '('); open > 0 && strings.HasSuffix(r, ")") {
		return strings.TrimSpace(r[:open]), strings.TrimSpace(r[open+1 : len(r)-1]), true, true
	}
	return r, "", false, true
}

func isShellTool(name string) bool {
	return name == "run_command" || name == "write_stdin"
}

func shellCommandArg(toolName string, args map[string]any) string {
	switch toolName {
	case "run_command":
		cmd, _ := args["command"].(string)
		return cmd
	case "write_stdin":
		text, _ := args["text"].(string)
		return text
	}
	return ""
}

// ruleToolMatches maps rule tool names onto tool names. Shell rules such as
// `shell(...)` and `run_command(...)` also cover input sent through write_stdin.
func ruleToolMatches(ruleTool, toolName string) bool {
	rt := strings.ToLower(strings.TrimSpace(ruleTool))
	tn := strings.ToLower(strings.TrimSpace(toolName))
	if rt == "*" || rt == tn {
		return true
	}
	if isShellTool(tn) {
		switch rt {
		case "shell", "bash", "run_command":
			return true
		}
	}
	return false
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func matchCommandPattern(pattern, command string) bool {
	pat := collapseWhitespace(pattern)
	cmd := collapseWhitespace(command)
	if runtime.GOOS == "windows" {
		pat = strings.ToLower(pat)
		cmd = strings.ToLower(cmd)
	}
	if pat == "" {
		return cmd == ""
	}
	return globMatch(pat, cmd)
}

// globMatch matches `*`, `**`, and `?` against text without path semantics.
func globMatch(pattern, text string) bool {
	prev := make([]bool, len(text)+1)
	cur := make([]bool, len(text)+1)
	prev[0] = true
	for i := 0; i < len(pattern); i++ {
		clear(cur)
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				for i+1 < len(pattern) && pattern[i+1] == '*' {
					i++
				}
			}
			cur[0] = prev[0]
			for j := 1; j <= len(text); j++ {
				cur[j] = prev[j] || cur[j-1]
			}
		case '?':
			for j := 1; j <= len(text); j++ {
				cur[j] = prev[j-1]
			}
		default:
			ch := pattern[i]
			for j := 1; j <= len(text); j++ {
				cur[j] = prev[j-1] && text[j-1] == ch
			}
		}
		prev, cur = cur, prev
	}
	return prev[len(text)]
}

func (p *PolicyEngine) matchPathPattern(pattern, target string) bool {
	pat := policyPath(config.ExpandHome(strings.TrimSpace(pattern)))
	if pat == "" {
		return false
	}
	for _, cand := range p.pathCandidates(target) {
		if ok, _ := doublestar.Match(pat, cand); ok {
			return true
		}
	}
	return false
}

func (p *PolicyEngine) pathCandidates(target string) []string {
	expanded := config.ExpandHome(target)
	cands := []string{policyPath(filepath.Clean(expanded))}
	lexical := expanded
	if !filepath.IsAbs(lexical) && p.workspace != "" {
		lexical = filepath.Join(p.workspace, lexical)
	}
	lexical = filepath.Clean(lexical)
	addRel := func(abs string) {
		if p.workspace == "" {
			return
		}
		rel, err := filepath.Rel(p.workspace, abs)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		cands = append(cands, policyPath(rel))
	}
	addRel(lexical)
	canon := resolveCanonicalPath(p.workspace, target)
	cands = append(cands, policyPath(canon))
	addRel(canon)
	return cands
}

func matchURLPattern(pattern, rawURL string) bool {
	pattern = strings.TrimSpace(pattern)
	rawURL = strings.TrimSpace(rawURL)
	if pattern == "" || rawURL == "" {
		return false
	}
	origin, ok := WebFetchOrigin(rawURL)
	if !ok {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	originAndPath := origin + u.EscapedPath()
	hostAndPath := host + u.EscapedPath()
	lowPat := strings.ToLower(pattern)

	if strings.ContainsAny(lowPat, "*?") {
		for _, cand := range []string{originAndPath, origin, hostAndPath, host} {
			if matched, mErr := doublestar.Match(lowPat, cand); mErr == nil && matched {
				return true
			}
		}
		return false
	}
	if strings.Contains(lowPat, "://") {
		if patOrigin, ok := WebFetchOrigin(lowPat); ok {
			patU, pErr := url.Parse(lowPat)
			if pErr == nil && (patU.EscapedPath() == "" || patU.EscapedPath() == "/") {
				return origin == patOrigin
			}
		}
		return originAndPath == lowPat || strings.HasPrefix(originAndPath, strings.TrimRight(lowPat, "/")+"/")
	}
	if !strings.Contains(lowPat, "/") {
		return host == lowPat || strings.HasSuffix(host, "."+strings.TrimPrefix(lowPat, "."))
	}
	return hostAndPath == lowPat || strings.HasPrefix(hostAndPath, strings.TrimRight(lowPat, "/")+"/")
}

// matchAnyRule evaluates an ordered rule list and returns the first matching rule.
// When requireAllTargets is true (used for allow rules), multi-target calls
// (such as move_file or multi-URL web_fetch) must match every target.
func (p *PolicyEngine) matchAnyRule(rules []string, toolName string, args map[string]any, requireAllTargets bool) (string, bool) {
	for _, raw := range rules {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		ruleTool, pattern, hasPattern, ok := parsePermissionRule(rule)
		if !ok || !ruleToolMatches(ruleTool, toolName) {
			continue
		}
		if !hasPattern || pattern == "*" || pattern == "**" {
			return rule, true
		}
		if isShellTool(toolName) {
			if matchCommandPattern(pattern, shellCommandArg(toolName, args)) {
				return rule, true
			}
			continue
		}
		targets := extractPathArgs(args)
		if len(targets) > 0 {
			if requireAllTargets {
				all := true
				for _, target := range targets {
					if !p.matchPathPattern(pattern, target) {
						all = false
						break
					}
				}
				if all {
					return rule, true
				}
			} else {
				for _, target := range targets {
					if p.matchPathPattern(pattern, target) {
						return rule, true
					}
				}
			}
			continue
		}
		urls := extractWebFetchURLs(args)
		if len(urls) > 0 {
			if requireAllTargets {
				all := true
				for _, u := range urls {
					if !matchURLPattern(pattern, u) {
						all = false
						break
					}
				}
				if all {
					return rule, true
				}
			} else {
				for _, u := range urls {
					if matchURLPattern(pattern, u) {
						return rule, true
					}
				}
			}
		}
	}
	return "", false
}
