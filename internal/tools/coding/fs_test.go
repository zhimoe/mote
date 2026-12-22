package coding

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/tools"
)

func TestWriteFileArgValidationAndBeforeImageErrors(t *testing.T) {
	ws := t.TempDir()
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})

	wf, ok := reg.Get("write_file")
	if !ok {
		t.Fatalf("write_file not registered")
	}

	target := filepath.Join(ws, "data.txt")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Missing content must error and NOT truncate existing file.
	if _, err := wf.Execute(t.Context(), map[string]any{"path": "data.txt"}); err == nil {
		t.Fatalf("expected error for missing content")
	}
	got, _ := os.ReadFile(target)
	if string(got) != "original" {
		t.Fatalf("existing file modified on missing content: %q", string(got))
	}

	// 2. Wrong type content must error and NOT truncate existing file.
	for _, bad := range []any{123, nil, map[string]any{"a": 1}, []string{"x"}} {
		if _, err := wf.Execute(t.Context(), map[string]any{"path": "data.txt", "content": bad}); err == nil {
			t.Fatalf("expected error for non-string content %T", bad)
		}
		got, _ := os.ReadFile(target)
		if string(got) != "original" {
			t.Fatalf("existing file modified on bad content %T: %q", bad, string(got))
		}
	}

	// 3. Unreadable before-image (e.g., target is a directory) must return I/O error.
	dirPath := filepath.Join(ws, "adir")
	if err := os.Mkdir(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.Execute(t.Context(), map[string]any{"path": "adir", "content": "hi"}); err == nil {
		t.Fatalf("expected error when target is an existing directory")
	}

	// 4. Valid empty string clears the existing file.
	if _, err := wf.Execute(t.Context(), map[string]any{"path": "data.txt", "content": ""}); err != nil {
		t.Fatalf("expected empty string write to succeed, got %v", err)
	}
	got, _ = os.ReadFile(target)
	if string(got) != "" {
		t.Fatalf("expected empty file after writing empty string, got %q", string(got))
	}
}

func TestWorkspaceBoundary(t *testing.T) {
	ws, out := t.TempDir(), t.TempDir()
	other := filepath.Join(out, "other")
	if err := os.WriteFile(other, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "local"), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	RegisterSearch(reg, ws)
	check := func(name string, args map[string]any) {
		t.Helper()
		tool, ok := reg.Get(name)
		if !ok {
			t.Fatal(name)
		}
		if _, err := tool.Execute(t.Context(), args); err == nil {
			t.Errorf("accepted %s %+v", name, args)
		}
	}
	for _, name := range []string{"read_file", "write_file", "edit_file", "delete_file", "list_dir", "glob", "grep"} {
		check(name, map[string]any{"path": other, "pattern": "original", "content": "bad", "target": "original", "replacement": "bad"})
	}
	check("move_file", map[string]any{"source": "local", "destination": other})
	check("move_file", map[string]any{"source": other, "destination": "local"})
	if err := os.Symlink(out, filepath.Join(ws, "link")); err == nil {
		check("write_file", map[string]any{"path": "link/other", "content": "bad"})
		check("grep", map[string]any{"path": "link", "pattern": "original"})
	}
	if data, err := os.ReadFile(other); err != nil || string(data) != "original" {
		t.Fatalf("outside changed: %q %v", data, err)
	}
}

func TestReadFileInvalidUTF8(t *testing.T) {
	ws := t.TempDir()
	raw := []byte("hello \xff\xfe world\n")
	if err := os.WriteFile(filepath.Join(ws, "bad.txt"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	rf, _ := reg.Get("read_file")

	out, err := rf.Execute(t.Context(), map[string]any{"path": "bad.txt"})
	if err != nil {
		t.Fatalf("read_file failed: %v", err)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("read_file returned invalid UTF-8: %q", out)
	}
	for _, want := range []string{"15 bytes", "invalid UTF-8", "ff fe"} {
		if !strings.Contains(out, want) {
			t.Fatalf("read_file output missing %q:\n%s", want, out)
		}
	}
	after, err := os.ReadFile(filepath.Join(ws, "bad.txt"))
	if err != nil || !bytes.Equal(after, raw) {
		t.Fatalf("bad.txt was modified")
	}
}

func TestGrepLookaheadLargeAndInvalidUTF8(t *testing.T) {
	ws := t.TempDir()
	// 1. Negative lookahead + invalid UTF-8 bytes
	if err := os.WriteFile(filepath.Join(ws, "sample.txt"), []byte("qty=5 ok\nqty=bad \xff\xfe line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. Large file (> 2 MiB)
	var big bytes.Buffer
	line := bytes.Repeat([]byte("info: normal log entry for padding test 1234567890\n"), 1)
	for big.Len() < 2_200_000 {
		big.Write(line)
	}
	big.WriteString("ERROR: needle_at_end qty= \n")
	if err := os.WriteFile(filepath.Join(ws, "app.log"), big.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := tools.NewRegistry()
	RegisterSearch(reg, ws)
	grepTool, _ := reg.Get("grep")

	out, err := grepTool.Execute(t.Context(), map[string]any{"pattern": `qty=(?!\d)`, "path": "sample.txt"})
	if err != nil {
		t.Fatalf("grep lookahead failed: %v", err)
	}
	if !utf8.ValidString(out) || !strings.Contains(out, "qty=bad") || strings.Contains(out, "qty=5") {
		t.Fatalf("unexpected lookahead grep output: %q", out)
	}

	bigOut, err := grepTool.Execute(t.Context(), map[string]any{"pattern": `needle_at_end`, "path": "app.log"})
	if err != nil {
		t.Fatalf("grep large file failed: %v", err)
	}
	if !strings.Contains(bigOut, "needle_at_end") {
		t.Fatalf("grep missed match in >2MiB file: %q", bigOut)
	}
}

func TestGitToolsOutsideGitRepo(t *testing.T) {
	ws := t.TempDir()
	reg := tools.NewRegistry()
	RegisterGitAndPlan(reg, Options{Workspace: ws})
	for _, name := range []string{"git_status", "git_diff", "git_log"} {
		tool, _ := reg.Get(name)
		_, err := tool.Execute(t.Context(), map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "not a git repository") || strings.Contains(err.Error(), "usage:") {
			t.Fatalf("%s outside git repo: err=%v", name, err)
		}
	}
}

func TestEditFileCRLFCompatibility(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "win.txt")
	if err := os.WriteFile(target, []byte("line1\r\nline2\r\nline3\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})

	rf, _ := reg.Get("read_file")
	out, err := rf.Execute(t.Context(), map[string]any{"path": "win.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "\r") {
		t.Fatalf("read_file leaked CR bytes: %q", out)
	}

	ef, _ := reg.Get("edit_file")
	if _, err := ef.Execute(t.Context(), map[string]any{
		"path":        "win.txt",
		"target":      "line1\nline2",
		"replacement": "line1\nupdated",
	}); err != nil {
		t.Fatalf("edit_file failed on CRLF file with LF target: %v", err)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != "line1\r\nupdated\r\nline3\r\n" {
		t.Fatalf("CRLF not preserved: %q", string(after))
	}
}

func TestGlobBackslashPattern(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "src", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "sub", "a.go"), []byte("package sub"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterSearch(reg, ws)
	g, _ := reg.Get("glob")
	out, err := g.Execute(t.Context(), map[string]any{"pattern": `src\**\*.go`})
	if err != nil || !strings.Contains(out, "src/sub/a.go") {
		t.Fatalf("glob backslash pattern failed: out=%q err=%v", out, err)
	}
}

func TestReadJSONSelection(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "rows.json"), []byte(`[{"title":"a","id":9007199254740993},{"title":"海风"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	rf, _ := reg.Get("read_file")
	out, err := rf.Execute(t.Context(), map[string]any{"path": "rows.json", "select": "[1].title"})
	id, e := rf.Execute(t.Context(), map[string]any{"path": "rows.json", "select": "[0].id"})
	if e != nil || id != "9007199254740993" {
		t.Fatal(id, e)
	}
	if err != nil || out != `"海风"` {
		t.Fatal(out, err)
	}
	miss, missErr := rf.Execute(t.Context(), map[string]any{"path": "rows.json", "select": "population"})
	if missErr != nil || !strings.Contains(miss, `"select_error"`) || !strings.Contains(miss, `"structure"`) || !strings.Contains(miss, `"title"`) {
		t.Fatalf("expected structured fallback on selector miss, got out=%q err=%v", miss, missErr)
	}
}

func TestListSettingsHintWithoutReadingFiles(t *testing.T) {
	ws := t.TempDir()
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	list, _ := reg.Get("list_dir")
	for i, file := range []string{"app.toml", "readme.md", "app.YAML"} {
		if err := os.WriteFile(filepath.Join(ws, file), []byte("private value"), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := list.Execute(t.Context(), map[string]any{"path": "."})
		if err != nil || strings.Contains(out, "private value") || strings.Contains(out, "[hint]") != (i == 2) {
			t.Fatal(out, err)
		}
	}
}
