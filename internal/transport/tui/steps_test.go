package tui

import (
	"strings"
	"testing"
	"time"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestStepChecklistWindowAndFocus(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.plan = &planState{entry: -1}
	items := make([]protocol.PlanItem, 12)
	for i := range items {
		status := "pending"
		if i < 5 {
			status = "completed"
		}
		items[i] = protocol.PlanItem{ID: string(rune('a' + i)), Title: "Step " + string(rune('A'+i)), Status: status}
	}
	items[5].Status = "in_progress"
	items[8].Status = "failed"
	m.plan.items = items
	m.busy = true
	m.phase = "Running tool"
	m.phaseDetail = "read_file"

	lines := xansi.Strip(strings.Join(m.stepChecklistLines(m.contentWidth()), "\n"))
	for _, want := range []string{"6/12 steps", "1 failed", "⋮ 2 earlier", "⋮ 3 more", "● Step F", "Reading file…"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("checklist missing %q:\n%s", want, lines)
		}
	}
	if got := m.stepChecklistHeight(); got != 10 { // header + earlier + 7 visible steps + more
		t.Fatalf("checklist height = %d, want 10", got)
	}
}

func TestThinkingActivitySummary(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width = 150
	m.thinkBuf.WriteString("inspecting auth refresh flow\nchecking token lifetime")
	m.thoughtStarted = time.Now().Add(-time.Second)
	m.flushThinking()
	for i := 0; i < 5; i++ {
		m.noteToolActivity("grep")
	}
	for i := 0; i < 6; i++ {
		m.noteToolActivity("read_file")
	}
	m.noteToolActivity("glob")
	for i := 0; i < 4; i++ {
		m.noteToolActivity("run_command")
	}
	m.noteToolFailure()
	raw := strings.Join(m.entries[0].render(m.contentWidth(), true), "\n")
	plain := xansi.Strip(raw)
	if !strings.Contains(plain, "✧ Thought for ") ||
		!strings.Contains(plain, "searched for 5 patterns, read 6 files, listed 1 directory, ran 4 shell commands · 1 failed") {
		t.Fatalf("thinking summary = %q", plain)
	}
	if !strings.Contains(plain, "Ctrl+O to expand") {
		t.Fatalf("missing expand hint: %q", plain)
	}
	m.entries[0].expanded = true
	m.entries[0].invalidate()
	expanded := xansi.Strip(strings.Join(m.entries[0].render(m.contentWidth(), true), "\n"))
	if !strings.Contains(expanded, "✦ Thought for ") || !strings.Contains(expanded, "inspecting auth refresh flow") || !strings.Contains(expanded, "Ctrl+O to collapse") {
		t.Fatalf("expanded thought = %q", expanded)
	}
}

func TestUpdatePlanToolHiddenFromTranscript(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	before := len(m.entries)
	m.handleEvent(protocol.Event{Type: protocol.EventToolCallStart, Payload: map[string]any{
		"tool_name": "update_plan", "call_id": "c1", "args": map[string]any{},
	}})
	if len(m.entries) != before {
		t.Fatalf("update_plan should not add a transcript row: %+v", m.entries[before:])
	}
	m.handleEvent(protocol.Event{Type: protocol.EventPlanUpdated, Payload: map[string]any{
		"items": []protocol.PlanItem{{ID: "1", Title: "Do it", Status: "in_progress"}},
	}})
	if !m.stepChecklistVisible() || len(m.stepChecklistLines(m.contentWidth())) == 0 {
		t.Fatal("checklist missing after plan update")
	}
	// Ensure update_plan start doesn't disturb thought activity accounting.
	m.handleEvent(protocol.Event{Type: protocol.EventToolCallStart, Payload: map[string]any{
		"tool_name": "update_plan", "call_id": "c2", "args": map[string]any{},
	}})
	if len(m.entries) != before {
		t.Fatalf("second update_plan added a row: %+v", m.entries[before:])
	}
}
