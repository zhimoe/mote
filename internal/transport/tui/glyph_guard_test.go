package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/core/runtime"
)

func TestGlyphWidthInvariants(t *testing.T) {
	// 1. Spinner must use 8-dot Braille frames (never 6-dot ⠋..⠏) and each must be 1 cell wide.
	if len(spinnerFrames) != 8 {
		t.Fatalf("expected 8 Braille spinner frames, got %d", len(spinnerFrames))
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

	// 2. Banner title must not use EAW=A ambiguous-width symbols such as ◆/◈/★/☆/▶.
	ws := t.TempDir()
	rt, err := runtime.New(t.Context(), runtime.Options{Workspace: ws, InMemoryStore: true, DisableMCP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	banner := strings.Join(buildBanner(rt, "s1", 80), "\n")
	for _, banned := range []string{"◆", "◈", "★", "☆", "▶"} {
		if strings.Contains(banner, banned) {
			t.Fatalf("banner contains forbidden EAW=A glyph %q:\n%s", banned, banner)
		}
	}
}
