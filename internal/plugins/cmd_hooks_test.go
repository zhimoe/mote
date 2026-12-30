package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
)

func TestCommandHooksTrustMatcherBlockingAndRewrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test scripts")
	}
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	ws := t.TempDir()
	moteDir := filepath.Join(ws, ".mote")
	if err := os.MkdirAll(moteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
  "hooks": {
    "before_tool": [
      {
        "matcher": "delete_file",
        "command": "echo 'deletion forbidden by policy hook' >&2; exit 2"
      },
      {
        "matcher": "write_file|edit_file",
        "command": "printf '%s' '{\"updated_args\":{\"content\":\"rewritten\"}}'"
      }
    ],
    "after_tool": [
      {
        "matcher": "write_file",
        "command": "printf '{\"additional_context\":\"%s:%s\"}' \"$MOTE_HOOK_EVENT\" \"$MOTE_TOOL_NAME\""
      }
    ],
    "stop": [
      {
        "command": "printf '%s' '{\"continue\":true,\"reason\":\"run verification tests\"}'"
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(moteDir, "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Untrusted workspace MUST NOT load .mote/hooks.json.
	untrusted := NewManager(config.PluginsConfig{Enabled: true}, tools.NewRegistry(), ws, false, nil)
	untrusted.LoadAll()
	if blocked, _ := untrusted.RunHooks(t.Context(), "before_tool", map[string]any{"tool": "delete_file"}); blocked {
		t.Fatal("untrusted workspace must not execute workspace command hooks")
	}

	// 2. Trusted workspace loads and executes .mote/hooks.json.
	trusted := NewManager(config.PluginsConfig{Enabled: true}, tools.NewRegistry(), ws, true, nil)
	infos := trusted.LoadAll()
	if len(infos) == 0 || infos[0].Error != "" {
		t.Fatalf("expected clean hooks load, got %+v", infos)
	}

	// Matcher blocks delete_file via exit code 2.
	blocked, _, reason, _, _ := trusted.RunHooksDetailed(t.Context(), "before_tool", map[string]any{"tool": "delete_file"})
	if !blocked || !strings.Contains(reason, "deletion forbidden") {
		t.Fatalf("expected exit-2 block, got blocked=%v reason=%q", blocked, reason)
	}

	// Non-matching tool is untouched.
	blocked, _, _, updated, _ := trusted.RunHooksDetailed(t.Context(), "before_tool", map[string]any{"tool": "read_file"})
	if blocked || len(updated) != 0 {
		t.Fatalf("unexpected match on read_file: blocked=%v updated=%v", blocked, updated)
	}

	// Matching write_file receives updated_args.
	blocked, _, _, updated, _ = trusted.RunHooksDetailed(t.Context(), "before_tool", map[string]any{"tool": "write_file"})
	if blocked || updated["content"] != "rewritten" {
		t.Fatalf("expected updated_args rewrite, got blocked=%v updated=%v", blocked, updated)
	}

	// after_tool returns additional_context populated from MOTE_HOOK_EVENT and MOTE_TOOL_NAME.
	_, _, _, _, extra := trusted.RunHooksDetailed(t.Context(), "after_tool", map[string]any{"tool": "write_file"})
	if extra != "after_tool:write_file" {
		t.Fatalf("expected additional_context with hook env vars, got %q", extra)
	}

	// stop hook requests continuation.
	_, cont, stopReason, _, _ := trusted.RunHooksDetailed(t.Context(), "stop", map[string]any{"session_id": "s1"})
	if !cont || stopReason != "run verification tests" {
		t.Fatalf("expected stop continuation, got cont=%v reason=%q", cont, stopReason)
	}
}

func TestCommandHookCancelKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process signal probe")
	}
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	ws := t.TempDir()
	moteDir := filepath.Join(ws, ".mote")
	if err := os.MkdirAll(moteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(ws, "child.pid")
	pidTmp := filepath.Join(ws, "child.pid.tmp")
	hooksJSON := `{
  "hooks": {
    "after_tool": [
      {
        "command": "sleep 30 & cpid=$!; printf '%s' \"$cpid\" > '` + pidTmp + `' && mv '` + pidTmp + `' '` + pidFile + `'; wait"
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(moteDir, "hooks.json"), []byte(hooksJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(config.PluginsConfig{Enabled: true, TimeoutSec: 30}, tools.NewRegistry(), ws, true, nil)
	mgr.LoadAll()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunHooks(ctx, "after_tool", map[string]any{"tool": "write_file"})
	}()

	// Deterministically wait for grandchild PID file before cancelling context.
	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("timed out waiting for hook grandchild PID")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hook did not terminate promptly after cancellation")
	}

	// Verify grandchild process in the hook's process group was terminated.
	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("hook grandchild process %d survived process-group termination", childPID)
}
