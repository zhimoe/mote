package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/zhimoe/mote/internal/core/runtime"
)

func TestAgentWaitWhileBusy(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	child, err := rt.EnsureSession(t.Context(), "child", "child", m.sessionID, "general")
	if err != nil {
		t.Fatal(err)
	}
	m.busy = true
	m.input.SetValue("/agents wait " + child.ID + " 0")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("agent command was steered into the parent")
	}
	msg, ok := cmd().(agentWaitMsg)
	if !ok || msg.err != nil || msg.result.ID != child.ID {
		t.Fatal(msg)
	}
	m.Update(msg)
	before := len(m.entries)
	if before == 0 || !strings.Contains(strings.Join(m.entries[before-1].lines, " "), "interrupted") {
		t.Fatal(m.entries)
	}
	msg.parent = "another"
	m.Update(msg)
	if len(m.entries) != before {
		t.Fatal("wait result leaked into another session")
	}
}

func TestPendingQuestionShowsAnswerCommand(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.showAgentResult(runtime.AgentSnapshot{ID: "agent", Status: "waiting", Question: "Which folder?", QuestionID: "q"}, nil)
	text := strings.Join(m.entries[len(m.entries)-1].lines, " ")
	if !strings.Contains(text, "Which folder?") || !strings.Contains(text, "/agents answer agent q") {
		t.Fatal(text)
	}
}
