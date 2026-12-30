package plugins

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/proc"
)

const maxHookOutputBytes = 32 << 10

// HookOutcome captures structured control and context outputs from plugin and
// command lifecycle hooks.
type HookOutcome struct {
	Blocked           bool
	Continue          bool
	Reason            string
	UpdatedArgs       map[string]any
	AdditionalContext string
}

type commandHookEntry struct {
	source     string
	event      string
	matcherRaw string
	matcher    *regexp.Regexp
	command    string
	timeout    time.Duration
}

type hooksFileSchema struct {
	Hooks map[string][]struct {
		Matcher    string `json:"matcher,omitempty"`
		Command    string `json:"command"`
		TimeoutSec int    `json:"timeout_sec,omitzero"`
	} `json:"hooks"`
}

func (m *Manager) loadCommandHooks() ([]commandHookEntry, []PluginInfo) {
	var paths []string
	paths = append(paths, filepath.Join(config.ConfigDir(), "hooks.json"))
	if m.trusted && m.workspace != "" {
		paths = append(paths, filepath.Join(m.workspace, ".mote", "hooks.json"))
	}

	defaultTimeout := time.Duration(cmp.Or(m.cfg.TimeoutSec, 30)) * time.Second
	var entries []commandHookEntry
	var infos []PluginInfo
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				infos = append(infos, PluginInfo{Name: "hooks:" + filepath.Base(filepath.Dir(p)), Path: p, Error: err.Error()})
			}
			continue
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			continue
		}
		var parsed hooksFileSchema
		if err := json.Unmarshal(data, &parsed, json.RejectUnknownMembers(true)); err != nil {
			infos = append(infos, PluginInfo{Name: "hooks:" + filepath.Base(filepath.Dir(p)), Path: p, Error: fmt.Sprintf("parse hooks.json: %v", err)})
			continue
		}
		var evNames []string
		for ev, list := range parsed.Hooks {
			ev = strings.TrimSpace(ev)
			if ev == "" {
				continue
			}
			for _, item := range list {
				cmdStr := strings.TrimSpace(item.Command)
				if cmdStr == "" {
					continue
				}
				var re *regexp.Regexp
				if pat := strings.TrimSpace(item.Matcher); pat != "" && pat != "*" {
					compiled, cErr := regexp.Compile("^(?:" + pat + ")$")
					if cErr != nil {
						infos = append(infos, PluginInfo{Name: "hooks:" + filepath.Base(filepath.Dir(p)), Path: p, Error: fmt.Sprintf("invalid hook matcher %q: %v", pat, cErr)})
						return nil, infos
					}
					re = compiled
				}
				to := defaultTimeout
				if item.TimeoutSec > 0 {
					to = time.Duration(item.TimeoutSec) * time.Second
				}
				entries = append(entries, commandHookEntry{
					source:     p,
					event:      ev,
					matcherRaw: strings.TrimSpace(item.Matcher),
					matcher:    re,
					command:    cmdStr,
					timeout:    to,
				})
				evNames = append(evNames, ev)
			}
		}
		if len(evNames) > 0 {
			infos = append(infos, PluginInfo{Name: "hooks:" + filepath.Base(filepath.Dir(p)), Path: p, Hooks: evNames})
		}
	}
	return entries, infos
}

func (h commandHookEntry) matches(payload map[string]any) bool {
	if h.matcher == nil {
		return true
	}
	toolName, _ := payload["tool"].(string)
	return h.matcher.MatchString(strings.TrimSpace(toolName))
}

type boundedBuf struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuf) Write(p []byte) (int, error) {
	orig := len(p)
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		if _, err := b.buf.Write(p); err != nil {
			return 0, err
		}
	}
	return orig, nil
}

func runSingleCommandHook(ctx context.Context, workspace string, h commandHookEntry, payload map[string]any) HookOutcome {
	if !h.matches(payload) {
		return HookOutcome{}
	}
	inputBytes, err := json.Marshal(payload)
	if err != nil {
		inputBytes = []byte("{}")
	}
	runCtx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd.exe", "/d", "/s", "/c", h.command)
	} else {
		cmd = exec.CommandContext(runCtx, "/bin/sh", "-c", h.command)
	}
	if workspace != "" {
		cmd.Dir = workspace
	}
	env := append(os.Environ(), "MOTE_HOOK_EVENT="+h.event)
	if workspace != "" {
		env = append(env, "MOTE_WORKSPACE="+workspace)
	}
	if sid, _ := payload["session_id"].(string); strings.TrimSpace(sid) != "" {
		env = append(env, "MOTE_SESSION_ID="+strings.TrimSpace(sid))
	}
	if toolName, _ := payload["tool"].(string); strings.TrimSpace(toolName) != "" {
		env = append(env, "MOTE_TOOL_NAME="+strings.TrimSpace(toolName))
	}
	cmd.Env = env
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = time.Second
	cmd.Stdin = bytes.NewReader(inputBytes)
	stdout := &boundedBuf{max: maxHookOutputBytes}
	stderr := &boundedBuf{max: maxHookOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	var runErr error
	if startErr := cmd.Start(); startErr != nil {
		runErr = startErr
	} else {
		if attachErr := proc.AttachGroup(cmd); attachErr != nil {
			slog.Debug("attach command hook process group", "event", h.event, "error", attachErr)
		}
		defer proc.ReleaseGroup(cmd)
		runErr = cmd.Wait()
		if runCtx.Err() != nil {
			_ = proc.KillGroup(cmd)
		}
	}
	outText := strings.TrimSpace(stdout.buf.String())
	errText := strings.TrimSpace(stderr.buf.String())

	if runErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok && exitErr.ExitCode() == 2 {
			reason := cmp.Or(errText, outText, fmt.Sprintf("blocked by command hook (%s)", filepath.Base(h.source)))
			if h.event == "stop" {
				return HookOutcome{Continue: true, Reason: reason}
			}
			return HookOutcome{Blocked: true, Reason: reason}
		}
		// User/workspace command hooks fail open on unexpected script errors so a
		// broken formatter or notification script does not brick the session.
		slog.Warn("command hook failed", "event", h.event, "source", h.source, "error", runErr, "stderr", errText)
		return HookOutcome{}
	}

	if outText == "" || !strings.HasPrefix(outText, "{") {
		return HookOutcome{}
	}
	var resp struct {
		Block             bool           `json:"block"`
		Continue          bool           `json:"continue"`
		Decision          string         `json:"decision"`
		Reason            string         `json:"reason"`
		UpdatedArgs       map[string]any `json:"updated_args"`
		UpdatedInput      map[string]any `json:"updatedInput"`
		AdditionalContext string         `json:"additional_context"`
		AdditionalCtxAlt  string         `json:"additionalContext"`
	}
	if err := json.Unmarshal([]byte(outText), &resp); err != nil {
		return HookOutcome{}
	}
	var out HookOutcome
	dec := strings.ToLower(strings.TrimSpace(resp.Decision))
	if resp.Block || dec == "deny" || dec == "block" {
		out.Blocked = true
		out.Reason = cmp.Or(strings.TrimSpace(resp.Reason), fmt.Sprintf("blocked by command hook (%s)", filepath.Base(h.source)))
	}
	if resp.Continue || dec == "continue" {
		out.Continue = true
		out.Reason = strings.TrimSpace(resp.Reason)
	}
	if len(resp.UpdatedArgs) > 0 {
		out.UpdatedArgs = resp.UpdatedArgs
	} else if len(resp.UpdatedInput) > 0 {
		out.UpdatedArgs = resp.UpdatedInput
	}
	out.AdditionalContext = cmp.Or(strings.TrimSpace(resp.AdditionalContext), strings.TrimSpace(resp.AdditionalCtxAlt))
	return out
}
