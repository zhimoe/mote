package tui

import (
	"context"
	"errors"
	"fmt"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestProgramStatusSequences(t *testing.T) {
	cases := []struct {
		status programStatus
		want   string
	}{
		{psIdle, "\x1b]7501;state=idle:app=mote\x1b\\"},
		{psWorking, "\x1b]7501;state=working:app=mote\x1b\\"},
		{psWaitPermission, "\x1b]7501;state=blocked:app=mote:kind=permission:msg=V2FpdGluZyBmb3IgdG9vbCBhcHByb3ZhbA==\x1b\\"},
		{psWaitQuestion, "\x1b]7501;state=blocked:app=mote:kind=question:msg=V2FpdGluZyBmb3IgYW4gYW5zd2Vy\x1b\\"},
		{psWaitAuth, "\x1b]7501;state=blocked:app=mote:kind=auth:msg=V2FpdGluZyBmb3IgYSBjcmVkZW50aWFs\x1b\\"},
		{psDone, "\x1b]7501;state=done:app=mote\x1b\\"},
		{psError, "\x1b]7501;state=error:app=mote:msg=V29yayBmYWlsZWQ=\x1b\\"},
	}
	for _, tc := range cases {
		if got := programStatusSequence(tc.status); got != tc.want {
			t.Fatalf("sequence(%v) = %q, want %q", tc.status, got, tc.want)
		}
	}
	if got := programStatusSequence(psUnreported); got != "" {
		t.Fatalf("unreported sequence = %q", got)
	}
}

func TestProgramStatusEnvEnabled(t *testing.T) {
	cases := []struct {
		setting, tmux, sty, block string
		want                      bool
	}{
		{"", "", "", "block:test", true},
		{"", "", "", "", false},
		{"", "", "", "other", false},
		{"", "1", "", "block:test", false},
		{"", "", "1", "block:test", false},
		{"1", "1", "1", "", true},
		{"0", "", "", "block:test", false},
		{"nope", "", "", "block:test", false},
	}
	for _, tc := range cases {
		if got := programStatusEnvEnabled(tc.setting, tc.tmux, tc.sty, tc.block); got != tc.want {
			t.Fatalf("enabled(%q,%q,%q,%q) = %v, want %v", tc.setting, tc.tmux, tc.sty, tc.block, got, tc.want)
		}
	}
}

func TestProgramStatusTurnMapping(t *testing.T) {
	if got := programStatusForTurn("end_turn", nil); got != psDone {
		t.Fatalf("end_turn = %v", got)
	}
	if got := programStatusForTurn("cancelled", context.Canceled); got != psIdle {
		t.Fatalf("cancelled = %v", got)
	}
	if got := programStatusForTurn("cancelled", context.DeadlineExceeded); got != psTimeout {
		t.Fatalf("deadline timeout = %v", got)
	}
	if got := programStatusForTurn("max_turns", nil); got != psTurnLimit {
		t.Fatalf("max_turns = %v", got)
	}
	if got := programStatusTable[psTurnLimit]; got.state != "idle" || got.message == "" {
		t.Fatalf("turn limit status = %+v, want non-error idle pause", got)
	}
	if got := programStatusForTurn("cost_limit", nil); got != psBudgetLimit {
		t.Fatalf("cost_limit = %v", got)
	}
	if got := programStatusForTurn("max_tokens", nil); got != psOutputLimit {
		t.Fatalf("max_tokens = %v", got)
	}
	if got := programStatusForTurn("error", errors.New("boom")); got != psError {
		t.Fatalf("error = %v", got)
	}
	if got := programStatusForShell(errors.New("exit 1")); got != psError {
		t.Fatalf("shell error = %v", got)
	}
	if got := programStatusForShell(context.Canceled); got != psIdle {
		t.Fatalf("shell cancel = %v", got)
	}
	if got := programStatusForShell(nil); got != psDone {
		t.Fatalf("shell ok = %v", got)
	}
}

func TestProgramStatusLifecycle(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.prog = programStatusReporter{enabled: true, last: psUnreported}
	m.progRest = psIdle

	cmd := m.syncProgramStatus()
	if cmd == nil {
		t.Fatal("expected idle report")
	}
	raw, ok := cmd().(tea.RawMsg)
	if !ok || fmt.Sprint(raw.Msg) != programStatusSequence(psIdle) {
		t.Fatalf("idle raw = %#v", cmd())
	}
	if m.syncProgramStatus() != nil {
		t.Fatal("duplicate idle was scheduled")
	}

	// Turn start -> working.
	m.busy = true
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if m.prog.last != psWorking {
		t.Fatalf("turn start status = %v, want working", m.prog.last)
	}

	replies := make(chan protocol.ApprovalDecision, 1)
	m.Update(approvalPromptMsg{req: protocol.ApprovalRequest{ToolName: "write_file"}, reply: replies})
	if m.prog.last != psWaitPermission {
		t.Fatalf("approval status = %v, want blocked permission", m.prog.last)
	}
	m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	if len(replies) != 1 || !(<-replies).Approved {
		t.Fatal("approval reply missing")
	}
	if m.prog.last != psWorking {
		t.Fatalf("after approval status = %v, want working", m.prog.last)
	}
	m.Update(turnDoneMsg{trace: protocol.TurnTrace{StopReason: "end_turn"}})
	if m.prog.last != psDone {
		t.Fatalf("turn done status = %v, want done", m.prog.last)
	}

	// Ask question -> blocked question -> working after answer.
	m.busy = true
	askReplies := make(chan protocol.AskResponse, 1)
	m.Update(askPromptMsg{req: protocol.AskRequest{Question: "Pick", Options: []string{"A"}}, reply: askReplies})
	if m.prog.last != psWaitQuestion {
		t.Fatalf("ask status = %v, want blocked question", m.prog.last)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(askReplies) != 1 {
		t.Fatal("ask reply missing")
	}
	if m.prog.last != psWorking {
		t.Fatalf("after ask status = %v, want working", m.prog.last)
	}

	// Cancel -> idle.
	m.Update(turnDoneMsg{trace: protocol.TurnTrace{StopReason: "cancelled"}, err: context.Canceled})
	if m.prog.last != psIdle {
		t.Fatalf("cancelled status = %v, want idle", m.prog.last)
	}

	// Shell failure -> error.
	m.Update(shellDone{output: "", err: errors.New("exit 1"), idx: -1})
	if m.prog.last != psError {
		t.Fatalf("shell error status = %v, want error", m.prog.last)
	}

	// Login wizard -> blocked auth -> idle on cancel.
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.login = newLoginWizard(m.contentWidth(), "deepseek")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if m.prog.last != psWaitAuth {
		t.Fatalf("login status = %v, want blocked auth", m.prog.last)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.login != nil || m.prog.last != psIdle {
		t.Fatalf("login cancel: login=%v status=%v", m.login != nil, m.prog.last)
	}
}
