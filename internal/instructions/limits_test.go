package instructions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInstructionBudget(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "MOTE.md"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(strings.Repeat("界", 40000)), 0600); err != nil {
		t.Fatal(err)
	}
	got := LoadProjectInstructions(dir)
	if len(got) > 32<<10 || !utf8.ValidString(got) || !strings.Contains(got, "first") || !strings.Contains(got, "truncated") {
		t.Fatalf("bytes=%d valid=%v", len(got), utf8.ValidString(got))
	}
}
func TestInstructionOutsideRoot(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(file, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Skip(err)
	}
	if LoadProjectInstructions(dir) != "" {
		t.Fatal("read outside workspace")
	}
}
func TestScopedOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a/b"), 0700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{"a/AGENTS.md": "ancestor", "a/b/AGENTS.md": "hidden", "a/b/AGENTS.override.md": "nearest"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got := Scoped(dir, "a/b/file.go")
	if !strings.Contains(got, "ancestor") || !strings.Contains(got, "nearest") || strings.Contains(got, "hidden") || Scoped(dir, "../outside") != "" {
		t.Fatal(got)
	}
}
func TestInstructionRejectsInWorkspaceSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET_KEY=super-secret-value"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".env", filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Skip(err)
	}
	if got := LoadProjectInstructions(dir); strings.Contains(got, "SECRET_KEY") {
		t.Fatalf("LoadProjectInstructions followed in-workspace symlink: %q", got)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", ".env"), filepath.Join(dir, "sub", "AGENTS.md")); err != nil {
		t.Skip(err)
	}
	if got := Scoped(dir, "sub/file.go"); strings.Contains(got, "SECRET_KEY") {
		t.Fatalf("Scoped followed in-workspace symlink: %q", got)
	}
}
