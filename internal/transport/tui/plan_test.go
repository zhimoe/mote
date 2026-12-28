package tui

import (
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestPlanModeGuards(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	m.cmdPlan("")
	if !m.inPlanMode() {
		t.Fatal("plan mode not active")
	}
	if got := rt.Policy.SessionMode(m.sessionID); got != "plan" {
		t.Fatalf("session mode = %q, want plan", got)
	}
	m.cmdRewind("")
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "read-only") {
		t.Fatalf("rewind guard missing: %+v", m.entries)
	}
	m.handleSlash("/mode yolo")
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "read-only") {
		t.Fatalf("mode guard missing: %+v", m.entries)
	}
	m.cmdPlan("off")
	if m.inPlanMode() {
		t.Fatal("plan mode still active")
	}
	if got := rt.Policy.SessionMode(m.sessionID); got != "auto" {
		t.Fatalf("restored mode = %q, want auto", got)
	}
}

func TestPlanUpdateFeedsPinnedChecklist(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.enterPlanMode()
	before := len(m.entries)
	m.handlePlanUpdate([]protocol.PlanItem{
		{ID: "1", Title: "inspect", Status: "in_progress"},
		{ID: "2", Title: "edit", Status: "pending"},
	})
	if len(m.entries) != before {
		t.Fatalf("plan update should not append a transcript entry: %+v", m.entries[before:])
	}
	if !m.stepChecklistVisible() {
		t.Fatal("pinned checklist should be visible while steps are open")
	}
	lines := xansi.Strip(strings.Join(m.stepChecklistLines(m.contentWidth()), "\n"))
	if !strings.Contains(lines, "2 steps") || !strings.Contains(lines, "▸ inspect") || !strings.Contains(lines, "- edit") {
		t.Fatalf("checklist lines = %q", lines)
	}
	m.handlePlanUpdate([]protocol.PlanItem{
		{ID: "1", Title: "inspect", Status: "completed"},
		{ID: "2", Title: "edit", Status: "completed"},
	})
	if m.stepChecklistVisible() || len(m.stepChecklistLines(m.contentWidth())) != 0 {
		t.Fatalf("completed checklist should hide: %v", m.stepChecklistLines(m.contentWidth()))
	}
}

func TestResumePlanGuardsAndToolSelection(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	s, err := rt.NewSession(t.Context(), "plan")
	if err != nil {
		t.Fatal(err)
	}
	m.applySession(s, nil)
	m.cmdTools("-grep")
	m.enterPlanMode()
	m.cmdNew()
	if m.disabledTools["grep"] || m.inPlanMode() {
		t.Fatal("new session inherited prior settings")
	}
	m.cmdResume(s.ID)
	if !m.inPlanMode() || !m.disabledTools["grep"] {
		t.Fatalf("lost plan or tools on resume: %v %v", m.plan, m.disabledTools)
	}
	m.handleSlash("/mode yolo")
	if rt.Policy.SessionMode(s.ID) != "plan" {
		t.Fatal("resumed plan was writable")
	}
	m.cmdPlan("off")
	if rt.Policy.SessionMode(s.ID) != "auto" {
		t.Fatal("expected safe fallback")
	}
}

func TestForkPlanAndTools(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	m.cmdNew()
	parent := m.sessionID
	m.cmdTools("-grep")
	m.handleSlash("/mode plan")
	m.handleSlash("/fork branch")
	if parent == m.sessionID || !m.inPlanMode() || rt.Policy.SessionMode(m.sessionID) != "plan" || !m.disabledTools["grep"] {
		t.Fatal("fork lost plan or tool restrictions")
	}
	m.cmdTools("+grep")
	m.cmdResume(parent)
	if !m.disabledTools["grep"] {
		t.Fatal("fork changed parent tools")
	}
}
