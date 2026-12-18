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

// Hooks delivers browser-produced files into hosted sessions.
type Hooks struct {
	// Publish snapshots a freshly delivered workspace file as a session artifact
	// and returns a short summary. An error is reported as a warning in the tool
	// result while the local file remains available.
	Publish func(ctx context.Context, path string) (string, error)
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
		PromptSnippet: "Automate a headless browser via agent-browser", PromptGuidelines: []string{"Use browser only when web_fetch cannot handle interactive pages; requires network permission."},
		ToolDesc: "Automate a headless browser via `agent-browser` (snapshot + @e1 refs loop). Actions: open, snapshot, click, fill, type, press, download, screenshot, get_text, eval, wait, back, reload, close. Screenshots and downloads are written inside the workspace and published as artifacts when file serving is enabled. Requires permissions.allow_private_net=true in Mote config (or externally enforced browser egress isolation); there is no per-call allow_private_net argument.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"open", "snapshot", "click", "fill", "type", "press", "download", "screenshot", "get_text", "eval", "wait", "back", "reload", "close"},
				},
				"url":     map[string]any{"type": "string", "description": "Target URL (for action=open)"},
				"ref":     map[string]any{"type": "string", "description": "Element ref like @e1 or CSS selector (for click/fill/type/get_text)"},
				"value":   map[string]any{"type": "string", "description": "Text, key, JS expression, file path, or wait ms"},
				"session": map[string]any{"type": "string", "description": "Optional browser label within the current Mote session"},
				"full":    map[string]any{"type": "boolean", "description": "Full page screenshot or full snapshot"},
			},
			"required": []string{"action"},
		},
		Risk:      protocol.RiskExec,
		Parallel:  false,
		IsTainted: true,
		IsEgress:  true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (output string, retErr error) {
			binPath, ok := Available(bin)
			if !ok {
				return "", fmt.Errorf("agent-browser binary %q not found on PATH. Install with: npm install -g agent-browser && agent-browser install", bin)
			}

			action, _ := args["action"].(string)
			urlStr, _ := args["url"].(string)
			ref, _ := args["ref"].(string)
			val, _ := args["value"].(string)
			sess, _ := args["session"].(string)
			full, _ := args["full"].(bool)
			if strings.HasPrefix(ref, "-") || strings.HasPrefix(val, "--") || val == "-p" {
				return "", fmt.Errorf("browser ref and value cannot supply command options")
			}

			sid := sessionID(ctx)
			if sid == "" {
				return "", fmt.Errorf("browser requires an active Mote session")
			}
			name := browserSessionName(namespace, sid, sess)
			cmdArgs := []string{"--session", name}
			if allowed := egress.AllowedDomains(); len(allowed) > 0 {
				cmdArgs = append(cmdArgs, "--allowed-domains", strings.Join(allowed, ","))
			}
			if cfg.BrowserProvider != "" {
				cmdArgs = append(cmdArgs, "-p", cfg.BrowserProvider)
			}

			if !allowPrivate && !cfg.BrowserEgressIsolated && action != "close" {
				return "", fmt.Errorf("browser network access is disabled by Mote policy: enable permissions.allow_private_net in Mote config (MoteBench: 设置 → 权限与沙箱 → 允许访问私有网络和浏览器), or set web.browser_egress_isolated=true only when the host enforces browser egress isolation externally. Passing allow_private_net as a browser tool argument has no effect")
			}
			closeArgs := append(cmdArgs[:len(cmdArgs):len(cmdArgs)], "close")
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
				cmdArgs = append(cmdArgs, "close")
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
				cmd, err := sb.Command(ctx, binPath, cmdArgs...)
				if err != nil {
					return "", err
				}
				cmd.Dir = ws
				proc.ConfigureGroup(cmd)
				buf := proc.NewBoundedBuffer(0)
				cmd.Stdout = buf
				cmd.Stderr = buf
				if err = cmd.Start(); err == nil {
					if attachErr := proc.AttachGroup(cmd); attachErr != nil {
						return "", errors.Join(fmt.Errorf("attach browser process group: %w", attachErr), proc.KillGroup(cmd), cmd.Wait())
					}
					err = cmd.Wait()
					proc.ReleaseGroup(cmd)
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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

func browserSessionName(runtimeID, sessionID, label string) string {
	key := fmt.Sprintf("%q/%q/%q", runtimeID, sessionID, label)
	hash := sha256.Sum256([]byte(key))
	return "mote-" + hex.EncodeToString(hash[:16])
}
