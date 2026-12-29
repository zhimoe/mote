package security

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

func evalCommand(t *testing.T, pol *PolicyEngine, mode, cmd string) Decision {
	t.Helper()
	pol.SetMode(mode)
	d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd})
	return d
}

func TestAutoModeAllowsOrdinaryShellCommands(t *testing.T) {
	pol := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "auto"})
	commands := []string{
		"cd /Users/zhimoe/code/mote-bench && ls scripts dist bin 2>/dev/null && sed -n '1,60p' README.md | sed -n '1,60p'",
		"git status && git diff --stat",
		"ls | head -20 > list.txt",
		"python3 -c 'print(1)'",
		"sh -c 'true'",
		"node script.js",
		"go test ./... 2>&1",
		"unknown-tool --flag",
		"rm -rf build",
	}
	for _, cmd := range commands {
		if d, reason := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd}); d != DecisionAllow {
			t.Errorf("auto expected allow for %q, got %s (%s)", cmd, d, reason)
		}
	}
}

func TestAutoModeAsksDestructiveCommandsAndDeniesCatastrophic(t *testing.T) {
	pol := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "auto"})
	destructive := []string{
		"git reset --hard",
		"git -C repo reset --hard HEAD~1",
		"git clean -fd",
		"git push --force origin main",
		"git push -f",
		"git checkout -- .",
		"echo ok && git reset --hard",
	}
	for _, cmd := range destructive {
		if d, reason := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd}); d != DecisionAsk {
			t.Errorf("auto expected ask for destructive %q, got %s (%s)", cmd, d, reason)
		}
	}
	catastrophic := []string{
		"rm -r -f /", "rm -rf ~", "rm -rf $HOME", `sudo rm -rf "/"`,
		"mkfs.ext4 /dev/sda1", "dd if=/dev/zero of=/dev/sda", ":(){:|:&};:",
	}
	for _, cmd := range catastrophic {
		if d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd}); d != DecisionDeny {
			t.Errorf("auto expected deny for catastrophic %q, got %s", cmd, d)
		}
	}
	// yolo skips destructive-command prompts but keeps catastrophic denies.
	for _, cmd := range destructive {
		if d := evalCommand(t, pol, "yolo", cmd); d != DecisionAllow {
			t.Errorf("yolo expected allow for destructive %q, got %s", cmd, d)
		}
	}
	for _, cmd := range catastrophic {
		if d := evalCommand(t, pol, "yolo", cmd); d != DecisionDeny {
			t.Errorf("yolo expected deny for catastrophic %q, got %s", cmd, d)
		}
	}
	// Allow rules do not waive destructive-command review in auto mode.
	withAllow := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{
		Mode:  "auto",
		Allow: []string{"run_command(git *)"},
	})
	if d, _ := withAllow.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "git status"}); d != DecisionAllow {
		t.Fatalf("allow rule should permit git status, got %s", d)
	}
	if d, _ := withAllow.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "git reset --hard"}); d != DecisionAsk {
		t.Fatalf("allow rule must not waive destructive command review, got %s", d)
	}
}

func TestSensitivePathsRequireApprovalInAutoAndAllowInYolo(t *testing.T) {
	ws := t.TempDir()
	pol := NewPolicyEngine(ws, config.PermissionsConfig{Mode: "auto"})
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env.example"), []byte("EXAMPLE=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pol.SetMode("auto")
	for _, path := range []string{".env", ".env.local", "id_rsa", "certs/.netrc"} {
		if d, reason := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": path, "content": "x"}); d != DecisionAsk {
			t.Errorf("auto expected ask for sensitive path %q, got %s (%s)", path, d, reason)
		}
	}
	pol.SetMode("yolo")
	for _, path := range []string{".env", ".env.local", "id_rsa", "certs/.netrc"} {
		if d, reason := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": path, "content": "x"}); d != DecisionAllow {
			t.Errorf("yolo expected allow for sensitive path %q, got %s (%s)", path, d, reason)
		}
	}
	pol.SetMode("auto")
	if d, reason := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": ".env.example", "content": "x"}); d != DecisionAllow {
		t.Fatalf("expected .env.example allowed in auto, got %s (%s)", d, reason)
	}
	if d, reason := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": "src/main.go", "content": "x"}); d != DecisionAllow {
		t.Fatalf("expected workspace write allowed in auto, got %s (%s)", d, reason)
	}
}

func TestCredentialCommandsRequireApprovalInAutoAndAllowInYolo(t *testing.T) {
	pol := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "auto"})
	credential := []string{
		"cat ~/.ssh/id_rsa",
		"cat ~/.aws/credentials",
		"cat ~/.kube/config",
		"cat .netrc",
		"cat auth.json",
		"cat ~/.config/mote/credentials.json",
	}
	pol.SetMode("auto")
	for _, cmd := range credential {
		if d, reason := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd}); d != DecisionAsk {
			t.Errorf("auto expected ask for credential command %q, got %s (%s)", cmd, d, reason)
		}
	}
	// Session grants must not bypass sensitive credential checks in auto mode.
	pol.GrantSession("s1", "run_command", map[string]any{"command": "cat auth.json"})
	if d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "cat auth.json"}); d != DecisionAsk {
		t.Fatalf("session grant bypassed credential check: %s", d)
	}
	pol.SetMode("yolo")
	for _, cmd := range credential {
		if d, reason := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd}); d != DecisionAllow {
			t.Errorf("yolo expected allow for credential command %q, got %s (%s)", cmd, d, reason)
		}
	}
}

func TestRulesGlobMatchingAndPrecedence(t *testing.T) {
	ws := t.TempDir()
	pol := NewPolicyEngine(ws, config.PermissionsConfig{
		Mode:  "auto",
		Deny:  []string{"run_command(git status* --no-x)", "write_file(secrets/**)"},
		Ask:   []string{"shell(git push*)", "write_file(**/*.pem)"},
		Allow: []string{"run_command(git *)", "write_file(docs/**)"},
	})
	// deny > ask > allow
	if d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "git status --short --no-x"}); d != DecisionDeny {
		t.Fatalf("deny rule should win, got %s", d)
	}
	if d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "git push origin main"}); d != DecisionAsk {
		t.Fatalf("ask rule should beat allow rule, got %s", d)
	}
	if d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "git status --short"}); d != DecisionAllow {
		t.Fatalf("allow glob should match, got %s", d)
	}
	// Path patterns match relative, nested, and absolute targets.
	if d, _ := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": "secrets/prod.env", "content": "x"}); d != DecisionDeny {
		t.Fatalf("relative path deny failed: %s", d)
	}
	if d, _ := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": filepath.Join(ws, "secrets", "prod.env"), "content": "x"}); d != DecisionDeny {
		t.Fatalf("absolute path deny failed: %s", d)
	}
	if d, _ := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": "certs/key.pem", "content": "x"}); d != DecisionAsk {
		t.Fatalf("ask path rule failed: %s", d)
	}
	if d, _ := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": "docs/guide.md", "content": "x"}); d != DecisionAllow {
		t.Fatalf("allow path rule failed: %s", d)
	}
	// Rules apply to write_stdin input as shell commands.
	pol2 := NewPolicyEngine(ws, config.PermissionsConfig{Mode: "auto", Ask: []string{"run_command(rm *)"}})
	if d, _ := pol2.Evaluate("s1", "write_stdin", protocol.RiskExec, map[string]any{"text": "rm -rf build\n"}); d != DecisionAsk {
		t.Fatalf("run_command rule should cover write_stdin input, got %s", d)
	}
	// Ask rules stay explicit even in yolo.
	pol.SetMode("yolo")
	if d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "git push origin main"}); d != DecisionAsk {
		t.Fatalf("explicit ask rule must win in yolo, got %s", d)
	}
}

func TestAutoModeOutsideWorkspaceAndTempWrites(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "existing.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	pol := NewPolicyEngine(ws, config.PermissionsConfig{Mode: "auto"})
	if d, reason := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": filepath.Join(outside, "existing.txt"), "content": "x"}); d != DecisionAsk {
		t.Fatalf("existing outside file should ask, got %s (%s)", d, reason)
	}
	// New files in the system temp directory are allowed in auto mode.
	newTemp := filepath.Join(outside, "new.txt")
	if d, reason := pol.Evaluate("s1", "write_file", protocol.RiskWrite, map[string]any{"path": newTemp, "content": "x"}); d != DecisionAllow {
		t.Fatalf("new temp file should be allowed, got %s (%s)", d, reason)
	}
	// Exact session grant allows the repeated outside-workspace write.
	args := map[string]any{"path": filepath.Join(outside, "existing.txt"), "content": "x"}
	pol.GrantSession("s1", "write_file", args)
	if d, _ := pol.Evaluate("s1", "write_file", protocol.RiskWrite, args); d != DecisionAllow {
		t.Fatalf("session grant should allow repeated outside write, got %s", d)
	}
}

func TestAutoModeWriteStdin(t *testing.T) {
	pol := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "auto"})
	if d, reason := pol.Evaluate("s1", "write_stdin", protocol.RiskExec, map[string]any{"text": "y\n"}); d != DecisionAllow {
		t.Fatalf("auto expected write_stdin allow, got %s (%s)", d, reason)
	}
	if d, reason := pol.Evaluate("s1", "write_stdin", protocol.RiskExec, map[string]any{"text": "cat auth.json\n"}); d != DecisionAsk {
		t.Fatalf("auto expected sensitive write_stdin ask, got %s (%s)", d, reason)
	}
	if d, reason := pol.Evaluate("s1", "write_stdin", protocol.RiskExec, map[string]any{"text": "git reset --hard\n"}); d != DecisionAsk {
		t.Fatalf("auto expected destructive write_stdin ask, got %s (%s)", d, reason)
	}
	pol.SetMode("yolo")
	if d, reason := pol.Evaluate("s1", "write_stdin", protocol.RiskExec, map[string]any{"text": "git reset --hard\n"}); d != DecisionAllow {
		t.Fatalf("yolo expected destructive write_stdin allow, got %s (%s)", d, reason)
	}
	if d, reason := pol.Evaluate("s1", "write_stdin", protocol.RiskExec, map[string]any{"text": "cat auth.json\n"}); d != DecisionAllow {
		t.Fatalf("yolo expected sensitive write_stdin allow, got %s (%s)", d, reason)
	}
}

func TestBrowserConfirmationAndGrants(t *testing.T) {
	pol := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "auto"})
	for _, action := range []string{"eval", "download"} {
		args := map[string]any{"action": action, "ref": "@e1", "value": "x"}
		if d, _ := pol.Evaluate("s1", "browser", protocol.RiskExec, args); d != DecisionAsk {
			t.Errorf("auto expected browser %s ask, got %s", action, d)
		}
	}
	pol.GrantSession("s1", "browser", map[string]any{"action": "open", "url": "https://example.com/app"})
	if d, _ := pol.Evaluate("s1", "browser", protocol.RiskExec, map[string]any{"action": "eval", "value": "document.cookie", "url": "https://example.com/app"}); d != DecisionAsk {
		t.Fatalf("browser origin grant bypassed eval confirmation: %s", d)
	}
	pol.SetMode("yolo")
	for _, action := range []string{"eval", "download"} {
		args := map[string]any{"action": action, "ref": "@e1", "value": "x"}
		if d, _ := pol.Evaluate("s1", "browser", protocol.RiskExec, args); d != DecisionAllow {
			t.Errorf("yolo expected browser %s allow, got %s", action, d)
		}
	}
	pol.SetMode("auto")
	args := map[string]any{"action": "eval", "value": "1+1"}
	pol.GrantSession("s1", "browser", args)
	if d, _ := pol.Evaluate("s1", "browser", protocol.RiskExec, args); d != DecisionAllow {
		t.Fatalf("session grant should allow exact browser eval, got %s", d)
	}
	// Session grant on browser(eval) should cover subsequent eval calls in the same session,
	// without granting unrelated actions such as download.
	if d, _ := pol.Evaluate("s1", "browser", protocol.RiskExec, map[string]any{"action": "eval", "value": "document.title"}); d != DecisionAllow {
		t.Fatalf("session grant should allow subsequent browser eval in same session, got %s", d)
	}
	if d, _ := pol.Evaluate("s1", "browser", protocol.RiskExec, map[string]any{"action": "download", "ref": "@e1"}); d != DecisionAsk {
		t.Fatalf("browser eval grant must not waive download confirmation, got %s", d)
	}

	urlPol := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{
		Mode: "auto",
		Deny: []string{"web_fetch(evil.example)"},
		Ask:  []string{"web_fetch(https://good.example)"},
	})
	if d, _ := urlPol.Evaluate("s1", "web_fetch", protocol.RiskRead, map[string]any{"url": "https://good.example/docs"}); d != DecisionAsk {
		t.Fatalf("expected ask on good.example, got %s", d)
	}
	if d, _ := urlPol.Evaluate("s1", "web_fetch", protocol.RiskRead, map[string]any{"url": "https://other.test/?ref=https://good.example"}); d != DecisionAllow {
		t.Fatalf("URL query substring must not falsely trigger host rule, got %s", d)
	}
	if d, _ := urlPol.Evaluate("s1", "web_fetch", protocol.RiskRead, map[string]any{"urls": []string{"https://ok.test", "https://api.evil.example/v1"}}); d != DecisionDeny {
		t.Fatalf("expected multi-URL deny match on subdomain of evil.example, got %s", d)
	}
}
