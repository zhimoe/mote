package tui

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
)

type goalDoneMsg struct {
	state runtime.GoalState
	err   error
}

type parsedGoalCommand struct {
	action    string // "", "status", "stop", "run"
	goal      string
	verifyCmd string
	maxCycles int
	maxBudget float64
}

// splitShellWords splits a command argument string while preserving single- or
// double-quoted segments (for example `--verify "go test ./..."`).
func splitShellWords(raw string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inQuote := rune(0)
	escaped := false
	tokenStarted := false

	flush := func() {
		if tokenStarted {
			out = append(out, cur.String())
			cur.Reset()
			tokenStarted = false
		}
	}

	for _, r := range raw {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			tokenStarted = true
			continue
		}
		if r == '\\' && inQuote != '\'' {
			escaped = true
			tokenStarted = true
			continue
		}
		if inQuote != 0 {
			if r == inQuote {
				inQuote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		switch r {
		case '\'', '"':
			inQuote = r
			tokenStarted = true
		case ' ', '\t', '\n', '\r':
			flush()
		default:
			cur.WriteRune(r)
			tokenStarted = true
		}
	}
	if escaped {
		return nil, errors.New("dangling escape in /goal arguments")
	}
	if inQuote != 0 {
		return nil, errors.New("unclosed quote in /goal arguments")
	}
	flush()
	return out, nil
}

func parseGoalCommand(raw string) (parsedGoalCommand, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "status") {
		return parsedGoalCommand{action: "status"}, nil
	}
	if strings.EqualFold(trimmed, "stop") || strings.EqualFold(trimmed, "cancel") {
		return parsedGoalCommand{action: "stop"}, nil
	}
	tokens, err := splitShellWords(trimmed)
	if err != nil {
		return parsedGoalCommand{}, err
	}
	res := parsedGoalCommand{action: "run"}
	var goalParts []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "--verify" || tok == "-v":
			if i+1 >= len(tokens) {
				return parsedGoalCommand{}, errors.New("--verify requires a command argument")
			}
			i++
			res.verifyCmd = strings.TrimSpace(tokens[i])
		case strings.HasPrefix(tok, "--verify="):
			res.verifyCmd = strings.TrimSpace(strings.TrimPrefix(tok, "--verify="))
		case tok == "--cycles" || tok == "--max-cycles":
			if i+1 >= len(tokens) {
				return parsedGoalCommand{}, errors.New("--cycles requires an integer argument")
			}
			i++
			n, convErr := strconv.Atoi(tokens[i])
			if convErr != nil || n < 1 || n > 30 {
				return parsedGoalCommand{}, errors.New("--cycles must be an integer between 1 and 30")
			}
			res.maxCycles = n
		case strings.HasPrefix(tok, "--cycles="):
			n, convErr := strconv.Atoi(strings.TrimPrefix(tok, "--cycles="))
			if convErr != nil || n < 1 || n > 30 {
				return parsedGoalCommand{}, errors.New("--cycles must be an integer between 1 and 30")
			}
			res.maxCycles = n
		case tok == "--budget" || tok == "--max-cost":
			if i+1 >= len(tokens) {
				return parsedGoalCommand{}, errors.New("--budget requires a USD amount")
			}
			i++
			v, convErr := strconv.ParseFloat(strings.TrimPrefix(tokens[i], "$"), 64)
			if convErr != nil || v <= 0 {
				return parsedGoalCommand{}, errors.New("--budget must be a positive number")
			}
			res.maxBudget = v
		case strings.HasPrefix(tok, "--budget="):
			v, convErr := strconv.ParseFloat(strings.TrimPrefix(strings.TrimPrefix(tok, "--budget="), "$"), 64)
			if convErr != nil || v <= 0 {
				return parsedGoalCommand{}, errors.New("--budget must be a positive number")
			}
			res.maxBudget = v
		default:
			goalParts = append(goalParts, tok)
		}
	}
	res.goal = strings.TrimSpace(strings.Join(goalParts, " "))
	if res.goal == "" {
		return parsedGoalCommand{}, errors.New("Usage: /goal [--verify \"<cmd>\"] [--cycles N] [--budget USD] <goal>")
	}
	return res, nil
}

func (m *model) cmdGoal(arg string) {
	parsed, err := parseGoalCommand(arg)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	switch parsed.action {
	case "status":
		m.showGoalStatus()
	case "stop":
		if m.rt != nil && m.rt.StopGoal(m.sessionID) {
			m.nextCmd = m.showToast("Stopping active goal…", true)
		} else {
			m.appendNotice("No active goal in this session")
		}
	case "run":
		if m.busy {
			m.appendError("Wait for the current turn to finish (or press Esc) before starting /goal")
			return
		}
		m.nextCmd = m.startGoal(parsed)
	}
}

func (m *model) showGoalStatus() {
	if m.rt == nil {
		return
	}
	st, ok := m.rt.GoalStatus(m.sessionID)
	if !ok {
		m.appendNotice("No goal has been run in this session. Usage: /goal [--verify \"<cmd>\"] [--cycles N] [--budget USD] <goal>")
		return
	}
	lines := []string{
		brandStyle.Render(fmt.Sprintf("Goal · %s (%d/%d cycles)", st.Status, st.Cycle, st.MaxCycles)),
		"  goal      " + oneLine(st.Goal),
		fmt.Sprintf("  progress  %d steps · %d tools · $%.4f", st.TotalSteps, st.TotalToolCalls, st.TotalCostUSD),
	}
	if st.VerifyCommand != "" {
		verdict := "pending"
		if st.LastVerifySummary != "" {
			if st.LastVerifyOK {
				verdict = "passed"
			} else {
				verdict = "failed · " + st.LastVerifySummary
			}
		}
		lines = append(lines, fmt.Sprintf("  verify    %s (%s)", st.VerifyCommand, verdict))
	}
	if len(st.Milestones) > 0 {
		lines = append(lines, "  milestones")
		for _, ms := range st.Milestones {
			lines = append(lines, "    - "+ms)
		}
	}
	if len(st.DeadEnds) > 0 {
		lines = append(lines, "  failed attempts")
		for _, de := range st.DeadEnds {
			lines = append(lines, "    - "+de)
		}
	}
	if st.LastError != "" {
		lines = append(lines, "  last err  "+oneLine(st.LastError))
	}
	m.appendEntry(entry{kind: entryRaw, lines: lines})
}

func (m *model) startGoal(parsed parsedGoalCommand) tea.Cmd {
	if m.rt == nil {
		return nil
	}
	m.addUserMessage("/goal " + parsed.goal)
	m.busy = true
	m.phase = "Goal"
	m.phaseDetail = truncateCells(oneLine(parsed.goal), 56)
	m.turnStarted = time.Now()
	m.thoughtStarted = time.Time{}
	m.thoughtEntry = -1
	m.toolEntries = map[string]int{}
	if m.plan != nil && len(m.plan.items) > 0 {
		m.plan.items = nil
		m.layout()
	}

	post := func(msg tea.Msg) {
		select {
		case m.evCh <- msg:
		case <-m.ctx.Done():
		}
	}
	sessionID := m.sessionID
	allowedTools := m.allowedTools()
	spec := runtime.GoalSpec{
		SessionID:     sessionID,
		Goal:          parsed.goal,
		VerifyCommand: parsed.verifyCmd,
		MaxCycles:     parsed.maxCycles,
		MaxCostUSD:    parsed.maxBudget,
		AllowedTools:  allowedTools,
	}
	go func() {
		spec.ApprovalHook = protocol.ApprovalHookFunc(func(ctx context.Context, req protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
			ch := make(chan protocol.ApprovalDecision, 1)
			post(approvalPromptMsg{req: req, reply: ch})
			select {
			case <-ctx.Done():
				return protocol.ApprovalDecision{Approved: false}, ctx.Err()
			case dec := <-ch:
				return dec, nil
			}
		})
		spec.AskHook = protocol.AskHookFunc(func(ctx context.Context, req protocol.AskRequest) (protocol.AskResponse, error) {
			ch := make(chan protocol.AskResponse, 1)
			post(askPromptMsg{req: req, reply: ch})
			select {
			case <-ctx.Done():
				return protocol.AskResponse{}, ctx.Err()
			case ans := <-ch:
				return ans, nil
			}
		})
		st, err := m.rt.RunGoal(m.ctx, spec, func(ev protocol.Event) {
			post(eventMsg(ev))
		})
		post(goalDoneMsg{state: st, err: err})
	}()
	return m.tick()
}
