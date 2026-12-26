package web

import (
	"strings"
	"testing"
	"time"
)

func TestFormatFetchPageFindUnicodeCaseFoldExpansion(t *testing.T) {
	// Turkish dotted capital 'İ' (U+0130) expands from 1 rune to 2 runes under strings.ToLower.
	res := fetchedResource{
		URL:         "https://example.com/unicode",
		Status:      200,
		ContentType: "text/plain",
		FetchedAt:   time.Now().UTC(),
		Body:        []byte("İİİtarget-end"),
	}
	got, err := formatFetchPage(res, "text", "", 100, 0, "target")
	if err != nil {
		t.Fatalf("formatFetchPage returned error: %v", err)
	}
	if !strings.Contains(got, "target-end") {
		t.Fatalf("expected match starting at target-end, got %q", got)
	}
}
