package coding

import (
	"bytes"
	"encoding/json"
	"fmt"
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

func TestListDirDoesNotReadFilesOrEmitNoisyHints(t *testing.T) {
	ws := t.TempDir()
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	list, _ := reg.Get("list_dir")
	for _, file := range []string{"app.toml", "readme.md", "app.YAML"} {
		if err := os.WriteFile(filepath.Join(ws, file), []byte("private value"), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := list.Execute(t.Context(), map[string]any{"path": "."})
		if err != nil || strings.Contains(out, "private value") || strings.Contains(out, "[hint]") {
			t.Fatalf("unexpected list_dir output: out=%q err=%v", out, err)
		}
	}
}

func TestReadFileJSONNo8KCapAndTruncatedStructureSummary(t *testing.T) {
	ws := t.TempDir()
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	rf, _ := reg.Get("read_file")

	// 1. A 14 KiB (~220 lines) JSON file must NOT be cut off at 8 KiB.
	items := make([]map[string]any, 50)
	for i := range items {
		items[i] = map[string]any{
			"id":    i + 1,
			"title": fmt.Sprintf("entry-%03d-%s", i+1, strings.Repeat("x", 180)),
		}
	}
	mediumJSON, err := json.MarshalIndent(map[string]any{"service": "catalog", "items": items}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(mediumJSON) <= 8192 || len(mediumJSON) >= 24000 {
		t.Fatalf("expected medium JSON between 8KB and 24KB, got %d bytes", len(mediumJSON))
	}
	if err := os.WriteFile(filepath.Join(ws, "medium.json"), mediumJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := rf.Execute(t.Context(), map[string]any{"path": "medium.json"})
	if err != nil {
		t.Fatalf("read_file medium.json: %v", err)
	}
	if !strings.Contains(out, "entry-050-") || strings.Contains(out, "[truncated") {
		t.Fatalf("14KB JSON should be returned completely with line numbers, got:\n%s", out[max(0, len(out)-400):])
	}

	// 2. A >1200-line JSON file truncated by normal line cap includes top-level JSON structure summary.
	bigItems := make([]map[string]any, 350)
	for i := range bigItems {
		bigItems[i] = map[string]any{"id": i + 1, "name": fmt.Sprintf("node-%d", i+1)}
	}
	bigJSON, err := json.MarshalIndent(map[string]any{"version": 3, "nodes": bigItems, "region": "ap"}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "large.json"), bigJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	largeOut, err := rf.Execute(t.Context(), map[string]any{"path": "large.json"})
	if err != nil {
		t.Fatalf("read_file large.json: %v", err)
	}
	for _, want := range []string{"top-level JSON structure:", `"nodes"`, `"region"`, `"version"`, "start_line="} {
		if !strings.Contains(largeOut, want) {
			t.Fatalf("truncated JSON output missing %q:\n%s", want, largeOut[max(0, len(largeOut)-500):])
		}
	}
}

func TestReadFileSupportsImagesDirectly(t *testing.T) {
	ws := t.TempDir()
	// Minimal PNG header + fixture bytes.
	pngBytes := []byte("\x89PNG\r\n\x1a\nfixture-image-bytes")
	if err := os.WriteFile(filepath.Join(ws, "screen.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	rf, _ := reg.Get("read_file")
	st, ok := rf.(tools.StructuredTool)
	if !ok {
		t.Fatal("read_file must implement tools.StructuredTool")
	}
	out, err := st.ExecuteOutput(t.Context(), map[string]any{"path": "screen.png"})
	if err != nil {
		t.Fatalf("read_file on image failed: %v", err)
	}
	if len(out.Images) != 1 || out.Images[0].MIMEType != "image/png" || out.Images[0].Data == "" {
		t.Fatalf("expected attached PNG image, got %+v", out)
	}
	if strings.Contains(out.Text, "Hex preview") {
		t.Fatalf("read_file returned hex dump instead of image attachment: %q", out.Text)
	}
}

func TestEditFileBatchAtomicAndMismatchDiagnostics(t *testing.T) {
	ws := t.TempDir()
	targetPath := filepath.Join(ws, "service.go")
	orig := "package service\n\nfunc Alpha() int {\n\treturn 1\n}\n\nfunc Beta() string {\n\treturn \"old\"\n}\n"
	if err := os.WriteFile(targetPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	ef, _ := reg.Get("edit_file")

	// 1. Atomic rollback when second hunk fails, with helpful mismatch hint.
	_, err := ef.Execute(t.Context(), map[string]any{
		"path": "service.go",
		"edits": []any{
			map[string]any{"target": "return 1", "replacement": "return 42"},
			map[string]any{"target": "    return \"old\"", "replacement": "    return \"new\""},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "edits[1]") || !strings.Contains(err.Error(), "whitespace/indentation mismatch") {
		t.Fatalf("expected edits[1] whitespace mismatch diagnostic, got: %v", err)
	}
	onDisk, _ := os.ReadFile(targetPath)
	if string(onDisk) != orig {
		t.Fatalf("failed batch edit was not atomic; disk modified:\n%s", string(onDisk))
	}

	// 2. Valid multi-hunk batch applies all edits in one transaction.
	res, err := ef.Execute(t.Context(), map[string]any{
		"path": "service.go",
		"edits": []any{
			map[string]any{"target": "return 1", "replacement": "return 42"},
			map[string]any{"target": "\treturn \"old\"", "replacement": "\treturn \"new\""},
		},
	})
	if err != nil || !strings.Contains(res, "Applied 2 edits") {
		t.Fatalf("batch edit failed: res=%q err=%v", res, err)
	}
	onDisk, _ = os.ReadFile(targetPath)
	if !strings.Contains(string(onDisk), "return 42") || !strings.Contains(string(onDisk), `return "new"`) {
		t.Fatalf("unexpected edited content:\n%s", string(onDisk))
	}

	// 3. Closest-line diagnostic when token partially matches.
	_, err = ef.Execute(t.Context(), map[string]any{
		"path":        "service.go",
		"target":      "func Beta(ctx context.Context) string {",
		"replacement": "func Beta() string {",
	})
	if err == nil || !strings.Contains(err.Error(), "closest line") {
		t.Fatalf("expected closest-line hint, got: %v", err)
	}
}

func TestFileStateCacheReadBeforeEditOverwriteAndExternalModification(t *testing.T) {
	ws := t.TempDir()
	var lines strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&lines, "line %02d = %d\n", i, i)
	}
	existing := filepath.Join(ws, "existing.txt")
	if err := os.WriteFile(existing, []byte(lines.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	rf, _ := reg.Get("read_file")
	wf, _ := reg.Get("write_file")
	ef, _ := reg.Get("edit_file")

	for _, tool := range []tools.Tool{rf, wf, ef} {
		if !strings.Contains(tool.Description(), "Do NOT call read_file after edit_file or write_file to verify changes") {
			t.Fatalf("%s missing no-verify description guidance: %s", tool.Name(), tool.Description())
		}
	}

	ctx := tools.WithFileStateCache(t.Context(), tools.NewFileStateCache())

	// 1. Creating a brand-new file via write_file needs NO prior read_file, and populates cache for follow-up edit_file!
	if _, err := wf.Execute(ctx, map[string]any{"path": "brand_new.txt", "content": "hello\nworld\n"}); err != nil {
		t.Fatalf("creating new file should not require prior read_file: %v", err)
	}
	if _, err := ef.Execute(ctx, map[string]any{"path": "brand_new.txt", "target": "world", "replacement": "mote"}); err != nil {
		t.Fatalf("edit_file immediately after write_file should use updated FileStateCache: %v", err)
	}

	// 2. Editing or overwriting an unread existing file MUST be rejected.
	if _, err := ef.Execute(ctx, map[string]any{"path": "existing.txt", "target": "line 01 = 1", "replacement": "line 01 = 99"}); err == nil || !strings.Contains(err.Error(), "read_file") {
		t.Fatalf("expected unread edit_file rejection, got: %v", err)
	}
	if _, err := wf.Execute(ctx, map[string]any{"path": "existing.txt", "content": "clobber"}); err == nil || !strings.Contains(err.Error(), "read_file") {
		t.Fatalf("expected unread overwrite rejection, got: %v", err)
	}

	// 3. Partial slice read allows targeted edit_file, but STILL rejects full write_file overwrite!
	if _, err := rf.Execute(ctx, map[string]any{"path": "existing.txt", "start_line": 1, "end_line": 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.Execute(ctx, map[string]any{"path": "existing.txt", "content": "clobber"}); err == nil || !strings.Contains(err.Error(), "partial read") {
		t.Fatalf("expected partial-read full overwrite rejection, got: %v", err)
	}
	if _, err := ef.Execute(ctx, map[string]any{"path": "existing.txt", "target": "line 01 = 1", "replacement": "line 01 = 100"}); err != nil {
		t.Fatalf("targeted edit_file after partial read should succeed: %v", err)
	}

	// 4. External disk modification behind the kernel's back MUST be caught and rejected until re-read.
	if err := os.WriteFile(existing, []byte("externally changed line 1\nexternally changed line 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ef.Execute(ctx, map[string]any{"path": "existing.txt", "target": "externally changed line 1", "replacement": "x"}); err == nil || !strings.Contains(err.Error(), "modified externally") {
		t.Fatalf("expected external modification error on edit_file, got: %v", err)
	}
	if _, err := wf.Execute(ctx, map[string]any{"path": "existing.txt", "content": "new full"}); err == nil || !strings.Contains(err.Error(), "modified externally") {
		t.Fatalf("expected external modification error on write_file, got: %v", err)
	}

	// 5. Re-reading the full file restores clean state and allows overwrite.
	if _, err := rf.Execute(ctx, map[string]any{"path": "existing.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.Execute(ctx, map[string]any{"path": "existing.txt", "content": "clean full rewrite\n"}); err != nil {
		t.Fatalf("full overwrite after full read_file should succeed: %v", err)
	}
}

func TestSpilledToolOutputReadableViaReadFileAndGrep(t *testing.T) {
	ws := t.TempDir()
	dataDir := t.TempDir()
	spillDir := tools.ToolOutputDir(dataDir)

	var big strings.Builder
	for i := 1; i <= 1200; i++ {
		if i == 750 {
			fmt.Fprintf(&big, "line %04d: CRITICAL_SPILL_NEEDLE_750 found here\n", i)
		} else {
			fmt.Fprintf(&big, "line %04d: ordinary verbose build output padding text 0123456789\n", i)
		}
	}
	preview, spillPath := tools.SpillOutputLimit(dataDir, "sess-spill", big.String(), 30720)
	if spillPath == "" || !strings.Contains(preview, spillPath) {
		t.Fatalf("expected >30KiB output to spill to disk, spillPath=%q", spillPath)
	}

	opts := Options{Workspace: ws, SpillDir: spillDir}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, opts)
	RegisterSearchWithOptions(reg, opts)
	rf, _ := reg.Get("read_file")
	grepTool, _ := reg.Get("grep")
	wf, _ := reg.Get("write_file")

	// 1. grep searches the spilled file outside Workspace cleanly.
	grepOut, err := grepTool.Execute(t.Context(), map[string]any{
		"path":    spillPath,
		"pattern": "CRITICAL_SPILL_NEEDLE_750",
	})
	if err != nil || !strings.Contains(grepOut, ":750:") || !strings.Contains(grepOut, "CRITICAL_SPILL_NEEDLE_750") {
		t.Fatalf("grep on spillPath failed: out=%q err=%v", grepOut, err)
	}

	// 2. read_file reads line slices from the spilled file cleanly.
	readOut, err := rf.Execute(t.Context(), map[string]any{
		"path":       spillPath,
		"start_line": 748,
		"end_line":   752,
	})
	if err != nil || !strings.Contains(readOut, "CRITICAL_SPILL_NEEDLE_750") {
		t.Fatalf("read_file on spillPath failed: out=%q err=%v", readOut, err)
	}

	// 3. Mutating tools (write_file) MUST still reject spillPath, and sibling files outside tool-output remain unreadable!
	if _, err := wf.Execute(t.Context(), map[string]any{"path": spillPath, "content": "tamper"}); err == nil {
		t.Fatal("write_file must not allow writing to read-only spill directory")
	}
	secretInDataDir := filepath.Join(dataDir, "mote.db")
	if err := os.WriteFile(secretInDataDir, []byte("sqlite-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Execute(t.Context(), map[string]any{"path": secretInDataDir}); err == nil {
		t.Fatal("read_file must only allow <DataDir>/tool-output, not sibling files in DataDir")
	}
}

func TestEditFileSmartQuoteAndTrailingSpaceFallback(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "quotes.txt")
	if err := os.WriteFile(target, []byte("msg := \u201chello\u201d   \ncomment := \"it\u2019s fine\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterFilesystem(reg, Options{Workspace: ws})
	ef, _ := reg.Get("edit_file")

	// Unambiguous smart-quote + trailing-whitespace target succeeds and preserves curly quotes outside replacement.
	if _, err := ef.Execute(t.Context(), map[string]any{
		"path":        "quotes.txt",
		"target":      "msg := \"hello\"\ncomment := \"it's fine\"",
		"replacement": "msg := \"updated\"\ncomment := \"it's fine\"",
	}); err != nil {
		t.Fatalf("expected unambiguous smart-quote/trailing-space fallback to succeed, got %v", err)
	}
	after, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(after), "msg := \"updated\"") {
		t.Fatalf("unexpected content after fuzzy edit: %q err=%v", after, err)
	}

	// Ambiguous smart-quote match (two lines normalize to the same ASCII quotes) must fail closed.
	ambig := filepath.Join(ws, "ambig.txt")
	if err := os.WriteFile(ambig, []byte("say(\u201chi\u201d)\nsay(\"hi\")\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ef.Execute(t.Context(), map[string]any{
		"path":        "ambig.txt",
		"target":      "say(\"hi\")",
		"replacement": "say(\"bye\")",
	}); err != nil {
		t.Fatalf("expected exact match on line 2 to succeed, got %v", err)
	}
	if err := os.WriteFile(ambig, []byte("say(\u201chi\u201d)  \nsay(\u201chi\u201d)\t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ef.Execute(t.Context(), map[string]any{
		"path":        "ambig.txt",
		"target":      "say(\"hi\")",
		"replacement": "say(\"bye\")",
	}); err == nil {
		t.Fatal("expected ambiguous fuzzy match to fail closed")
	}
}
