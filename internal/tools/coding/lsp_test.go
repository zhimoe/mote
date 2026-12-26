package coding

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	RegisterLSP(reg, ws, sandbox.New(ws, config.SandboxConfig{Mode: "read-only", Require: true, NoNetwork: true}), nil)
	tool, _ := reg.Get("lsp")
	out, err := tool.Execute(t.Context(), map[string]any{"path": "main.go", "action": "definition", "line": 3, "column": 15})
	if err != nil || !strings.Contains(out, "main.go") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestLanguageWireInMemoryAndPolicy(t *testing.T) {
	ws := t.TempDir()
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()
	defer clientR.Close()
	defer serverW.Close()
	defer serverR.Close()
	defer clientW.Close()

	srvWire := languageWire{bufio.NewReader(serverR), serverW}
	cliWire := languageWire{bufio.NewReader(clientR), clientW}
	go func() {
		// 1. Read initialize and respond
		m, err := srvWire.read()
		if err != nil || m["method"] != "initialize" {
			return
		}
		_ = srvWire.send(lspObject{"id": 1, "result": lspObject{"capabilities": lspObject{}}})
		// 2. Drain initialized + textDocument/didOpen before sending server-initiated request
		for {
			msg, err := srvWire.read()
			if err != nil {
				return
			}
			if msg["method"] == "textDocument/didOpen" {
				break
			}
		}
		// 3. Send client/registerCapability request and verify null result reply (no error)
		_ = srvWire.send(lspObject{"id": 99, "method": "client/registerCapability", "params": lspObject{}})
		reply, err := srvWire.read()
		if err != nil || reply["id"] != float64(99) || reply["error"] != nil {
			return
		}
		uri := fileURI(filepath.Join(ws, "main.go"))
		_ = srvWire.send(lspObject{
			"method": "textDocument/publishDiagnostics",
			"params": lspObject{"uri": uri, "diagnostics": []any{lspObject{"message": "unused var"}}},
		})
	}()

	got, err := cliWire.query(ws, "main.go", "package main\n", "go", "diagnostics", 1, 1)
	if err != nil || !strings.Contains(got, "unused var") {
		t.Fatalf("wire diagnostics = %q err=%v", got, err)
	}

	// Verify RegisterLSP enforces allow policy.
	if err := os.WriteFile(filepath.Join(ws, "secret.go"), []byte("package secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterLSP(reg, ws, sandbox.New(ws, config.SandboxConfig{Mode: "read-only"}), func(_ context.Context, path string) bool {
		return path != "secret.go"
	})
	tool, _ := reg.Get("lsp")
	if _, err := tool.Execute(t.Context(), map[string]any{"path": "secret.go", "action": "diagnostics"}); err == nil {
		t.Fatal("expected LSP policy deny for secret.go")
	}
}

func TestDeclarationRangeAndRepoMap(t *testing.T) {
	got := declarations("f.go", []byte("package f\nfunc (t T) Example() {\n}\n"))
	if len(got) != 1 || got[0].name != "Example" || got[0].end != 3 {
		t.Fatal(got)
	}
	// Indented local const/let/var inside functions should not pollute JS/TS declarations.
	jsDecls := declarations("app.ts", []byte("export const TOP = 1\nexport function run() {\n  const localVal = 2\n  let tmp = 3\n}\n"))
	for _, d := range jsDecls {
		if d.name == "localVal" || d.name == "tmp" {
			t.Fatalf("unexpected local variable declaration: %+v", d)
		}
	}

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.c"), []byte("struct Point { int x; };\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "secret.go"), []byte("package s\nfunc HiddenSecret() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterSymbols(reg, ws, func(_ context.Context, path string) bool { return path != "secret.go" })
	tool, ok := reg.Get("repo_map")
	if !ok {
		t.Fatal("missing repo_map tool")
	}
	out, err := tool.Execute(t.Context(), map[string]any{"query": "Point"})
	if err != nil || !strings.Contains(out, "Point") || strings.Contains(out, "HiddenSecret") {
		t.Fatalf("repo_map = %q err=%v", out, err)
	}
}
