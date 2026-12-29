package plugins

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
        "command": "printf '%s' '{\"additional_context\":\"gofmt applied\"}'"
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

	// after_tool returns additional_context.
	_, _, _, _, extra := trusted.RunHooksDetailed(t.Context(), "after_tool", map[string]any{"tool": "write_file"})
	if extra != "gofmt applied" {
		t.Fatalf("expected additional_context, got %q", extra)
	}

	// stop hook requests continuation.
	_, cont, stopReason, _, _ := trusted.RunHooksDetailed(t.Context(), "stop", map[string]any{"session_id": "s1"})
	if !cont || stopReason != "run verification tests" {
		t.Fatalf("expected stop continuation, got cont=%v reason=%q", cont, stopReason)
	}
}
