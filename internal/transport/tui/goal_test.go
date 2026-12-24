package tui

import (
	"strings"
	"testing"
)

func TestParseGoalCommand(t *testing.T) {
	got, err := parseGoalCommand(`--verify "go test ./..." --cycles 6 --budget $1.5 Refactor auth module`)
	if err != nil {
		t.Fatalf("parseGoalCommand: %v", err)
	}
	if got.action != "run" || got.verifyCmd != "go test ./..." || got.maxCycles != 6 || got.maxBudget != 1.5 || got.goal != "Refactor auth module" {
		t.Fatalf("unexpected parsed goal: %+v", got)
	}

	st, err := parseGoalCommand("status")
	if err != nil || st.action != "status" {
		t.Fatalf("status parse = %+v err=%v", st, err)
	}
	stop, err := parseGoalCommand("stop")
	if err != nil || stop.action != "stop" {
		t.Fatalf("stop parse = %+v err=%v", stop, err)
	}
	if _, err := parseGoalCommand(`--verify "unclosed`); err == nil {
		t.Fatal("expected unclosed quote error")
	}
	if _, err := parseGoalCommand(`--cycles 99 fix it`); err == nil {
		t.Fatal("expected cycles range error")
	}
}

func TestGoalStatusSlashNotice(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.handleSlash("/goal status")
	if len(m.entries) == 0 {
		t.Fatal("expected status notice entry")
	}
	last := m.entries[len(m.entries)-1]
	if last.kind != entryNotice || !strings.Contains(last.text, "No goal has been run") {
		t.Fatalf("unexpected entry: %+v", last)
	}
}
