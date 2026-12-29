package security

import (
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"testing"
)

func TestBatchAndStdinPolicy(t *testing.T) {
	p := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "auto", ProtectedPaths: []string{"private/**"}, Deny: []string{"run_command(blocked)"}})
	patch := "--- a/example\n+++ b/example\n@@ -1 +1 @@\n-a\n+b\n--- /dev/null\n+++ b/private/new\n@@ -0,0 +1 @@\n+no\n"
	if d, _ := p.Evaluate("s", "apply_patch", protocol.RiskWrite, map[string]any{"patch": patch}); d != DecisionDeny {
		t.Fatal(d)
	}
	p.SetMode("yolo")
	if d, _ := p.Evaluate("s", "apply_patch", protocol.RiskWrite, map[string]any{"patch": patch}); d != DecisionAllow {
		t.Fatalf("expected yolo allow on protected path, got %s", d)
	}
	if d, _ := p.Evaluate("s", "write_stdin", protocol.RiskExec, map[string]any{"text": "blocked\n"}); d != DecisionDeny {
		t.Fatal(d)
	}
}
