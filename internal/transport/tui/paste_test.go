package tui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/llm"
)

func TestClipboardBoundaries(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"first\r\nsecond\r\nthird", []string{"first", "first\nsecond"}},
		{"a\rb\nc", []string{"a", "a\nb"}},
		{"a\n", []string{"a"}},
		{"plain", nil},
	}
	for _, tc := range cases {
		if got := clipboardBoundaries(tc.raw); !slices.Equal(got, tc.want) {
			t.Fatalf("clipboardBoundaries(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestNativeConsoleMultilinePasteDoesNotSubmit(t *testing.T) {
	provider := &promptRecorder{}
	m, _, _ := newPromptTestModel(t, provider)
	m.nativePasteOn = true
	clock := time.Unix(1000, 0)
	m.now = func() time.Time { return clock }
	m.clipboardText = func() (string, error) { return "first line\r\nsecond line\r\nthird line", nil }
	typeText := func(s string) {
		for _, r := range s {
			m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			clock = clock.Add(10 * time.Millisecond)
		}
	}
	pressEnter := func() tea.Cmd {
		clock = clock.Add(time.Millisecond)
		_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		return cmd
	}

	typeText("first line")
	pressEnter()
	if got := m.input.Value(); got != "first line\n" {
		t.Fatalf("first pasted newline = %q", got)
	}
	if m.busy {
		t.Fatal("first pasted line submitted a turn")
	}
	// A CRLF paste may deliver a separate LF key after the CR Enter.
	m.Update(tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl})
	if got := m.input.Value(); got != "first line\n" {
		t.Fatalf("LF after pasted CRLF changed input: %q", got)
	}
	typeText("second line")
	pressEnter()
	if got := m.input.Value(); got != "first line\nsecond line\n" {
		t.Fatalf("second pasted newline = %q", got)
	}
	typeText("third line")
	if calls, _ := provider.snapshot(); m.busy || calls != 0 {
		t.Fatalf("paste submitted early: busy=%v calls=%d", m.busy, calls)
	}
	clock = clock.Add(200 * time.Millisecond)
	pressEnter()
	if !m.busy {
		t.Fatal("delayed Enter after paste did not submit")
	}
	done := waitForTurnDone(t, m)
	if done.err != nil {
		t.Fatalf("pasted prompt turn failed: %v", done.err)
	}
	calls, prompt := provider.snapshot()
	if calls != 1 || !strings.Contains(prompt, "first line\nsecond line\nthird line") {
		t.Fatalf("provider calls=%d prompt=%q", calls, prompt)
	}
}

func TestNativeConsolePasteRequiresClipboardMatch(t *testing.T) {
	provider := &promptRecorder{}
	m, _, _ := newPromptTestModel(t, provider)
	m.nativePasteOn = true
	clock := time.Unix(1000, 0)
	m.now = func() time.Time { return clock }
	m.clipboardText = func() (string, error) { return "other\r\nline", nil }
	for _, r := range "hello" {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		clock = clock.Add(10 * time.Millisecond)
	}
	clock = clock.Add(time.Millisecond)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.busy || m.input.Value() != "" {
		t.Fatalf("unmatched clipboard Enter did not submit: busy=%v input=%q", m.busy, m.input.Value())
	}
	waitForTurnDone(t, m)
}

func TestNativeConsolePasteDisabledOffWindows(t *testing.T) {
	provider := &promptRecorder{}
	m, _, _ := newPromptTestModel(t, provider)
	m.nativePasteOn = false
	clock := time.Unix(1000, 0)
	m.now = func() time.Time { return clock }
	m.clipboardText = func() (string, error) { return "hello\r\nworld", nil }
	for _, r := range "hello" {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		clock = clock.Add(10 * time.Millisecond)
	}
	clock = clock.Add(time.Millisecond)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.busy {
		t.Fatal("Enter submitted as plain key when native paste detection is disabled")
	}
	waitForTurnDone(t, m)
}

type blockingProvider struct {
	started chan struct{}
}

func (p *blockingProvider) Name() string { return "blocking" }

func (p *blockingProvider) Stream(ctx context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	select {
	case p.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func TestBracketedPasteNormalizesCRLFAndExpandsInHistory(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.Update(tea.PasteMsg{Content: "first pasted line\r\nsecond pasted line\rthird pasted line"})
	want := "first pasted line\nsecond pasted line\nthird pasted line"
	if got := m.input.Value(); got != want {
		t.Fatalf("pasted input = %q, want %q", got, want)
	}

	m.addUserMessage(m.input.Value())
	transcript := xansi.Strip(m.vp.GetContent())
	for _, line := range []string{"❯ first pasted line", "  second pasted line", "  third pasted line"} {
		if !strings.Contains(transcript, line) {
			t.Fatalf("expanded pasted line %q missing from transcript:\n%s", line, transcript)
		}
	}
	if strings.Contains(transcript, "first pasted line\n\nsecond pasted line") {
		t.Fatalf("CRLF paste produced double newlines:\n%s", transcript)
	}
}

func TestCtrlCCancelsActiveTurn(t *testing.T) {
	provider := &blockingProvider{started: make(chan struct{}, 1)}
	m, _, _ := newPromptTestModel(t, provider)
	m.input.SetValue("run")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not start")
	}
	m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if !strings.Contains(m.toast, "Cancelled active turn") {
		t.Fatalf("cancel toast = %q", m.toast)
	}
	done := waitForTurnDone(t, m)
	if done.err == nil && done.trace.StopReason != "cancelled" {
		t.Fatalf("cancelled turn result = stop=%q err=%v", done.trace.StopReason, done.err)
	}
}
