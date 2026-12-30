package tui

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"charm.land/bubbletea/v2"
	"golang.org/x/term"

	"github.com/zhimoe/mote/internal/protocol"
)

// OSC 7501 Program Status Protocol (Rex) reports for the interactive TUI.
// Messages stay local to Mote; the terminal decides how to surface them.
const programStatusApp = "Mote"

type programStatus int

const (
	psUnreported programStatus = iota
	psIdle
	psWorking
	psWaitPermission
	psWaitQuestion
	psWaitAuth
	psDone
	psError
	psTimeout
	psBudgetLimit
	psTurnLimit
	psOutputLimit
)

type programStatusFields struct {
	state   string
	kind    string
	message string
}

var programStatusTable = map[programStatus]programStatusFields{
	psIdle:           {state: "idle"},
	psWorking:        {state: "working"},
	psWaitPermission: {state: "blocked", kind: "permission", message: "Waiting for tool approval"},
	psWaitQuestion:   {state: "blocked", kind: "question", message: "Waiting for an answer"},
	psWaitAuth:       {state: "blocked", kind: "auth", message: "Waiting for a credential"},
	psDone:           {state: "done"},
	psError:          {state: "error", message: "Work failed"},
	psTimeout:        {state: "error", message: "Run timed out"},
	psBudgetLimit:    {state: "error", message: "Run reached its cost budget"},
	psTurnLimit:      {state: "idle", message: "Paused at the configured turn limit"},
	psOutputLimit:    {state: "error", message: "Model reached its output limit"},
}

func programStatusSequence(status programStatus) string {
	f, ok := programStatusTable[status]
	if !ok || f.state == "" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\x1b]7501;state=%s:app=%s", f.state, programStatusApp)
	if f.kind != "" {
		b.WriteString(":kind=")
		b.WriteString(f.kind)
	}
	if f.message != "" {
		b.WriteString(":msg=")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(f.message)))
	}
	b.WriteString("\x1b\\")
	return b.String()
}

func programStatusEnvEnabled(setting, tmux, sty, rexBlock string) bool {
	setting = strings.TrimSpace(setting)
	if setting == "0" {
		return false
	}
	if setting == "1" {
		return true
	}
	if setting != "" {
		return false
	}
	if tmux != "" || sty != "" {
		return false
	}
	return strings.HasPrefix(rexBlock, "block:")
}

func programStatusEnabled() bool {
	if !programStatusInteractiveTerminal() {
		return false
	}
	return programStatusEnvEnabled(os.Getenv("MOTE_PROGRAM_STATUS"), os.Getenv("TMUX"), os.Getenv("STY"), os.Getenv("REX_BLOCK"))
}

func programStatusInteractiveTerminal() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

type programStatusReporter struct {
	enabled bool
	last    programStatus
}

func newProgramStatusReporter() programStatusReporter {
	return programStatusReporter{enabled: programStatusEnabled(), last: psUnreported}
}

func (m *model) desiredProgramStatus() programStatus {
	if m.login != nil {
		return psWaitAuth
	}
	if m.pendingApproval != nil {
		return psWaitPermission
	}
	if m.pendingAsk != nil {
		return psWaitQuestion
	}
	if m.busy || m.shellCancel != nil || m.asyncOp != "" {
		return psWorking
	}
	if m.progRest == psUnreported {
		return psIdle
	}
	return m.progRest
}

func (m *model) syncProgramStatus() tea.Cmd {
	if !m.prog.enabled {
		return nil
	}
	status := m.desiredProgramStatus()
	if status == psUnreported || status == m.prog.last {
		return nil
	}
	seq := programStatusSequence(status)
	if seq == "" {
		return nil
	}
	m.prog.last = status
	return tea.Raw(seq)
}

func programStatusForTurn(stop protocol.StopReason, err error) programStatus {
	reason := string(stop)
	if errors.Is(err, context.DeadlineExceeded) {
		return psTimeout
	}
	if reason == "cancelled" || errors.Is(err, context.Canceled) {
		return psIdle
	}
	switch reason {
	case "timeout", "model_context_window_exceeded":
		return psTimeout
	case "cost_limit":
		return psBudgetLimit
	case "max_turns":
		return psTurnLimit
	case "length", "max_tokens":
		return psOutputLimit
	case "error", "loop_detected", "lease_expired":
		return psError
	}
	if err != nil {
		return psError
	}
	switch reason {
	case "end_turn", "stop", "stop_sequence", "":
		return psDone
	default:
		return psError
	}
}

func programStatusForShell(err error) programStatus {
	if err == nil {
		return psDone
	}
	if errors.Is(err, context.Canceled) {
		return psIdle
	}
	return psError
}

func programStatusForAsync(err error, cancelled bool) programStatus {
	if cancelled || errors.Is(err, context.Canceled) {
		return psIdle
	}
	if err != nil {
		return psError
	}
	return psDone
}

// finishProgramStatus reports idle when Mote exits mid-work; done/error records
// are left untouched so they survive process exit.
func (m *model) finishProgramStatus() {
	if !m.prog.enabled {
		return
	}
	switch m.prog.last {
	case psWorking, psWaitPermission, psWaitQuestion, psWaitAuth:
		if seq := programStatusSequence(psIdle); seq != "" {
			m.prog.last = psIdle
			_, _ = os.Stdout.WriteString(seq)
		}
	}
}
