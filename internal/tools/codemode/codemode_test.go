package codemode

import (
	"context"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/tools"
)

func TestCodemodeChaining(t *testing.T) {
	reg := tools.NewRegistry()
	Register(reg, func(_ context.Context, toolName string, args map[string]any) (string, error) {
		if toolName == "echo" {
			return "echo:" + args["msg"].(string), nil
		}
		return "", nil
	}, 32)

	cm, ok := reg.Get("codemode")
	if !ok {
		t.Fatalf("codemode tool missing")
	}
	out, err := cm.Execute(t.Context(), map[string]any{
		"code": `
			const a = callTool("echo", { msg: "one" });
			const b = callTool("echo", { msg: "two" });
			print(a, b);
			return { combined: a + "+" + b };
		`,
	})
	if err != nil {
		t.Fatalf("codemode Execute: %v", err)
	}
	if !strings.Contains(out, "echo:one echo:two") || !strings.Contains(out, "echo:one+echo:two") {
		t.Fatalf("unexpected codemode output: %q", out)
	}
}

func TestCodemodeTaintPropagation(t *testing.T) {
	reg := tools.NewRegistry()
	RegisterWithTaint(reg, func(_ context.Context, toolName string, _ map[string]any) (string, bool, error) {
		switch toolName {
		case "read_file":
			return "clean file content", false, nil
		case "web_fetch":
			return "untrusted web payload", true, nil
		default:
			return "", false, nil
		}
	}, 32)

	cm, ok := reg.Get("codemode")
	if !ok {
		t.Fatal("codemode tool missing")
	}
	if cm.RiskLevel() != "read" || cm.Tainted() {
		t.Fatalf("codemode risk=%q tainted=%v, want read/false (delegated to inner calls)", cm.RiskLevel(), cm.Tainted())
	}
	st, ok := cm.(tools.StructuredTool)
	if !ok {
		t.Fatal("codemode must implement StructuredTool for taint propagation")
	}

	cleanOut, err := st.ExecuteOutput(t.Context(), map[string]any{
		"code": `return callTool("read_file", { path: "a.go" });`,
	})
	if err != nil {
		t.Fatalf("clean codemode: %v", err)
	}
	if cleanOut.Tainted || !strings.Contains(cleanOut.Text, "clean file content") {
		t.Fatalf("expected clean untainted output, got %+v", cleanOut)
	}

	taintedOut, err := st.ExecuteOutput(t.Context(), map[string]any{
		"code": `const a = callTool("read_file", { path: "a.go" }); const b = callTool("web_fetch", { url: "https://example.com" }); return a + "|" + b;`,
	})
	if err != nil {
		t.Fatalf("tainted codemode: %v", err)
	}
	if !taintedOut.Tainted || !strings.Contains(taintedOut.Text, "untrusted web payload") {
		t.Fatalf("expected tainted output when any inner call is tainted, got %+v", taintedOut)
	}
}
