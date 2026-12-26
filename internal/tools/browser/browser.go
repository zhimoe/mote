package browser

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/tools/web"
	"github.com/zhimoe/mote/internal/workspace"
)

// Available checks whether the configured agent-browser binary is on PATH.
func Available(binary string) (string, bool) {
	bin := cmp.Or(strings.TrimSpace(binary), "agent-browser")
	p, err := exec.LookPath(bin)
	return p, err == nil
}

// Hooks delivers browser-produced files and human-in-the-loop prompts into hosted sessions.
type Hooks struct {
	Policy func(context.Context, map[string]any) (security.Decision, string)
	// DataDir is Mote's data directory used to place the default persistent Chrome profile.
	DataDir string
	// Publish snapshots a freshly delivered workspace file as a session artifact
	// and returns a short summary. An error is reported as a warning in the tool
	// result while the local file remains available.
	Publish func(ctx context.Context, path string) (string, error)
	// Handoff asks the user to complete a manual step (login, QR scan, CAPTCHA,
	// MFA) in the visible Chrome window and waits until they continue or cancel.
	Handoff func(ctx context.Context, message string) (string, error)
	// Confirm requests explicit user approval before a high-risk browser action.
	Confirm func(ctx context.Context, summary, reason string) (bool, error)
}

// ResolveProfileDir returns the effective persistent Chrome profile directory
// when persistence is enabled, or an empty string otherwise.
func ResolveProfileDir(cfg config.WebToolsConfig, dataDir string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return ResolveProfileDirForOS(cfg, dataDir, runtime.GOOS, os.Getenv, home)
}

// ResolveProfileDirForOS resolves the persistent Chrome profile directory for
// the given platform and environment lookup function.
func ResolveProfileDirForOS(cfg config.WebToolsConfig, dataDir, goos string, getenv func(string) string, home string) string {
	if !cfg.BrowserPersistProfile {
		return ""
	}
	if custom := strings.TrimSpace(cfg.BrowserProfileDir); custom != "" {
		if custom == "~" && home != "" {
			return home
		}
		if rest, ok := strings.CutPrefix(custom, "~/"); ok && home != "" {
			return filepath.Join(home, rest)
		}
		if rest, ok := strings.CutPrefix(custom, `~\`); ok && home != "" {
			if goos == "windows" {
				return strings.TrimRight(home, `\`) + `\` + strings.ReplaceAll(rest, "/", `\`)
			}
			return filepath.Join(home, rest)
		}
		return custom
	}
	localAppData := ""
	if getenv != nil {
		localAppData = getenv("LOCALAPPDATA")
	}
	return config.BrowserProfileDirForOS(goos, dataDir, localAppData, home)
}

// PersistentProfileSessionName returns a deterministic agent-browser session
// name bound to a persistent Chrome profile directory. Reusing the same session
// name across Mote chat sessions and restarts prevents Chrome SingletonLock /
// exit-code-21 collisions when the previous session or login window is still open.
func PersistentProfileSessionName(profileDir string) string {
	canon := canonicalizePath(profileDir)
	if runtime.GOOS == "windows" {
		canon = strings.ToLower(canon)
	}
	hash := sha256.Sum256([]byte("profile:" + canon))
	return "mote-prof-" + hex.EncodeToString(hash[:12])
}

// BuildBaseArgs builds the global agent-browser flags for launching/operating a session.
// Note that `agent-browser` rejects combining --allowed-domains with --profile,
// --cdp, or --auto-connect.
func BuildBaseArgs(sessionName string, cfg config.WebToolsConfig, allowedDomains []string, profileDir string, seatbeltNested bool) ([]string, error) {
	cmdArgs := []string{"--session", sessionName}
	cdp := strings.TrimSpace(cfg.BrowserCDP)
	attaching := cdp != "" || cfg.BrowserAutoConnect
	if len(allowedDomains) > 0 {
		if attaching {
			return nil, fmt.Errorf("browser CDP/auto-connect cannot be combined with web.allowed_domains in agent-browser; disable browser_auto_connect/browser_cdp or clear allowed_domains")
		}
		if profileDir != "" {
			return nil, fmt.Errorf("browser persistent profile cannot be combined with web.allowed_domains in agent-browser; disable browser_persist_profile or clear allowed_domains")
		}
		cmdArgs = append(cmdArgs, "--allowed-domains", strings.Join(allowedDomains, ","))
	} else if cdp != "" {
		cmdArgs = append(cmdArgs, "--cdp", cdp, "--pin-tab")
	} else if cfg.BrowserAutoConnect {
		cmdArgs = append(cmdArgs, "--auto-connect", "--pin-tab")
	} else if profileDir != "" {
		cmdArgs = append(cmdArgs, "--profile", profileDir, "--restore")
	}
	if !attaching && cfg.BrowserHeaded {
		cmdArgs = append(cmdArgs, "--headed")
	}
	if cfg.BrowserProvider != "" {
		cmdArgs = append(cmdArgs, "-p", cfg.BrowserProvider)
	}
	if !attaching && seatbeltNested {
		cmdArgs = append(cmdArgs, "--args", "--no-sandbox")
	}
	return cmdArgs, nil
}

// BuildCloseArgs builds the minimal flags accepted by `agent-browser close`.
func BuildCloseArgs(sessionName, provider string) []string {
	args := []string{"--session", sessionName}
	if provider != "" {
		args = append(args, "-p", provider)
	}
	return append(args, "close")
}

func canonicalizePath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	// Walk upward until an existing ancestor can be symlink-resolved so
	// macOS /var -> /private/var cannot bypass checks on not-yet-created dirs.
	var tail []string
	cur := p
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return filepath.Clean(real)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

var darwinTempDirOnce = sync.OnceValue(func() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
})

func isRestrictedSecretPath(target, home string) bool {
	if target == "" || home == "" {
		return false
	}
	t := canonicalizePath(target)
	h := canonicalizePath(home)
	for _, rel := range []string{".ssh", ".aws", ".gnupg", filepath.Join(".config", "mote")} {
		sec := canonicalizePath(filepath.Join(h, rel))
		if t == sec || strings.HasPrefix(t, sec+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// Register registers the `browser` tool powered by Vercel's `agent-browser` CLI.
func Register(reg *tools.Registry, cfg config.WebToolsConfig, ws string, allowPrivate bool, sessionID func(context.Context) string, sb *sandbox.Sandbox) *Manager {
	return RegisterWithHooks(reg, cfg, ws, allowPrivate, sessionID, sb, Hooks{})
}

// RegisterWithHooks registers the browser tool with optional artifact delivery hooks.
func RegisterWithHooks(reg *tools.Registry, cfg config.WebToolsConfig, ws string, allowPrivate bool, sessionID func(context.Context) string, sb *sandbox.Sandbox, hooks Hooks) *Manager {
	if !cfg.BrowserEnabled {
		return nil
	}
	sweepStaleBrowserTemp(ws, time.Hour)
	mgr := &Manager{sessions: make(map[string]*session)}
	bin := cmp.Or(strings.TrimSpace(cfg.BrowserBinary), "agent-browser")
	namespace := uuid.New().String()
	var probe sync.Once
	var native bool
	egress, err := security.NewEgressPolicy(cfg.AllowedDomains, cfg.DeniedDomains)
	if err != nil {
		egress = security.DenyAllEgress()
	}

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "browser",
		PromptSnippet: "Automate Chrome via agent-browser with optional headed mode and persistent login profile",
		PromptGuidelines: []string{
			"Use browser only when web_fetch cannot handle interactive pages; requires network permission.",
			"Prefer snapshot and get_text over eval or screenshot for reading page content and inspecting elements; avoid eval unless structured extraction truly requires JavaScript (eval prompts the user for confirmation), and use screenshot only for visual/UI verification, high-risk audit proof, or when the user explicitly asks for an image.",
			"When taking a screenshot after open or navigation, wait or snapshot first to confirm dynamic/SPA pages have finished loading so you do not capture a blank transition screen.",
			"When a page requires QR scan, SSO login, MFA, or CAPTCHA, call browser with action=handoff and a clear instruction so the user can complete it in the visible Chrome window before continuing.",
			"Use session labels for separate tabs. Prefer observe=auto on open/click/act/wait for native page changes and request diagnostics. Inspect failures and verify the intended outcome. Reuse history refs only when refsValid=true. Close finished task tabs with close; managed login state survives. Never reuse refs across labels.",
			"For high-risk actions (approving requests, submitting irreversible forms, deleting data, sending messages/emails, payments), pass confirm=true and a concise reason so the user explicitly approves first.",
		},
		ToolDesc: "Automate Chrome via `agent-browser` (snapshot + @e1 refs loop). Actions: viewport (value WxH, e.g. 390x844), styles and box (ref), errors (page exceptions), open, snapshot, diff, tabs (own session labels), act (1-8 fill/type steps with optional final click), click, fill, type, press, frame (ref selector or main), console, network (request summaries), upload (ref and workspace root filename in value, requires approval), download, screenshot, get_text, eval, wait, back, forward, reload, flow_steps (approved capture only), handoff, close. Supports headed mode and a persistent Chrome profile so login/SSO/cookie state survives close/reopen. Use action=handoff when user login/QR/CAPTCHA intervention is needed. Pass confirm=true for high-risk clicks or form submissions. Screenshots and downloads are written inside the workspace and published as artifacts when file serving is enabled. Private or loopback target URLs require permissions.allow_private_net=true in Mote config; there is no per-call allow_private_net argument.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"viewport", "styles", "box", "errors", "forward", "flow_steps", "frame", "console", "network", "upload", "tabs", "diff", "act", "open", "snapshot", "click", "fill", "type", "press", "download", "screenshot", "get_text", "eval", "wait", "back", "reload", "handoff", "close"},
				},
				"capture":   map[string]any{"type": "boolean", "description": "Only on open in a fresh label. Ask approval to capture a flow for SOP creation until close. Use flow_steps before close."},
				"observe":   map[string]any{"type": "string", "enum": []string{"auto", "snapshot", "diff"}, "description": "Return a fresh observation after a successful action"},
				"condition": map[string]any{"type": "string", "enum": []string{"selector", "text", "load", "url", "ms"}, "description": "For wait, supply the condition target in value"},
				"steps": map[string]any{"type": "array", "minItems": 1, "maxItems": 8, "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"action", "ref"}, "properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": []string{"fill", "type", "click"}}, "ref": map[string]any{"type": "string"}, "value": map[string]any{"type": "string"}, "confirm": map[string]any{"type": "boolean"}, "reason": map[string]any{"type": "string"}}}},
				"url":     map[string]any{"type": "string", "description": "Target URL (for action=open)"},
				"ref":     map[string]any{"type": "string", "description": "Element ref like @e1 or CSS selector (for click/fill/type/get_text)"},
				"value":   map[string]any{"type": "string", "description": "Text, key, JS expression, file path, wait ms, or handoff instructions"},
				"session": map[string]any{"type": "string", "description": "Optional browser label within the current Mote session"},
				"full":    map[string]any{"type": "boolean", "description": "Full page screenshot or full snapshot"},
				"confirm": map[string]any{"type": "boolean", "description": "Ask explicit user approval before executing a high-risk click/fill/type/press/eval/open/download action"},
				"reason":  map[string]any{"type": "string", "description": "Short explanation shown to the user when confirm=true or action=handoff"},
			},
			"required": []string{"action"},
		},
		Risk:      protocol.RiskExec,
		Parallel:  false,
		IsTainted: true,
		IsEgress:  true,
		AvailableFn: func() (bool, string) {
			if _, ok := Available(bin); !ok {
				return false, fmt.Sprintf("agent-browser binary %q not found on PATH; use web_fetch/web_search instead", bin)
			}
			return true, ""
		},
		ExecuteFn: func(ctx context.Context, args map[string]any) (output string, retErr error) {
			action, _ := args["action"].(string)
			urlStr, _ := args["url"].(string)
			ref, _ := args["ref"].(string)
			val, _ := args["value"].(string)
			sess, _ := args["session"].(string)
			full, _ := args["full"].(bool)
			confirm, _ := args["confirm"].(bool)
			reason, _ := args["reason"].(string)

			if action == "handoff" {
				if hooks.Handoff == nil {
					return "", fmt.Errorf("browser handoff requires an interactive session")
				}
				msg := cmp.Or(strings.TrimSpace(val), strings.TrimSpace(reason), "请在可见的 Chrome 窗口中完成登录、扫码或验证码操作，完成后点击继续。")
				if !cfg.BrowserHeaded && strings.TrimSpace(cfg.BrowserCDP) == "" && !cfg.BrowserAutoConnect {
					msg += "\n（提示：当前未开启有头模式，如未看到 Chrome 窗口，请在配置中开启 web.browser_headed 或使用 mote browser login 提前登录。）"
				}
				return hooks.Handoff(ctx, msg)
			}

			binPath, ok := Available(bin)
			if !ok {
				return "", fmt.Errorf("agent-browser binary %q not found on PATH. Install with: npm install -g agent-browser && agent-browser install", bin)
			}
			if strings.HasPrefix(ref, "-") || strings.HasPrefix(val, "--") || val == "-p" {
				return "", fmt.Errorf("browser ref and value cannot supply command options")
			}

			sid := sessionID(ctx)
			if sid == "" {
				return "", fmt.Errorf("browser requires an active Mote session")
			}

			name := browserSessionName(namespace, sid, sess)
			if action == "tabs" || action == "close" {
				mgr.gate.Lock()
				defer mgr.gate.Unlock()
				if action == "tabs" {
					labels := []string{}
					for _, s := range mgr.sessions {
						if s.id == sid {
							labels = append(labels, s.label)
						}
					}
					slices.Sort(labels)
					data, err := json.Marshal(labels)
					if err != nil {
						return "", fmt.Errorf("marshal browser tabs: %w", err)
					}
					return string(data), nil
				}
				if s, ok := mgr.sessions[name]; ok {
					c, cancel := context.WithTimeout(ctx, 15*time.Second)
					defer cancel()
					err := mgr.release(c, name, s)
					if err != nil {
						return "", err
					}
				}
				return "Browser task closed.", nil
			}
			observe, _ := args["observe"].(string)
			if observe != "" && observe != "auto" && observe != "snapshot" && observe != "diff" {
				return "", errors.New("invalid observation")
			}
			if observe != "" && (action == "download" || action == "screenshot") {
				return "", errors.New("observation unavailable for file actions")
			}
			attaching := strings.TrimSpace(cfg.BrowserCDP) != "" || cfg.BrowserAutoConnect
			profileDir := ""
			home, homeErr := os.UserHomeDir()
			if homeErr != nil {
				home = ""
			}
			if !attaching {
				profileDir = ResolveProfileDir(cfg, hooks.DataDir)
				if profileDir != "" {
					if !filepath.IsAbs(profileDir) {
						return "", errors.New("browser_profile_dir must be an absolute path")
					}
					if homeErr != nil {
						return "", fmt.Errorf("cannot verify browser_profile_dir safety: %w", homeErr)
					}
					if isRestrictedSecretPath(profileDir, home) {
						return "", errors.New("browser_profile_dir cannot be inside a protected credential directory")
					}
				}
			}
			seatbeltActive := false
			if sb != nil {
				st := sb.Detect()
				seatbeltActive = st.Backend == "seatbelt" && st.Mode != "" && st.Mode != "off"
			}

			var cmdArgs []string
			var steps []step
			capture, _ := args["capture"].(bool)
			if capture {
				if action != "open" || sess == "" {
					return "", errors.New("capture requires open in a new non-empty session label")
				}
				confirm = true
				reason = "录制此任务直至 close，可能包含页面内容及网络数据。请勿录制登录、凭据或敏感表单。 " + reason
			}
			if action == "upload" {
				if !validDownloadTarget(val) || ref == "" {
					return "", errors.New("upload requires ref and a workspace root filename")
				}
				if hooks.Policy == nil {
					return "", errors.New("upload requires a policy evaluator")
				}
				decision, why := hooks.Policy(ctx, map[string]any{"action": "upload", "path": val})
				if decision == security.DecisionDeny {
					return "", fmt.Errorf("upload denied: %s", why)
				}
				confirm = true
			}
			if confirm && action != "snapshot" && action != "get_text" && action != "screenshot" && action != "wait" {
				if hooks.Confirm == nil {
					return "", fmt.Errorf("high-risk browser action %q requires interactive confirmation", action)
				}
				summary := fmt.Sprintf("browser %s", action)
				if action == "upload" {
					summary += " " + val + " →"
				}
				if ref != "" {
					summary += " " + ref
				}
				if urlStr != "" {
					summary += " " + urlStr
				}
				approved, err := hooks.Confirm(ctx, summary, cmp.Or(strings.TrimSpace(reason), "Agent 标记此浏览器操作为高风险动作"))
				if err != nil {
					return "", err
				}
				if !approved {
					return "Browser action denied by user.", nil
				}
			}

			browserSB := sb
			if sb != nil && (profileDir != "" || seatbeltActive) {
				var extraWrite []string
				if profileDir != "" {
					extraWrite = append(extraWrite, profileDir)
				}
				if seatbeltActive {
					if home != "" {
						abDir := filepath.Join(home, ".agent-browser")
						if err := os.MkdirAll(abDir, 0o700); err != nil {
							return "", fmt.Errorf("create browser state dir: %w", err)
						}
						extraWrite = append(extraWrite, abDir)
					}
					if tmp := os.TempDir(); tmp != "" && !isRestrictedSecretPath(tmp, home) {
						extraWrite = append(extraWrite, tmp)
					}
					if dtmp := darwinTempDirOnce(); dtmp != "" && !isRestrictedSecretPath(dtmp, home) {
						extraWrite = append(extraWrite, dtmp)
					}
				}
				browserSB = sb.WithWritableDirs(extraWrite...)
			}

			var staged, deliverTarget string
			switch action {
			case "frame":
				if ref == "" {
					return "", errors.New("frame requires a selector or main")
				}
				cmdArgs = []string{"frame", ref}
			case "viewport":
				width, height, ok := strings.Cut(val, "x")
				w, errW := strconv.Atoi(width)
				h, errH := strconv.Atoi(height)
				if !ok || errW != nil || errH != nil || w < 100 || h < 100 || w > 8192 || h > 8192 {
					return "", errors.New("viewport requires WIDTHxHEIGHT between 100 and 8192")
				}
				cmdArgs = []string{"set", "viewport", strconv.Itoa(w), strconv.Itoa(h)}
			case "styles", "box":
				if ref == "" || strings.HasPrefix(ref, "-") {
					return "", errors.New("element ref required")
				}
				cmdArgs = []string{"get", action, ref}
			case "errors":
				cmdArgs = []string{"errors"}
			case "console":
				cmdArgs = []string{"console"}
			case "network":
				cmdArgs = []string{"network", "requests"}
			case "upload":
				cmdArgs = []string{"upload", ref}
			case "act":
				var err error
				steps, err = parseSteps(args["steps"])
				if err != nil {
					return "", err
				}
			case "diff":
				cmdArgs = []string{"diff", "snapshot"}
			case "open":
				if _, err := web.ResolveAndValidateURL(ctx, urlStr, allowPrivate, egress); err != nil {
					if !allowPrivate && (strings.Contains(err.Error(), "blocked private") || strings.Contains(err.Error(), "SSRF protection")) {
						return "", fmt.Errorf("%w (enable permissions.allow_private_net in Mote config to allow private or loopback browser targets)", err)
					}
					return "", err
				}
				cmdArgs = append(cmdArgs, "open", urlStr)
			case "snapshot":
				cmdArgs = append(cmdArgs, "snapshot")
				if !full {
					cmdArgs = append(cmdArgs, "-i")
				}
			case "click":
				if ref == "" {
					return "", fmt.Errorf("ref is required for click")
				}
				cmdArgs = append(cmdArgs, "click", ref)
			case "fill":
				if ref == "" {
					return "", fmt.Errorf("ref is required for fill")
				}
				cmdArgs = append(cmdArgs, "fill", ref, val)
			case "type":
				if ref == "" {
					return "", fmt.Errorf("ref is required for type")
				}
				cmdArgs = append(cmdArgs, "type", ref, val)
			case "press":
				cmdArgs = append(cmdArgs, "press", cmp.Or(val, "Enter"))
			case "download":
				if ref == "" {
					return "", fmt.Errorf("ref is required for download")
				}
				if val == "" {
					val = "download-" + uuid.New().String()
				}
				if !validDownloadTarget(val) {
					return "", fmt.Errorf("expected a local filename in the workspace root without a leading dot")
				}
				deliverTarget = val
				dir, err := os.MkdirTemp(ws, ".mote-download-")
				if err != nil {
					return "", err
				}
				defer func() { retErr = errors.Join(retErr, os.RemoveAll(dir)) }()
				staged = filepath.Join(dir, "download")
				cmdArgs = append(cmdArgs, "download", ref, staged)
			case "screenshot":
				if val == "" {
					val = "screenshot-" + uuid.New().String() + ".png"
				}
				if !filepath.IsLocal(val) || strings.Contains(val, "..") || !strings.EqualFold(filepath.Ext(val), ".png") {
					return "", fmt.Errorf("expected a local .png path")
				}
				deliverTarget = val
				dir, err := os.MkdirTemp(ws, ".mote-screen-")
				if err != nil {
					return "", err
				}
				defer func() { retErr = errors.Join(retErr, os.RemoveAll(dir)) }()
				staged = filepath.Join(dir, "capture.png")
				cmdArgs = append(cmdArgs, "screenshot", staged)
				if full {
					cmdArgs = append(cmdArgs, "--full")
				}
			case "get_text":
				cmdArgs = append(cmdArgs, "get", "text", cmp.Or(ref, "body"))
			case "eval":
				if val == "" {
					return "", fmt.Errorf("value (JS expression) is required for eval")
				}
				cmdArgs = append(cmdArgs, "eval", val)
			case "wait":
				kind, _ := args["condition"].(string)
				var err error
				cmdArgs, err = waitArgs(kind, val)
				if err != nil {
					return "", err
				}
			case "back", "forward":
				cmdArgs = []string{action}
			case "flow_steps":
				cmdArgs = []string{"flow", "steps"}
			case "reload":
				cmdArgs = append(cmdArgs, "reload")
			default:
				return "", fmt.Errorf("unsupported browser action %q", action)
			}

			runCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			mgr.gate.RLock()
			defer mgr.gate.RUnlock()
			if mgr.closed {
				return "", errors.New("browser manager closed")
			}
			run := driver(browserSB, binPath, ws, cfg.BrowserMaxSessions)
			useNative := (observe == "auto" || observe == "snapshot") && !full && canObserve(action)
			if useNative || capture {
				probe.Do(func() {
					c, stop := context.WithTimeout(runCtx, 3*time.Second)
					defer stop()
					help, err := run(c, "help", []string{"--help"})
					native = err == nil && strings.Contains(help, "--observe")
				})
				useNative = useNative && native
				if capture && !native {
					return "", errors.New("flow capture requires agent-browser 0.45.1 or newer")
				}
			}
			mgr.mu.Lock()
			task := mgr.sessions[name]
			if capture && task != nil {
				mgr.mu.Unlock()
				return "", errors.New("use a fresh label for recording")
			}
			if action == "flow_steps" && task == nil {
				mgr.mu.Unlock()
				return "", errors.New("no recording in this label")
			}
			if task == nil {
				var err error
				task, err = newSession(runCtx, sid, sess, name, profileDir, cfg, egress.AllowedDomains(), seatbeltActive, run)
				if err != nil {
					mgr.mu.Unlock()
					return "", err
				}
				task.mu.Lock()
				task.recording = capture
				mgr.sessions[name] = task
				mgr.mu.Unlock()
			} else {
				mgr.mu.Unlock()
				task.mu.Lock()
			}
			defer task.mu.Unlock()
			if task.rejected {
				return "", errors.New("session admission failed; try again after releasing an unused label")
			}
			if err := runCtx.Err(); err != nil {
				return "", err
			}
			if action == "upload" {
				path, err := stageUpload(ws, val)
				if err != nil {
					return "", err
				}
				task.uploads = append(task.uploads, filepath.Dir(path))
				cmdArgs = append(cmdArgs, path)
			}
			if action == "flow_steps" && !task.recording {
				return "", errors.New("this label has no approved recording")
			}
			var out string
			var err error
			base := slices.Clone(task.base)
			if capture {
				base = append(base, "--capture", "flow")
			}
			if action == "act" {
				remaining := len(steps)
				batchRun := func(c context.Context, op string, argv []string) (string, error) {
					if op != "get url" {
						remaining--
						if remaining == 0 && useNative {
							argv = append([]string{"--observe"}, argv...)
						}
					}
					return run(c, op, argv)
				}
				out, err = hooks.batch(runCtx, steps, base, batchRun)
			} else {
				if useNative {
					base = append(base, "--observe")
				}
				out, err = run(runCtx, action, append(base, cmdArgs...))
			}
			if err != nil {
				var failure *browserError
				if errors.As(err, &failure) && failure.code == "session_limit" {
					task.rejected = true
					mgr.mu.Lock()
					defer mgr.mu.Unlock()
					return "", errors.Join(err, mgr.release(runCtx, name, task))
				}
				return recoverRef(runCtx, run, task.base, err)
			}
			if action == "flow_steps" {
				return flowOutline(out)
			}
			if action == "network" {
				return networkSummary(out)
			}
			if observe != "" || action == "back" || action == "forward" {
				return observeResult(runCtx, run, task.base, action, observe, out, full)
			}
			if deliverTarget != "" {
				if err := deliverStagedFile(ws, staged, deliverTarget); err != nil {
					return "", err
				}
				result := deliverTarget
				if hooks.Publish != nil {
					summary, pubErr := hooks.Publish(ctx, deliverTarget)
					if pubErr != nil {
						result += "\n[artifact not published: " + pubErr.Error() + "]"
					} else if summary != "" {
						result += "\n" + summary
					}
				}
				return result, nil
			}
			return strings.TrimSpace(out), nil
		},
	})
	return mgr
}

func driver(sb *sandbox.Sandbox, binPath, ws string, limit int) runner {
	return func(ctx context.Context, action string, args []string) (string, error) {
		cmd, err := sb.Command(ctx, binPath, append([]string{"--json"}, args...)...)
		if err != nil {
			return "", err
		}
		cmd.Dir = ws
		cmd.Env = sandbox.MergeEnvironment(cmd.Env, []string{"AGENT_BROWSER_NO_VERSION_CHECK=1", "AGENT_BROWSER_MAX_SESSIONS=" + strconv.Itoa(limit)})
		configureBrowserProcess(cmd)
		cmd.WaitDelay = time.Second
		stdout, stderr := proc.NewBoundedBuffer(0), proc.NewBoundedBuffer(16384)
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		if err = cmd.Start(); err == nil {
			if attachErr := attachBrowserProcess(cmd); attachErr != nil {
				return "", errors.Join(attachErr, killBrowserProcess(cmd), cmd.Wait())
			}
			err = cmd.Wait()
			releaseBrowserProcess(cmd)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		out, parseErr := decodeResult(stdout.String())
		if err != nil {
			if parseErr != nil {
				return "", fmt.Errorf("agent-browser %s failed: %w", action, parseErr)
			}
			return "", fmt.Errorf("agent-browser %s failed: %w %s %s", action, err, stderr.String(), out)
		}
		return out, parseErr
	}
}

type Manager struct {
	// gate excludes teardown while a task is executing. mu protects the map
	// during concurrent execution. Each session serializes its own commands.
	gate   sync.RWMutex
	mu     sync.Mutex
	closed bool

	sessions map[string]*session
}

// CloseSession releases all labels for one session, or shuts down the runtime for an empty id.
func (m *Manager) CloseSession(id string) error {
	if m == nil {
		return nil
	}
	m.gate.Lock()
	defer m.gate.Unlock()
	if id == "" {
		m.closed = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var result error
	for name, s := range m.sessions {
		if id != "" && s.id != id {
			continue
		}
		result = errors.Join(result, m.release(ctx, name, s))
	}
	return result
}

func (m *Manager) release(ctx context.Context, name string, s *session) error {
	detached, err := s.close(ctx)
	if detached {
		delete(m.sessions, name)
		for _, dir := range s.uploads {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}
	return err
}

func validDownloadTarget(target string) bool {
	return filepath.IsLocal(target) && filepath.Dir(target) == "." && !strings.HasPrefix(target, ".") &&
		!strings.ContainsAny(target, "\\/:*?\"<>|\x00\r\n")
}

func deliverStagedFile(ws, staged, target string) (retErr error) {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	rel, err := workspace.Relative(ws, staged)
	if err != nil {
		return err
	}
	img, err := workspace.Read(root, rel)
	if err != nil {
		return err
	}
	if !img.Exists {
		return fmt.Errorf("browser produced no file")
	}
	f, err := root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(img.Data)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return errors.Join(err, root.Remove(target))
	}
	return nil
}

func sweepStaleBrowserTemp(ws string, maxAge time.Duration) {
	if maxAge <= 0 || ws == "" {
		return
	}
	entries, err := os.ReadDir(ws)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".mote-screen-") && !strings.HasPrefix(name, ".mote-download-") && !strings.HasPrefix(name, ".mote-upload-") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(ws, name)); err != nil {
			continue
		}
	}
}

func browserSessionName(runtimeID, sessionID, label string) string {
	key := fmt.Sprintf("%q/%q/%q", runtimeID, sessionID, label)
	hash := sha256.Sum256([]byte(key))
	return "mote-" + hex.EncodeToString(hash[:16])
}
