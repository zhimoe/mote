package coding

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/tools"
)

func TestLanguageServer(t *testing.T) {
	if os.Getenv("MOTE_TEST_LSP") == "" {
		t.Skip("set MOTE_TEST_LSP for native gopls check")
	}
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	for file, data := range map[string]string{"go.mod": "module test\ngo 1.25\n", "main.go": "package main\nfunc hello() {}\nfunc main(){ hello() }\n"} {
		if err := os.WriteFile(ws+"/"+file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg := tools.NewRegistry()
	RegisterLSP(reg, ws, sandbox.New(ws, config.SandboxConfig{Mode: "read-only", Require: true, NoNetwork: true}))
	tool, _ := reg.Get("lsp")
	out, err := tool.Execute(t.Context(), map[string]any{"path": "main.go", "action": "definition", "line": 3, "column": 15})
	if err != nil || !strings.Contains(out, "main.go") {
		t.Fatalf("%q %v", out, err)
	}
}
func TestDeclarationRange(t *testing.T) {
	got := declarations("f.go", []byte("package f\nfunc (t T) Example() {\n}\n"))
	if len(got) != 1 || got[0].name != "Example" || got[0].end != 3 {
		t.Fatal(got)
	}
}
