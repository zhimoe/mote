package coding

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/tools"
)

func TestGrepTruncationAndOptions(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("ignored.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&lines, "line %d: NeedleToken\n", i)
	}
	if err := os.WriteFile(filepath.Join(sub, "main.go"), []byte(lines.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "notes.txt"), []byte("before\nneedletoken here\nafter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "ignored.go"), []byte("NeedleToken in ignored file\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := tools.NewRegistry()
	RegisterSearch(reg, ws)
	grepTool, ok := reg.Get("grep")
	if !ok {
		t.Fatal("grep tool missing")
	}

	// 1. Truncation notice when limit is exceeded.
	out, err := grepTool.Execute(t.Context(), map[string]any{
		"pattern": "NeedleToken",
		"path":    "pkg",
		"glob":    "*.go",
		"limit":   5,
	})
	if err != nil {
		t.Fatalf("grep with limit failed: %v", err)
	}
	if !strings.Contains(out, "truncated at 5 matches") {
		t.Fatalf("expected truncation notice, got:\n%s", out)
	}
	if strings.Contains(out, "notes.txt") {
		t.Fatalf("glob *.go should exclude notes.txt:\n%s", out)
	}

	// 2. Subdirectory search honors .gitignore (with high limit so all files are scanned).
	out, err = grepTool.Execute(t.Context(), map[string]any{
		"pattern": "NeedleToken",
		"path":    "pkg",
		"glob":    "*.go",
		"limit":   50,
	})
	if err != nil {
		t.Fatalf("grep full subdir failed: %v", err)
	}
	if strings.Contains(out, "ignored.go") {
		t.Fatalf("gitignored file should be skipped in subdirectory search:\n%s", out)
	}
	if strings.Contains(out, "truncated") {
		t.Fatalf("15 matches with limit=50 should not report truncation:\n%s", out)
	}

	// 3. ignore_case + context + glob filter.
	out, err = grepTool.Execute(t.Context(), map[string]any{
		"pattern":     "NEEDLETOKEN",
		"path":        "pkg",
		"glob":        "*.txt",
		"ignore_case": true,
		"context":     1,
	})
	if err != nil {
		t.Fatalf("grep ignore_case+context failed: %v", err)
	}
	for _, want := range []string{"-1-before", ":2:needletoken here", "-3-after"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in context output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "truncated") {
		t.Fatalf("unexpected truncation notice for 1 match:\n%s", out)
	}
}

func TestGrepCleanOutputWithoutBenchmarkHints(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "dev.toml"), []byte("port = 4123\nport_backup = 5000"), 0600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterSearch(reg, ws)
	grepTool, _ := reg.Get("grep")
	for _, limit := range []int{1, 5} {
		out, err := grepTool.Execute(t.Context(), map[string]any{"pattern": "port", "limit": float64(limit)})
		if err != nil || !strings.Contains(out, "port = 4123") || strings.Contains(out, "[hint]") {
			t.Fatalf("unexpected grep output (limit=%d): out=%q err=%v", limit, out, err)
		}
	}
}
