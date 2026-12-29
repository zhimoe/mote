package runtime

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
)

// ErrGoalRunning is returned when a second /goal run is started on a session
// that already has an active goal loop.
var ErrGoalRunning = errors.New("a goal is already running in this session")

// GoalStatus represents the lifecycle state of a GoalRunner execution.
type GoalStatus string

const (
	GoalRunning        GoalStatus = "running"
	GoalCompleted      GoalStatus = "completed"
	GoalBlocked        GoalStatus = "blocked"
	GoalCancelled      GoalStatus = "cancelled"
	GoalBudgetExceeded GoalStatus = "budget_exceeded"
	GoalMaxCycles      GoalStatus = "max_cycles"
	GoalInterrupted    GoalStatus = "interrupted"
)

// GoalSpec configures an outer multi-cycle autonomous goal run.
type GoalSpec struct {
	OnStarted        func(GoalState)
	SessionID        string
	Goal             string
	VerifyCommand    string
	MaxCycles        int
	MaxStepsPerTurn  int
	MaxCostUSD       float64
	NoProgressLimit  int
	VerifyTimeoutSec int
	TurnTimeoutSec   int
	ApprovalMode     string
	AllowedTools     []string
	NoBackground     bool
	ApprovalHook     protocol.ApprovalHook
	AskHook          protocol.AskHook
}

// GoalState is the immutable-copy snapshot of a session's active or most recent goal.
type GoalState struct {
	ID                 string         `json:"id"`
	SessionID          string         `json:"session_id"`
	Goal               string         `json:"goal"`
	VerifyCommand      string         `json:"verify_command,omitempty"`
	Status             GoalStatus     `json:"status"`
	Cycle              int            `json:"cycle"`
	MaxCycles          int            `json:"max_cycles"`
	MaxCostUSD         float64        `json:"max_cost_usd,omitzero"`
	TotalSteps         int            `json:"total_steps"`
	TotalToolCalls     int            `json:"total_tool_calls"`
	TotalCostUSD       float64        `json:"total_cost_usd"`
	Usage              protocol.Usage `json:"usage"`
	BaseCommit         string         `json:"base_commit,omitempty"`
	ChangedFiles       []string       `json:"changed_files,omitempty"`
	LastExternalAction string         `json:"last_external_action,omitempty"`
	Milestones         []string       `json:"milestones,omitempty"`
	DeadEnds           []string       `json:"dead_ends,omitempty"`
	LastVerifyOK       bool           `json:"last_verify_ok"`
	LastVerifySummary  string         `json:"last_verify_summary,omitempty"`
	LastError          string         `json:"last_error,omitempty"`
	StartedAt          time.Time      `json:"started_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	FinishedAt         time.Time      `json:"finished_at,omitempty"`
}

// GoalRecoveryReport compares a persisted GoalState checkpoint against the
// live workspace so users can verify site state before explicitly resuming.
type GoalRecoveryReport struct {
	Goal             GoalState `json:"goal"`
	CurrentHead      string    `json:"current_head,omitempty"`
	HeadChanged      bool      `json:"head_changed,omitzero"`
	DirtyFiles       []string  `json:"dirty_files,omitempty"`
	RemainingCostUSD float64   `json:"remaining_cost_usd,omitzero"`
	RemainingCycles  int       `json:"remaining_cycles,omitzero"`
	CanResume        bool      `json:"can_resume"`
	Warnings         []string  `json:"warnings,omitempty"`
}

type goalRun struct {
	state  GoalState
	cancel context.CancelFunc
}

func (g GoalState) clone() GoalState {
	g.Milestones = slices.Clone(g.Milestones)
	g.DeadEnds = slices.Clone(g.DeadEnds)
	g.ChangedFiles = slices.Clone(g.ChangedFiles)
	return g
}

// GoalStatus returns the active or most recent GoalState for sessionID.
func (r *Runtime) GoalStatus(sessionID string) (GoalState, bool) {
	sid := strings.TrimSpace(sessionID)
	r.goalMu.Lock()
	run, ok := r.goals[sid]
	if ok && run != nil {
		st := run.state.clone()
		r.goalMu.Unlock()
		return st, true
	}
	r.goalMu.Unlock()
	if r.Store != nil {
		ctx := r.baseCtx
		if ctx == nil {
			ctx = context.Background()
		}
		data, err := r.Store.ReadGoal(ctx, sid)
		if err == nil {
			var st GoalState
			if uErr := json.Unmarshal(data, &st); uErr == nil {
				if st.Status == GoalRunning {
					st.Status = GoalInterrupted
				}
				return st, true
			} else {
				slog.Warn("corrupt goal checkpoint", "session_id", sid, "error", uErr)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("read goal checkpoint failed", "session_id", sid, "error", err)
		}
	}
	return GoalState{}, false
}

// GoalRecovery inspects the workspace against the persisted goal checkpoint
// without mutating files or replaying any action.
func (r *Runtime) GoalRecovery(ctx context.Context, sessionID string) (GoalRecoveryReport, bool, error) {
	st, ok := r.GoalStatus(sessionID)
	if !ok {
		return GoalRecoveryReport{}, false, nil
	}
	rep := GoalRecoveryReport{
		Goal:            st,
		RemainingCycles: max(0, st.MaxCycles-st.Cycle),
		CanResume:       st.Status != GoalRunning && st.Status != GoalCompleted && !r.engine.Running(sessionID),
	}
	if st.MaxCostUSD > 0 {
		rep.RemainingCostUSD = max(0, st.MaxCostUSD-st.TotalCostUSD)
	}
	if head, err := gitOutput(ctx, r.Config.Workspace, "rev-parse", "HEAD"); err == nil && head != "" {
		rep.CurrentHead = head
		if st.BaseCommit != "" && st.BaseCommit != head {
			rep.HeadChanged = true
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("工作区 HEAD 已变化（检查点 %s → 当前 %s），请先核对差异再继续。", shortCommit(st.BaseCommit), shortCommit(head)))
		}
	}
	if rawStatus, err := gitOutput(ctx, r.Config.Workspace, "status", "--porcelain"); err == nil && rawStatus != "" {
		for line := range strings.SplitSeq(rawStatus, "\n") {
			if len(line) < 4 {
				continue
			}
			path := strings.TrimSpace(line[3:])
			if path != "" {
				rep.DirtyFiles = append(rep.DirtyFiles, path)
			}
			if len(rep.DirtyFiles) >= 32 {
				break
			}
		}
	}
	if st.Status == GoalInterrupted {
		rep.Warnings = append(rep.Warnings, "上次进程中断，目标未自动重放；请核对工作区改动后再手动继续或重建。")
	}
	if st.LastExternalAction != "" {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("中断前最后记录的外部/命令操作：%s。请先确认外部状态，避免重复副作用。", st.LastExternalAction))
	}
	if st.MaxCostUSD > 0 && rep.RemainingCostUSD <= 0 {
		rep.Warnings = append(rep.Warnings, "原目标预算已用尽；如需继续请显式提高费用上限或开启新目标。")
	}
	return rep, true, nil
}

func shortCommit(h string) string {
	h = strings.TrimSpace(h)
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// StopGoal cancels an active goal loop (and its active turn) for sessionID.
func (r *Runtime) StopGoal(sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	r.goalMu.Lock()
	run, ok := r.goals[sid]
	var cancel context.CancelFunc
	if ok && run != nil && run.state.Status == GoalRunning {
		cancel = run.cancel
	}
	r.goalMu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	r.engine.Cancel(sid)
	return true
}

// GoalLedgerSummary renders a compact, compaction-proof ledger block for the
// session's active goal. It is injected into compaction checkpoints and every
// cycle's dynamic system prompt so long-running goals never drift.
func (r *Runtime) GoalLedgerSummary(sessionID string) string {
	st, ok := r.GoalStatus(sessionID)
	if !ok || st.Status != GoalRunning {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Active Goal Ledger]\n")
	fmt.Fprintf(&b, "- Goal: %s\n", strings.TrimSpace(st.Goal))
	fmt.Fprintf(&b, "- Progress: cycle %d/%d, %d steps, $%.4f spent\n", st.Cycle, st.MaxCycles, st.TotalSteps, st.TotalCostUSD)
	if st.VerifyCommand != "" {
		verdict := "pending"
		if st.LastVerifySummary != "" {
			if st.LastVerifyOK {
				verdict = "passed"
			} else {
				verdict = "failed (" + st.LastVerifySummary + ")"
			}
		}
		fmt.Fprintf(&b, "- Verification gate: `%s` (%s)\n", st.VerifyCommand, verdict)
	}
	if len(st.Milestones) > 0 {
		b.WriteString("- Completed milestones: " + strings.Join(st.Milestones, "; ") + "\n")
	}
	if len(st.DeadEnds) > 0 {
		b.WriteString("- Avoid repeating failed attempts: " + strings.Join(st.DeadEnds, "; ") + "\n")
	}
	return strings.TrimSpace(b.String())
}

// RunGoal drives an outer multi-cycle autonomous loop around RunTurn until the
// goal passes its verification gate (or hits a safety/budget/progress limit).
func (r *Runtime) RunGoal(ctx context.Context, spec GoalSpec, emit func(protocol.Event)) (GoalState, error) {
	goalText := strings.TrimSpace(spec.Goal)
	if goalText == "" {
		return GoalState{}, errors.New("goal prompt must not be empty")
	}
	sid := strings.TrimSpace(spec.SessionID)
	if sid == "" {
		sid = uuid.New().String()
	}
	if sess, err := r.EnsureSession(ctx, sid, compactLine(goalText, 60), "", ""); err != nil {
		return GoalState{}, err
	} else if sess.AgentProfile != "" {
		return GoalState{}, errors.New("goals require a parent session")
	}
	maxCycles := cmp.Or(spec.MaxCycles, 8)
	if maxCycles < 1 {
		maxCycles = 1
	}
	if maxCycles > 30 {
		maxCycles = 30
	}
	maxSteps := spec.MaxStepsPerTurn
	if maxSteps <= 0 {
		// /goal runs long-horizon tasks; give each cycle enough step headroom
		// to finish without forcing premature cycle resets and re-orientation.
		// agent.max_turns=0 (unlimited) still keeps goal cycles finite so the
		// verification gate and outer recovery loop can run.
		maxSteps = 120
		if r.Config.Agent.MaxTurns > 0 {
			maxSteps = max(r.Config.Agent.MaxTurns, 120)
		}
	}
	noProgressLimit := cmp.Or(spec.NoProgressLimit, 2)
	verifyCmd := strings.TrimSpace(spec.VerifyCommand)
	if verifyCmd == "auto" {
		cmd, err := projectCheck(r.Config.Workspace, "test", "")
		if err != nil {
			return GoalState{}, err
		}
		verifyCmd = cmd
	}
	verifyTimeout := time.Duration(cmp.Or(spec.VerifyTimeoutSec, 180)) * time.Second

	// Pre-check verify command against security policy before starting work.
	if verifyCmd != "" && r.Policy != nil {
		effectiveMode := cmp.Or(strings.TrimSpace(spec.ApprovalMode), r.Policy.SessionMode(sid))
		if dec, reason := r.Policy.EvaluateMode(effectiveMode, sid, "run_command", protocol.RiskExec, map[string]any{"command": verifyCmd}, false); dec == security.DecisionDeny {
			return GoalState{}, fmt.Errorf("verify command blocked by policy: %s", reason)
		}
	}

	// Clear stale plan items from prior turns so unrelated unfinished plans do
	// not block the new goal from completing.
	if _, err := r.UpdateSessionSettings(ctx, sid, func(settings *protocol.SessionSettings) error {
		settings.PlanItems = nil
		return nil
	}); err != nil {
		slog.Warn("clear stale goal plan items", "session_id", sid, "error", err)
	}

	goalCtx, cancel := context.WithCancel(ctx)
	now := time.Now().UTC()
	baseCommit, _ := gitOutput(ctx, r.Config.Workspace, "rev-parse", "HEAD")
	run := &goalRun{
		state: GoalState{
			ID:            uuid.New().String(),
			SessionID:     sid,
			Goal:          goalText,
			VerifyCommand: verifyCmd,
			Status:        GoalRunning,
			MaxCycles:     maxCycles,
			MaxCostUSD:    spec.MaxCostUSD,
			BaseCommit:    baseCommit,
			StartedAt:     now,
			UpdatedAt:     now,
		},
		cancel: cancel,
	}

	r.goalMu.Lock()
	if r.goals == nil {
		r.goals = make(map[string]*goalRun)
	}
	if existing := r.goals[sid]; existing != nil && existing.state.Status == GoalRunning {
		r.goalMu.Unlock()
		cancel()
		return GoalState{}, ErrGoalRunning
	}
	r.goals[sid] = run
	initial := run.state.clone()
	r.goalMu.Unlock()
	if spec.OnStarted != nil {
		spec.OnStarted(initial)
	}

	defer cancel()

	emitNotice := func(msg string) {
		if emit == nil || strings.TrimSpace(msg) == "" {
			return
		}
		emit(protocol.Event{
			SessionID: sid,
			Timestamp: time.Now().UTC(),
			Type:      protocol.EventNotice,
			Payload:   map[string]any{"kind": "goal", "message": msg},
		})
	}

	updateState := func(fn func(*GoalState)) GoalState {
		r.goalMu.Lock()
		fn(&run.state)
		run.state.UpdatedAt = time.Now().UTC()
		st := run.state.clone()
		if r.Store != nil {
			if data, err := json.Marshal(st); err == nil {
				saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				if err = r.Store.SaveGoal(saveCtx, sid, data); err != nil {
					slog.Warn("goal checkpoint failed", "session_id", sid, "error", err)
				}
				stop()
			}
		}
		r.goalMu.Unlock()
		return st
	}

	finish := func(status GoalStatus, lastErr string) (GoalState, error) {
		st := updateState(func(s *GoalState) {
			s.Status = status
			s.LastError = lastErr
			s.FinishedAt = time.Now().UTC()
		})
		switch status {
		case GoalCompleted:
			emitNotice(fmt.Sprintf("Goal completed in %d cycle(s) (%d steps, $%.4f)", st.Cycle, st.TotalSteps, st.TotalCostUSD))
			return st, nil
		case GoalCancelled:
			emitNotice(fmt.Sprintf("Goal cancelled at cycle %d/%d", st.Cycle, st.MaxCycles))
			return st, context.Canceled
		default:
			msg := fmt.Sprintf("Goal stopped (%s) at cycle %d/%d", status, st.Cycle, st.MaxCycles)
			if lastErr != "" {
				msg += ": " + lastErr
			}
			emitNotice(msg)
			return st, nil
		}
	}

	noProgressCycles := 0
	prevCompletedSteps := r.completedPlanSteps(goalCtx, sid)
	var nextPrompt string

	for cycle := 1; cycle <= maxCycles; cycle++ {
		if goalCtx.Err() != nil {
			return finish(GoalCancelled, goalCtx.Err().Error())
		}
		updateState(func(s *GoalState) { s.Cycle = cycle })
		emitNotice(fmt.Sprintf("Goal cycle %d/%d starting", cycle, maxCycles))

		prompt := nextPrompt
		if cycle == 1 {
			prompt = buildInitialGoalPrompt(goalText, verifyCmd)
		}

		var remainingBudget float64
		if spec.MaxCostUSD > 0 {
			st, _ := r.GoalStatus(sid)
			remainingBudget = spec.MaxCostUSD - st.TotalCostUSD
			if remainingBudget <= 0 {
				return finish(GoalBudgetExceeded, fmt.Sprintf("reached goal budget $%.4f", spec.MaxCostUSD))
			}
		}

		ledgerExtra := r.GoalLedgerSummary(sid)
		if ledgerExtra != "" {
			ledgerExtra += "\nWork thoroughly and verify every change before finishing this cycle."
		}

		trace, err := r.RunTurn(goalCtx, engine.TurnInput{
			SessionID:      sid,
			Prompt:         prompt,
			ApprovalMode:   spec.ApprovalMode,
			AllowedTools:   spec.AllowedTools,
			NoBackground:   spec.NoBackground,
			ActivateTools:  []string{"update_plan", "spawn_agent", "codemode"},
			ApprovalHook:   spec.ApprovalHook,
			AskHook:        spec.AskHook,
			ExpandMentions: cycle == 1,
			MaxTurns:       maxSteps,
			TimeoutSec:     spec.TurnTimeoutSec,
			MaxCostUSD:     remainingBudget,
			SystemExtra:    ledgerExtra,
		}, emit)

		mutated := traceHadMutation(trace)
		changedPaths := traceChangedFiles(trace)
		lastExternal := traceLastExternalAction(trace)
		completedSteps := r.completedPlanSteps(goalCtx, sid)
		planAdvanced := completedSteps > prevCompletedSteps
		prevCompletedSteps = completedSteps
		if mutated || planAdvanced {
			noProgressCycles = 0
		} else {
			noProgressCycles++
		}

		st := updateState(func(s *GoalState) {
			s.TotalSteps += trace.Steps
			s.TotalToolCalls += trace.ToolCalls
			s.Usage.Add(trace.Usage)
			s.TotalCostUSD += trace.Usage.CostUSD
			for _, p := range changedPaths {
				if !slices.Contains(s.ChangedFiles, p) {
					s.ChangedFiles = appendBounded(s.ChangedFiles, p, 32)
				}
			}
			if lastExternal != "" {
				s.LastExternalAction = lastExternal
			}
			if mutated {
				s.Milestones = appendBounded(s.Milestones, fmt.Sprintf("cycle %d: edited workspace (%d tools)", cycle, trace.ToolCalls), 12)
			}
		})

		if goalCtx.Err() != nil || (trace.StopReason == "cancelled" && !errors.Is(err, context.DeadlineExceeded)) {
			return finish(GoalCancelled, cmp.Or(trace.Error, "cancelled"))
		}
		if trace.StopReason == "cost_limit" || (spec.MaxCostUSD > 0 && st.TotalCostUSD >= spec.MaxCostUSD) {
			return finish(GoalBudgetExceeded, fmt.Sprintf("spent $%.4f", st.TotalCostUSD))
		}
		if err != nil {
			updateState(func(s *GoalState) {
				s.DeadEnds = appendBounded(s.DeadEnds, fmt.Sprintf("cycle %d error: %s", cycle, compactLine(err.Error(), 120)), 6)
			})
			if noProgressCycles >= noProgressLimit {
				return finish(GoalBlocked, err.Error())
			}
			nextPrompt = fmt.Sprintf("Previous cycle encountered an error: %s\nRecover from the error and continue toward the goal: %s", compactLine(err.Error(), 400), goalText)
			continue
		}
		if trace.StopReason == "loop_detected" {
			updateState(func(s *GoalState) {
				s.DeadEnds = appendBounded(s.DeadEnds, fmt.Sprintf("cycle %d: stopped due to repeated loop without progress", cycle), 6)
			})
			if noProgressCycles >= noProgressLimit {
				return finish(GoalBlocked, "repeated tool loop without progress")
			}
			nextPrompt = fmt.Sprintf("The previous cycle stopped due to a repeated loop without progress. Take a step back, re-read the relevant files and errors from scratch, and pursue a different approach to complete the goal: %s", goalText)
			continue
		}

		pendingPlan := r.pendingPlanTitles(goalCtx, sid)

		// Verification Gate: run verify command if configured.
		if verifyCmd != "" {
			emitNotice(fmt.Sprintf("Goal cycle %d/%d verifying: %s", cycle, maxCycles, verifyCmd))
			vOK, vOut := r.verifyGoal(goalCtx, sid, verifyCmd, verifyTimeout, spec)
			if goalCtx.Err() != nil {
				return finish(GoalCancelled, "")
			}
			summaryLine := compactLine(vOut, 160)
			updateState(func(s *GoalState) {
				s.LastVerifyOK = vOK
				s.LastVerifySummary = summaryLine
				if vOK {
					s.Milestones = appendBounded(s.Milestones, fmt.Sprintf("cycle %d: verification passed", cycle), 12)
				} else {
					s.DeadEnds = appendBounded(s.DeadEnds, fmt.Sprintf("cycle %d verify failed: %s", cycle, compactLine(vOut, 120)), 6)
				}
			})
			if vOK && len(pendingPlan) == 0 {
				return finish(GoalCompleted, "")
			}
			if !vOK {
				if noProgressCycles >= noProgressLimit {
					return finish(GoalBlocked, "verification failed with no workspace progress: "+summaryLine)
				}
				nextPrompt = fmt.Sprintf(
					"Verification command `%s` FAILED after cycle %d.\nOutput:\n%s\n\nFix the failures and continue toward the goal: %s",
					verifyCmd, cycle, tailText(vOut, 3000), goalText,
				)
				continue
			}
			// Verification passed, but plan still has pending items.
			if noProgressCycles >= noProgressLimit {
				return finish(GoalBlocked, "verification passed but plan steps remained incomplete without progress")
			}
			nextPrompt = fmt.Sprintf(
				"Verification `%s` passed, but remaining plan steps are still incomplete: %s.\nFinish the remaining steps or update the plan if they are complete.",
				verifyCmd, strings.Join(pendingPlan, "; "),
			)
			continue
		}

		// No verify command: complete when the model naturally finishes with no pending plan steps.
		if isNaturalStopReason(trace.StopReason) && len(pendingPlan) == 0 {
			return finish(GoalCompleted, "")
		}
		if noProgressCycles >= noProgressLimit {
			return finish(GoalBlocked, "no workspace or plan progress across consecutive cycles")
		}
		if len(pendingPlan) > 0 {
			nextPrompt = fmt.Sprintf(
				"Continue working on the goal. Remaining incomplete plan steps: %s.\nUpdate plan step statuses as you finish them and verify your changes.",
				strings.Join(pendingPlan, "; "),
			)
		} else {
			nextPrompt = fmt.Sprintf(
				"The previous cycle ended with stop_reason=%s before completing the goal. Continue cleanly from where you left off: %s",
				trace.StopReason, goalText,
			)
		}
	}

	return finish(GoalMaxCycles, fmt.Sprintf("reached max cycles (%d)", maxCycles))
}

func isNaturalStopReason(r protocol.StopReason) bool {
	switch r {
	case "end_turn", "stop", "stop_sequence":
		return true
	default:
		return false
	}
}

func buildInitialGoalPrompt(goal, verifyCmd string) string {
	var b strings.Builder
	b.WriteString(goal)
	b.WriteString("\n\n[Goal Mode Instructions]\n")
	b.WriteString("- Use update_plan to track concrete milestones and keep statuses accurate as you progress.\n")
	b.WriteString("- Batch independent read_file/grep/glob calls in parallel (or use codemode to batch and filter read-only lookups in one step), chain related shell checks with && or ;, and split broad codebase surveys across parallel spawn_agent(profile=\"explore\") workers when available.\n")
	b.WriteString("- Make minimal, verified changes and do not stop until the full goal is achieved.\n")
	if verifyCmd != "" {
		fmt.Fprintf(&b, "- Completion requires passing the verification gate: `%s`.\n", verifyCmd)
	}
	return b.String()
}

func (r *Runtime) verifyGoal(ctx context.Context, sid, cmd string, timeout time.Duration, spec GoalSpec) (bool, string) {
	sess, err := r.Store.GetSession(ctx, sid)
	if err != nil {
		return false, err.Error()
	}
	if sess.AgentProfile != "" {
		return false, "verification requires a parent session"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctx = tools.WithScope(ctx, sid, r.allowedToolsForSession(sess.Settings, spec.AllowedTools))
	ctx = engine.WithApprovalMode(ctx, spec.ApprovalMode)
	out, _ := r.engine.ExecuteToolGate(ctx, sid, uuid.New().String(), protocol.ToolCall{ID: uuid.New().String(), Name: "run_command", Arguments: map[string]any{"command": cmd, "timeout_sec": int(timeout.Seconds())}}, spec.ApprovalMode == "plan", spec.ApprovalHook, nil)
	return !out.IsError, out.Content
}

func (r *Runtime) pendingPlanTitles(ctx context.Context, sessionID string) []string {
	sess, err := r.Store.GetSession(ctx, sessionID)
	if err != nil || len(sess.Settings.PlanItems) == 0 {
		return nil
	}
	var pending []string
	for _, item := range sess.Settings.PlanItems {
		switch strings.ToLower(strings.TrimSpace(item.Status)) {
		case "completed", "done", "skipped", "failed":
		default:
			if title := strings.TrimSpace(item.Title); title != "" {
				pending = append(pending, title)
			}
		}
	}
	return pending
}

func (r *Runtime) completedPlanSteps(ctx context.Context, sessionID string) int {
	sess, err := r.Store.GetSession(ctx, sessionID)
	if err != nil {
		return 0
	}
	n := 0
	for _, item := range sess.Settings.PlanItems {
		switch strings.ToLower(strings.TrimSpace(item.Status)) {
		case "completed", "done":
			n++
		}
	}
	return n
}

func traceHadMutation(trace protocol.TurnTrace) bool {
	for _, t := range trace.Tools {
		if t.Status != "ok" {
			continue
		}
		switch t.ToolName {
		case "write_file", "edit_file", "apply_patch", "delete_file", "move_file", "git_commit", "merge_agent":
			return true
		case "spawn_agent":
			prof, _ := t.Args["profile"].(string)
			prof = strings.ToLower(strings.TrimSpace(prof))
			iso, _ := t.Args["isolation"].(string)
			bg, _ := t.Args["background"].(bool)
			if bg || strings.EqualFold(strings.TrimSpace(iso), "worktree") || prof == "explore" || prof == "reviewer" {
				continue
			}
			return true
		case "project_check":
			if act, _ := t.Args["action"].(string); act == "format" {
				return true
			}
		}
	}
	return false
}

func traceChangedFiles(trace protocol.TurnTrace) []string {
	var out []string
	for _, t := range trace.Tools {
		if t.Status != "ok" {
			continue
		}
		for _, p := range protocol.ExtractToolPaths(t.ToolName, t.Args, true) {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

func traceLastExternalAction(trace protocol.TurnTrace) string {
	last := ""
	for _, t := range trace.Tools {
		switch t.ToolName {
		case "run_command":
			if cmd, _ := t.Args["command"].(string); strings.TrimSpace(cmd) != "" {
				lower := strings.ToLower(cmd)
				if strings.Contains(lower, "push") || strings.Contains(lower, "publish") || strings.Contains(lower, "deploy") || strings.Contains(lower, "curl ") || strings.Contains(lower, "gh pr") || strings.Contains(lower, "release") {
					last = "run_command: " + compactLine(cmd, 90)
				}
			}
		case "web_fetch":
			if u, _ := t.Args["url"].(string); strings.TrimSpace(u) != "" {
				last = "web_fetch: " + compactLine(u, 90)
			}
		case "browser":
			if act, _ := t.Args["action"].(string); act == "click" || act == "act" || act == "upload" || act == "eval" || act == "download" {
				last = "browser." + act
			}
		default:
			if strings.HasPrefix(t.ToolName, "mcp_") {
				last = t.ToolName
			}
		}
	}
	return last
}

func appendBounded(list []string, item string, maxLen int) []string {
	if strings.TrimSpace(item) == "" {
		return list
	}
	list = append(list, item)
	if len(list) > maxLen {
		list = list[len(list)-maxLen:]
	}
	return list
}

func compactLine(s string, maxChars int) string {
	flat := strings.Join(strings.Fields(s), " ")
	runes := []rune(flat)
	if len(runes) <= maxChars {
		return flat
	}
	if maxChars <= 1 {
		return "…"
	}
	return string(runes[:maxChars-1]) + "…"
}

func tailText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "…(truncated)\n" + s[start:]
}
