package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
)

func TestRenderStatusLineFullLayout(t *testing.T) {
	info := statusInfo{
		mode:          "auto",
		model:         "deepseek-flash:high",
		cwd:           "/workspace/mote",
		branch:        "main",
		contextTokens: 24_000,
		contextWindow: 200_000,
		inputTokens:   12_000,
		outputTokens:  3_400,
		badges:        []statusBadge{{text: "2 bg"}},
		hintFull:      "Ctrl+O expand · Shift+Tab mode",
		hintShort:     "Ctrl+O expand",
	}
	plain := xansi.Strip(renderStatusLine(info, 160))
	for _, want := range []string{
		"▪ auto",
		"deepseek-flash:high",
		"/workspace/mote (main)",
		"2 bg",
		"ctx 12%",
		"↑12k ↓3.4k tok",
		"Ctrl+O expand · Shift+Tab mode",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("status line missing %q: %q", want, plain)
		}
	}
	if got := lipgloss.Width(renderStatusLine(info, 160)); got != 160 {
		t.Fatalf("full status line width = %d, want 160", got)
	}
}

func TestRenderStatusLineDegradesByWidth(t *testing.T) {
	info := statusInfo{
		mode:          "auto",
		model:         "deepseek-flash:high",
		cwd:           "/workspace/mote",
		branch:        "main",
		contextTokens: 24_000,
		contextWindow: 200_000,
		inputTokens:   12_000,
		outputTokens:  3_400,
		hintFull:      "Ctrl+O expand · Shift+Tab mode",
		hintShort:     "Ctrl+O expand",
	}
	for _, width := range []int{160, 110, 80, 70, 55, 40, 30, 16} {
		line := renderStatusLine(info, width)
		if w := lipgloss.Width(line); w > width {
			t.Fatalf("width %d: rendered %d cells: %q", width, w, xansi.Strip(line))
		}
	}

	if plain := xansi.Strip(renderStatusLine(info, 60)); !strings.Contains(plain, "ctx 12%") || !strings.Contains(plain, "↑12k ↓3.4k tok") || strings.Contains(plain, "Ctrl+O") {
		t.Fatalf("width 60 should keep telemetry and drop hint: %q", plain)
	}
	if plain := xansi.Strip(renderStatusLine(info, 70)); !strings.Contains(plain, "ctx 12%") || strings.Contains(plain, "$") {
		t.Fatalf("width 70 should keep compact telemetry without cost: %q", plain)
	}
	if plain := xansi.Strip(renderStatusLine(info, 50)); !strings.Contains(plain, "▪ auto") || !strings.Contains(plain, "ctx 12%") || strings.Contains(plain, "↑") {
		t.Fatalf("width 50 should fall back to compact telemetry: %q", plain)
	}
	if plain := xansi.Strip(renderStatusLine(info, 30)); !strings.Contains(plain, "▪ auto") || !strings.Contains(plain, "deepseek-flash") {
		t.Fatalf("narrow width should keep mode and model: %q", plain)
	}
}

func TestFooterLineUsesUnifiedStatusLine(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.usage.InputTokens = 1500
	m.usage.OutputTokens = 340
	m.contextTokens = 1000
	plain := xansi.Strip(m.footerLine(140))
	for _, want := range []string{"▪ auto", "deepseek-flash", "ctx ", "↑1.5k ↓340 tok"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("footer missing %q: %q", want, plain)
		}
	}
	if strings.Contains(plain, "◆ mote") {
		t.Fatalf("footer should not repeat the brand: %q", plain)
	}
	if strings.Contains(plain, "$") {
		t.Fatalf("footer should not show cost: %q", plain)
	}
	m.inputLines(100)
	if m.input.Placeholder != defaultInputPlaceholder {
		t.Fatalf("idle placeholder = %q, want %q", m.input.Placeholder, defaultInputPlaceholder)
	}
	m.busy = true
	m.inputLines(100)
	if m.input.Placeholder != busyInputPlaceholder {
		t.Fatalf("busy placeholder = %q, want %q", m.input.Placeholder, busyInputPlaceholder)
	}
}
