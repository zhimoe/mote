package browser

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/workspace"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/tools/web"
)

// Available checks whether the configured agent-browser binary is on PATH.
func Available(binary string) (string, bool) {
	bin := cmp.Or(strings.TrimSpace(binary), "agent-browser")
	p, err := exec.LookPath(bin)
	return p, err == nil
}

// Hooks delivers browser-produced files and human-in-the-loop prompts into hosted sessions.
type Hooks struct {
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
	home, _ := os.UserHomeDir()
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
	mgr := &Manager{sessions: make(map[string]session)}
	bin := cmp.Or(strings.TrimSpace(cfg.BrowserBinary), "agent-browser")
	namespace := uuid.New().String()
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
			"When using a persistent profile, do NOT call browser(action=close) after finishing a task; leave the Chrome window open so follow-up turns and new sessions reuse the live window and login state without relaunching Chrome.",
			"For high-risk actions (approving requests, submitting irreversible forms, deleting data, sending messages/emails, payments), pass confirm=true and a concise reason so the user explicitly approves first.",
		},
		ToolDesc: "Automate Chrome via `agent-browser` (snapshot + @e1 refs loop). Actions: open, snapshot, click, fill, type, press, download, screenshot, get_text, eval, wait, back, reload, handoff, close. Supports headed mode and a persistent Chrome profile so login/SSO/cookie state survives close/reopen. Use action=handoff when user login/QR/CAPTCHA intervention is needed. Pass confirm=true for high-risk clicks or form submissions. Screenshots and downloads are written inside the workspace and published as artifacts when file serving is enabled. Requires permissions.allow_private_net=true in Mote config (or externally enforced browser egress isolation); there is no per-call allow_private_net argument.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"open", "snapshot", "click", "fill", "type", "press", "download", "screenshot", "get_text", "eval", "wait", "back", "reload", "handoff", "close"},
				},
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
					msg += "\n（提示：当前未开启有头模式，如未看到 Chrome 窗口，请在「设置 → 扩展 → 浏览器」开启“有头模式”或点击“打开工作台 Chrome（提前登录）”。）"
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

			if !allowPrivate && !cfg.BrowserEgressIsolated && action != "close" {
				return "", fmt.Errorf("browser network access is disabled by Mote policy: enable permissions.allow_private_net in Mote config (MoteBench: 设置 → 权限与沙箱 → 允许访问私有网络和浏览器), or set web.browser_egress_isolated=true only when the host enforces browser egress isolation externally. Passing allow_private_net as a browser tool argument has no effect")
			}

			profileDir := ResolveProfileDir(cfg, hooks.DataDir)
			home, _ := os.UserHomeDir()
			if profileDir != "" && isRestrictedSecretPath(profileDir, home) {
				return "", fmt.Errorf("browser_profile_dir %q cannot be inside a protected credential directory (.ssh, .aws, .gnupg, .config/mote); choose another path such as ~/.local/share/mote/browser-profile", profileDir)
			}

			attaching := strings.TrimSpace(cfg.BrowserCDP) != "" || cfg.BrowserAutoConnect
			name := browserSessionName(namespace, sid, sess)
			if !attaching && profileDir != "" {
				name = PersistentProfileSessionName(profileDir)
			}

			seatbeltActive := false
			if sb != nil {
				st := sb.Detect()
				seatbeltActive = st.Backend == "seatbelt" && st.Mode != "" && st.Mode != "off"
			}

			closeArgs := BuildCloseArgs(name, cfg.BrowserProvider)
			var cmdArgs []string
			if action == "close" {
				cmdArgs = slices.Clone(closeArgs)
			} else {
				var buildErr error
				cmdArgs, buildErr = BuildBaseArgs(name, cfg, egress.AllowedDomains(), profileDir, seatbeltActive)
				if buildErr != nil {
					return "", buildErr
				}
			}

			if confirm && action != "close" && action != "snapshot" && action != "get_text" && action != "screenshot" && action != "wait" {
				if hooks.Confirm == nil {
					return "", fmt.Errorf("high-risk browser action %q requires interactive confirmation", action)
				}
				summary := fmt.Sprintf("browser %s", action)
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

			if profileDir != "" && !attaching && action != "close" {
				if err := os.MkdirAll(profileDir, 0o700); err != nil {
					return "", fmt.Errorf("create browser profile dir %q: %w", profileDir, err)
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
						_ = os.MkdirAll(abDir, 0o700)
						extraWrite = append(extraWrite, abDir)
					}
					if tmp := os.TempDir(); tmp != "" && !isRestrictedSecretPath(tmp, home) {
						extraWrite = append(extraWrite, tmp)
					}
					if dtmp := darwinTempDirOnce(); dtmp != "" && !isRestrictedSecretPath(dtmp, home) {
						extraWrite = append(extraWrite, dtmp)
					}
				}
				browserSB = sb.WithWritableDirs(extraWrite...).WithExtraEnv("AGENT_BROWSER_NO_VERSION_CHECK=1")
			}

			var staged, deliverTarget string
			switch action {
			case "open":
				if _, err := web.ValidateURLWithPolicy(urlStr, allowPrivate, egress); err != nil {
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
				cmdArgs = append(cmdArgs, "wait", cmp.Or(val, "1000"))
			case "back":
				cmdArgs = append(cmdArgs, "back")
			case "reload":
				cmdArgs = append(cmdArgs, "reload")
			case "close":
				// closeArgs already ends with "close"; do not append it twice.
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
			run := func(ctx context.Context, action string, cmdArgs []string) (string, error) {
				cmd, err := browserSB.Command(ctx, binPath, cmdArgs...)
				if err != nil {
					return "", err
				}
				cmd.Dir = ws
				configureBrowserProcess(cmd)
				buf := proc.NewBoundedBuffer(0)
				cmd.Stdout = buf
				cmd.Stderr = buf
				if err = cmd.Start(); err == nil {
					if attachErr := attachBrowserProcess(cmd); attachErr != nil {
						return "", errors.Join(fmt.Errorf("attach browser process group: %w", attachErr), killBrowserProcess(cmd), cmd.Wait())
					}
					err = cmd.Wait()
					releaseBrowserProcess(cmd)
				}
				out := buf.String()
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				if err != nil {
					return "", fmt.Errorf("agent-browser %s failed: %w\n%s", action, err, string(out))
				}
				return out, nil
			}
			// A daemon may have started even if the client times out.
			mgr.mu.Lock()
			mgr.sessions[name] = session{sid, func(ctx context.Context) error { _, err := run(ctx, "close", closeArgs); return err }}
			mgr.mu.Unlock()
			out, err := run(runCtx, action, cmdArgs)
			if err != nil && action == "open" && !attaching && profileDir != "" && isProfileLockError(err.Error()) {
				// Release any wedged agent-browser daemon on this profile and retry once.
				closeCtx, closeCancel := context.WithTimeout(ctx, 8*time.Second)
				_, _ = run(closeCtx, "close", closeArgs)
				closeCancel()
				time.Sleep(400 * time.Millisecond)
				if retryOut, retryErr := run(runCtx, action, cmdArgs); retryErr == nil {
					out, err = retryOut, nil
				} else {
					return "", fmt.Errorf("%w\n[提示] 持久化 Chrome Profile 目录 (%s) 正被其他 Chrome 窗口占用，请先关闭该窗口后再重试，或在「设置 → 扩展 → 浏览器」中点击“打开工作台 Chrome”。", retryErr, profileDir)
				}
			}
			if err != nil {
				return "", err
			}
			if action == "close" {
				mgr.mu.Lock()
				delete(mgr.sessions, name)
				mgr.mu.Unlock()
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

type session struct {
	id    string
	close func(context.Context) error
}

type Manager struct {
	gate     sync.RWMutex
	closed   bool
	mu       sync.Mutex
	sessions map[string]session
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
		if err := s.close(ctx); err != nil {
			result = errors.Join(result, err)
			continue
		}
		delete(m.sessions, name)
	}
	return result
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
		if !strings.HasPrefix(name, ".mote-screen-") && !strings.HasPrefix(name, ".mote-download-") {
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

func isProfileLockError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "exit code: 21") ||
		strings.Contains(lower, "process_singleton") ||
		strings.Contains(lower, "singletonlock") ||
		strings.Contains(lower, "devtoolsactiveport")
}

func browserSessionName(runtimeID, sessionID, label string) string {
	key := fmt.Sprintf("%q/%q/%q", runtimeID, sessionID, label)
	hash := sha256.Sum256([]byte(key))
	return "mote-" + hex.EncodeToString(hash[:16])
}
