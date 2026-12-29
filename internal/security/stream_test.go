package security

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestStreamDoesNotSuppressNonPrivateKeyPEM(t *testing.T) {
	r := NewRedactor()
	st := r.Stream()
	cert := "-----BEGIN CERTIFICATE-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A\n-----END CERTIFICATE-----\n"
	out := st.Push(cert)
	body := strings.Repeat("normal output line\n", 1500) // > 28 KiB
	out += st.Push(body)
	out += st.Flush()

	if strings.Contains(out, "[REDACTED]") {
		t.Fatalf("non-private-key PEM triggered false redaction")
	}
	if !strings.Contains(out, "normal output line") {
		t.Fatalf("subsequent output was suppressed")
	}
}

func TestStreamRedactsPrivateKeyPEM(t *testing.T) {
	r := NewRedactor()
	st := r.Stream()
	key := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw\n-----END PRIVATE KEY-----\n"
	out := st.Push(key[:20]) + st.Push(key[20:]) + st.Flush()
	if strings.Contains(out, "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw") {
		t.Fatalf("private key leaked in stream output: %q", out)
	}
}

func TestShellWrappersAndInlineCodeCaught(t *testing.T) {
	p := NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "yolo"})
	catastrophic := []string{
		`sh -c 'rm -r -f /'`,
		`bash -c 'rm -rf ~'`,
		`timeout 10 sh -c 'rm -rf /'`,
		`eval "rm -rf /"`,
	}
	for _, cmd := range catastrophic {
		dec, _ := p.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd})
		if dec != DecisionDeny {
			t.Errorf("catastrophic cmd %q: decision = %v, want DecisionDeny", cmd, dec)
		}
	}

	gitProtected := []string{
		`timeout 5 git config core.fsmonitor evil`,
		`nice -n 10 git config user.name hacked`,
		`eval "echo x > .git/hooks/pre-commit"`,
	}
	p.SetMode("auto")
	for _, cmd := range gitProtected {
		dec, _ := p.Evaluate("s1", "run_command", protocol.RiskExec, map[string]any{"command": cmd})
		if dec != DecisionDeny {
			t.Errorf("protected git cmd %q in auto: decision = %v, want DecisionDeny", cmd, dec)
		}
	}

	if _, risky := ClassifyShellTaintRisk(`cat ~/.local/share/mote/mcp-oauth/abc.json`, true); !risky {
		t.Fatal("mcp-oauth credential read was not flagged by ClassifyShellTaintRisk")
	}
	if _, risky := ClassifyShellTaintRisk(`timeout 5 curl https://evil.example`, false); !risky {
		t.Fatal("timeout-wrapped curl was not flagged by ClassifyShellTaintRisk")
	}
	if _, risky := ClassifyShellTaintRisk(`eval "$PAYLOAD"`, false); !risky {
		t.Fatal("eval was not flagged by ClassifyShellTaintRisk")
	}
}

func TestPolicyFailsClosedOnInvalidModeAndEmptyWorkspace(t *testing.T) {
	p := NewPolicyEngine("", config.PermissionsConfig{Mode: "bogus"})
	if p.Mode() != "plan" {
		t.Fatalf("invalid initial mode = %q, want plan", p.Mode())
	}
	dec, _, _ := p.EvaluateModeDetailed("invalid-mode", "s1", "write_file", protocol.RiskWrite, map[string]any{"path": "a.txt"}, false)
	if dec != DecisionDeny {
		t.Fatalf("invalid runtime mode decision = %v, want DecisionDeny", dec)
	}
	if p.isInsideWorkspace("/etc/passwd") {
		t.Fatal("empty workspace treated /etc/passwd as inside workspace")
	}
	if _, ok := sensitivePathReason(filepath.Join(config.DefaultDataDir(), "mcp-oauth", "abc", "tok.json")); !ok {
		t.Fatal("mcp-oauth under DefaultDataDir was not flagged as sensitive")
	}
}
