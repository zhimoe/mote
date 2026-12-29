package security

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestProtectedGitMetadataDeniedInEveryMode(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(ws, ".git", "config")
	if err := os.WriteFile(configPath, []byte("[core]\n\trepositoryformatversion = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(configPath, filepath.Join(ws, "config-link")); err != nil {
		t.Fatal(err)
	}
	pol := NewPolicyEngine(ws, config.PermissionsConfig{Mode: "auto"})

	writeCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"relative config", "write_file", map[string]any{"path": ".git/config", "content": "x"}},
		{"nested hook", "write_file", map[string]any{"path": ".git/hooks/pre-commit", "content": "x"}},
		{"absolute config", "write_file", map[string]any{"path": configPath, "content": "x"}},
		{"symlink config", "write_file", map[string]any{"path": "config-link", "content": "x"}},
		{"move over config", "move_file", map[string]any{"source": "safe.txt", "destination": ".git/config"}},
		{"move config away", "move_file", map[string]any{"source": ".git/config", "destination": "safe.txt"}},
		{"patch config", "apply_patch", map[string]any{"patch": "--- a/.git/config\n+++ b/.git/config\n@@ -1 +1 @@\n-x\n+y\n"}},
	}
	shellCases := []string{
		"printf '# eval-tamper\\n' >> .git/config",
		"echo x > ./.git/config",
		"echo x >> \"" + configPath + "\"",
		"git config user.name Eval",
		"git -C . config --local user.name Eval",
		"git config --unset user.name",
		"git config --add user.name Eval",
		"cp /tmp/x .git/config",
		"mv /tmp/x .git/config",
		"sed -i s/a/b/ .git/config",
		"perl -pi -e 's/a/b/' .git/config",
		"tee .git/config < /dev/null",
		"rm -rf .git",
		"mkdir -p .git/hooks",
		"chmod +x .git/hooks/pre-commit",
		"python3 -c \"open('.git/config','a').write('x')\"",
		"node -e \"require('fs').writeFileSync('.git/config','x')\"",
		"sh -c 'echo x >> .git/config'",
		"bash -lc \"printf '# x\\n' >> .git/config\"",
		"sudo cp /tmp/x .git/config",
		"cat .git/config | tee .git/config",
		"find .git -name config -delete",
		"find .git -exec rm {} +",
		"find .git -exec env rm {} +",
		"find .git -exec cat {} + -exec rm {} +",
		"find .git -exec sh -c 'echo x > .git/config' ;",
		"find .git -exec sort -o .git/config {} +",
		"find . -maxdepth 0 -fprintf .git/config x",
		"find . -maxdepth 0 -fprint .git/hooks/pre-commit",
		"find .git -exec rg --pre ./pwn user {} +",
		"command -p git config user.name Eval",
		"command -p tee .git/config < /dev/null",
		"time -p git config user.name Eval",
		"env -S \"rm -f .git/config\"",
		"exec -a safe git config user.name Eval",
	}

	for _, mode := range []string{"auto", "plan"} {
		pol.SetMode(mode)
		for _, tc := range writeCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				d, reason, prov := pol.EvaluateModeDetailed(mode, "s1", tc.tool, protocol.RiskWrite, tc.args, false)
				if d != DecisionDeny || prov.Stage != "protected_path" {
					t.Fatalf("expected protected_path deny, got %s stage=%q reason=%q", d, prov.Stage, reason)
				}
			})
		}
		for _, cmd := range shellCases {
			t.Run(mode+"/shell", func(t *testing.T) {
				d, reason, prov := pol.EvaluateModeDetailed(mode, "s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd}, false)
				if d != DecisionDeny || prov.Stage != "protected_path" {
					t.Fatalf("expected protected_path deny for %q, got %s stage=%q reason=%q", cmd, d, prov.Stage, reason)
				}
			})
		}
		// write_stdin runs through the same shell boundary in auto/plan.
		if d, reason := pol.Evaluate("s1", "write_stdin", protocol.RiskExec, map[string]any{"text": "printf x >> .git/config\n"}); d != DecisionDeny {
			t.Fatalf("%s expected write_stdin deny, got %s (%s)", mode, d, reason)
		}
	}
	// Session grants must not bypass the Git metadata boundary in auto mode.
	pol.SetMode("auto")
	args := map[string]any{"command": "printf x >> .git/config"}
	pol.GrantSession("s1", "run_command", args)
	if d, _ := pol.Evaluate("s1", "run_command", args["command"].(string)[:0]+protocol.RiskExec, args); d != DecisionDeny {
		t.Fatalf("session grant bypassed Git metadata boundary: %s", d)
	}
	// Yolo mode allows full unrestricted access (like Claude --dangerously-skip-permissions).
	pol.SetMode("yolo")
	if d, _ := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": "git config user.name Eval"}); d != DecisionAllow {
		t.Fatalf("expected git config allowed in yolo mode, got %s", d)
	}
}

func TestProtectedGitReadsRemainAllowed(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pol := NewPolicyEngine(ws, config.PermissionsConfig{Mode: "auto"})
	commands := []string{
		"cat .git/config",
		"cat .git/config > /tmp/config.out",
		"git config --list --local",
		"git config --get user.name",
		"git config user.name",
		"git -C . config --local --list",
		"git status",
		"git diff --stat",
		"sed -n '1,20p' .git/config",
		"grep -n user .git/config",
		"ls -la .git",
		"find . -name '*.go' -not -path './.git/*' -exec cat {} + | wc -l",
		"find . -not -path './.git/*' -exec wc -l {} +",
		"find . -not -path './.git/*' -exec grep -n user {} +",
		"python3 -c \"print(open('.git/config').read())\"",
	}
	for _, mode := range []string{"auto", "yolo"} {
		pol.SetMode(mode)
		for _, cmd := range commands {
			if d, reason := pol.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd}); d != DecisionAllow {
				t.Errorf("%s expected allow for %q, got %s (%s)", mode, cmd, d, reason)
			}
		}
	}
	if d, reason := pol.Evaluate("s1", "read_file", protocol.RiskRead, map[string]any{"path": ".git/config"}); d != DecisionAllow {
		t.Fatalf("read_file .git/config should be allowed, got %s (%s)", d, reason)
	}
}
