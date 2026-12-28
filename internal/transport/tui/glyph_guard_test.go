package tui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/core/runtime"
)

func TestGlyphWidthInvariants(t *testing.T) {
	// 1. Spinner must use the exact clockwise 8-dot Braille sequence (never 6-dot ⠋..⠏) and each must be 1 cell wide.
	wantSpinner := []string{"⣾", "⣷", "⣯", "⣟", "⡿", "⢿", "⣻", "⣽"}
	if !slices.Equal(spinnerFrames, wantSpinner) {
		t.Fatalf("spinnerFrames = %v, want exact clockwise 8-dot sequence %v", spinnerFrames, wantSpinner)
	}
	for _, f := range spinnerFrames {
		if ansi.StringWidth(f) != 1 {
			t.Fatalf("spinner frame %q width = %d, want 1", f, ansi.StringWidth(f))
		}
		for _, r := range f {
			if r >= '⠋' && r <= '⠏' {
				t.Fatalf("forbidden 6-dot Braille spinner glyph %q", f)
			}
		}
	}

	// 2. No production TUI source file may use forbidden EAW=A ambiguous-width leading/status icons.
	banned := []string{"◆", "◈", "★", "☆", "▶", "●", "○", "▣"}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			for _, bad := range banned {
				if strings.Contains(val, bad) {
					t.Errorf("%s: string literal %q contains forbidden EAW=A glyph %q", fset.Position(lit.Pos()), val, bad)
				}
			}
			return true
		})
	}

	// 3. Banner title must not use EAW=A ambiguous-width symbols.
	ws := t.TempDir()
	rt, err := runtime.New(t.Context(), runtime.Options{Workspace: ws, InMemoryStore: true, DisableMCP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	banner := strings.Join(buildBanner(rt, "s1", 80), "\n")
	for _, bad := range banned {
		if strings.Contains(banner, bad) {
			t.Fatalf("banner contains forbidden EAW=A glyph %q:\n%s", bad, banner)
		}
	}
}
