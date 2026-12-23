package diff

import (
	"strings"
	"testing"
)

func TestUnified(t *testing.T) {
	if got := Unified("a.txt", "same\n", "same\n"); got != "" {
		t.Fatalf("identical content produced diff: %q", got)
	}
	got := Unified("a.txt", "line1\nline2\n", "line1\nline2-edited\n")
	if !strings.Contains(got, "--- a/a.txt") || !strings.Contains(got, "+++ b/a.txt") ||
		!strings.Contains(got, "-line2") || !strings.Contains(got, "+line2-edited") {
		t.Fatalf("unexpected diff:\n%s", got)
	}
}
