package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

type planState struct {
	active   bool
	prevMode string
	items    []protocol.PlanItem
	draft    string
	turn     bool
	entry    int
}

// approvalFallback clamps a stored mode to a writable approval mode,
// defaulting to auto.
func approvalFallback(mode string) string {
	normalized, err := config.ParsePermissionMode(strings.TrimSpace(mode))
	if err != nil || config.IsReadOnlyMode(normalized) {
		return "auto"
	}
	return normalized
}

func (m *model) restorePlanMode(sess protocol.Session) {
	m.plan = nil
	mode := m.rt.Policy.SessionMode(m.sessionID)
	settings := sess.Settings
	if mode != "plan" && !settings.PlanActive && settings.PlanPrevMode == "" &&
		strings.TrimSpace(settings.PlanDraft) == "" && len(settings.PlanItems) == 0 {
		return
	}
	prev := approvalFallback(settings.PlanPrevMode)
	m.plan = &planState{
		active:   mode == "plan",
		prevMode: prev,
		items:    slices.Clone(settings.PlanItems),
		draft:    settings.PlanDraft,
		entry:    -1,
	}
}

func (m *model) persistPlanState() error {
	active := false
	prev := ""
	draft := ""
	var items []protocol.PlanItem
	if m.plan != nil {
		active, prev, draft, items = m.plan.active, m.plan.prevMode, m.plan.draft, m.plan.items
	}
	_, err := m.rt.UpdateSessionSettings(m.ctx, m.sessionID, func(settings *protocol.SessionSettings) error {
		settings.PlanActive = active
		settings.PlanPrevMode = prev
		settings.PlanDraft = draft
		settings.PlanItems = slices.Clone(items)
		return nil
	})
	return err
}

func (m *model) savePlanState() {
	if err := m.persistPlanState(); err != nil {
		m.appendError(err.Error())
	}
}

func (m *model) inPlanMode() bool {
	return m.plan != nil && m.plan.active
}

func (m *model) trackPlanMode(prev string) {
	m.plan = &planState{active: true, prevMode: approvalFallback(prev), entry: -1}
	m.savePlanState()
}

func (m *model) enterPlanMode() {
	if m.inPlanMode() {
		return
	}
	prev := approvalFallback(m.rt.Policy.SessionMode(m.sessionID))
	if _, err := m.rt.SetSessionMode(m.ctx, m.sessionID, "plan"); err != nil {
		m.appendError(err.Error())
		return
	}
	m.plan = &planState{active: true, prevMode: prev, entry: -1}
	m.savePlanState()
	m.appendNotice("Plan mode: read-only. Use /plan edit to modify in $EDITOR, /plan approve to execute, /plan off to exit.")
}

func (m *model) exitPlanMode() {
	if m.plan == nil || !m.plan.active {
		return
	}
	prev := approvalFallback(m.plan.prevMode)
	if _, err := m.rt.SetSessionMode(m.ctx, m.sessionID, prev); err != nil {
		m.appendError(err.Error())
		return
	}
	m.plan.active = false
	m.plan.prevMode = ""
	m.savePlanState()
	m.appendNotice("Plan mode off; approval mode restored to " + prev)
}

func (m *model) cmdPlan(arg string) {
	arg = strings.TrimSpace(arg)
	lower := strings.ToLower(arg)
	if (m.busy || m.asyncOp != "") && lower != "status" {
		m.appendError("Finish or cancel the current operation before changing plan mode")
		return
	}
	switch lower {
	case "":
		if m.inPlanMode() {
			m.showPlan()
		} else {
			m.enterPlanMode()
		}
	case "status":
		m.showPlan()
	case "off", "exit", "cancel":
		m.exitPlanMode()
	case "edit":
		m.nextCmd = m.openPlanEditor()
	case "approve", "apply", "run":
		m.approvePlan()
	default:
		if m.busy || m.asyncOp != "" {
			m.appendError("Finish or cancel the current operation before starting a plan")
			return
		}
		m.enterPlanMode()
		if !m.inPlanMode() {
			return
		}
		m.plan.turn = true
		m.plan.draft = ""
		m.savePlanState()
		m.addUserMessage("Plan: " + arg)
		m.nextCmd = m.startTurnWithOptions(planPrompt(arg), turnOptions{
			ReadOnly:       true,
			ExpandMentions: true,
			ApprovalMode:   "plan",
			SystemExtra:    "You are in read-only plan mode. Inspect the codebase and produce a plan; do not edit files or run mutating commands.",
		})
	}
}

func (m *model) approvePlan() {
	if !m.inPlanMode() {
		m.appendError("Plan mode is not active")
		return
	}
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation first")
		return
	}
	text := m.planText()
	if strings.TrimSpace(text) == "" {
		m.appendError("No plan to approve; run /plan <task> first")
		return
	}
	prev := approvalFallback(m.plan.prevMode)
	if _, err := m.rt.SetSessionMode(m.ctx, m.sessionID, prev); err != nil {
		m.appendError(err.Error())
		return
	}
	m.plan.active = false
	m.plan.prevMode = ""
	m.plan.turn = false
	m.savePlanState()
	m.addUserMessage("Plan approved")
	m.nextCmd = m.startTurnWithOptions("The plan has been approved. Execute it step by step and verify all changes.\n\n"+text, turnOptions{})
}

func (m *model) planText() string {
	if m.plan == nil {
		return ""
	}
	if strings.TrimSpace(m.plan.draft) != "" {
		return m.plan.draft
	}
	if len(m.plan.items) == 0 {
		return ""
	}
	var b strings.Builder
	for _, item := range m.plan.items {
		fmt.Fprintf(&b, "- [%s] %s\n", item.Status, item.Title)
	}
	return strings.TrimSpace(b.String())
}

func (m *model) showPlan() {
	if m.plan == nil {
		m.appendNotice("No plan yet; use /plan <task>")
		return
	}
	lines := planLines(m.plan.items)
	if strings.TrimSpace(m.plan.draft) != "" {
		lines = append(lines, "", mutedStyle.Render("Draft"), m.plan.draft)
	}
	if !m.inPlanMode() {
		lines = append(lines, "", dimStyle.Render("Plan mode is off."))
	}
	m.appendEntry(entry{kind: entryRaw, lines: lines})
}

func (m *model) handlePlanUpdate(items []protocol.PlanItem) {
	if m.plan == nil {
		m.plan = &planState{entry: -1}
	}
	m.plan.items = items
	m.plan.entry = -1
	m.savePlanState()
	m.layout()
	m.refreshViewport(false)
}

func (m *model) finishPlanTurn() {
	if m.plan == nil || !m.plan.turn {
		return
	}
	m.plan.turn = false
	if text := m.lastEntryText(func(e entry) bool { return e.kind == entryAssistant }); strings.TrimSpace(text) != "" {
		m.plan.draft = text
	}
	m.savePlanState()
}

func planLines(items []protocol.PlanItem) []string {
	lines := []string{brandStyle.Render("Plan")}
	if len(items) == 0 {
		lines = append(lines, dimStyle.Render("  (no structured steps yet)"))
		return lines
	}
	for _, item := range items {
		mark := "[ ]"
		switch item.Status {
		case "in_progress":
			mark = "[~]"
		case "completed":
			mark = "[x]"
		case "failed":
			mark = "[!]"
		}
		lines = append(lines, fmt.Sprintf("  %s %s", mark, item.Title))
	}
	return lines
}

func planPrompt(task string) string {
	return "Create a concise, actionable implementation plan for the task below.\n" +
		"Inspect the codebase with read-only tools. Do not edit files or run mutating commands.\n" +
		"Cover: goal, exact files and changes, risks/edge cases, and verification.\n" +
		"Then call update_plan with the steps.\n\nTask: " + task
}
