package tui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/version"
)

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func sessionTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return "(untitled)"
	}
	return title
}

const resumePreviewCells = 60

func sessionPromptPreview(text string) string {
	clean := oneLine(sanitizeOutput(text))
	if clean == "" {
		return ""
	}
	return truncateCells(clean, resumePreviewCells)
}

func isGenericSessionTitle(title string) bool {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "", "cli session", "new session", "new chat", "untitled", "(untitled)":
		return true
	}
	return false
}

// resumeSessionTitle shows the user's title when one was set, otherwise the
// first user prompt so sessions created with a placeholder title stay legible.
func (m *model) resumeSessionTitle(sess protocol.Session) string {
	title := oneLine(sanitizeOutput(sess.Title))
	if title != "" && !isGenericSessionTitle(title) {
		return title
	}
	if msg, err := m.rt.Store.FirstUserMessage(m.ctx, sess.ID); err == nil {
		if preview := sessionPromptPreview(msg); preview != "" {
			return preview
		}
	}
	return sessionTitle(title)
}

func (m *model) cmdStatus() {
	d := m.rt.Doctor()
	provider, modelName := m.rt.SessionModel(m.sessionID)
	mode := m.rt.Policy.SessionMode(m.sessionID)
	thinking := m.rt.ThinkingLevel(m.sessionID)
	if thinking == "" {
		thinking = "default"
	}
	sess, _ := m.rt.Store.GetSession(m.ctx, m.sessionID)
	msgs, _ := m.rt.Store.ListBranch(m.ctx, m.sessionID, "")
	usage, turns, _ := m.rt.SessionUsage(m.ctx, m.sessionID)
	branch := detectGitBranch(m.rt.Config.Workspace)
	if branch == "" {
		branch = "(not a git repository)"
	}
	lines := []string{
		brandStyle.Render("Status"),
		fmt.Sprintf("workspace   %s", m.rt.Config.Workspace),
		fmt.Sprintf("branch      %s", branch),
		fmt.Sprintf("session     %s  %s", shortID(m.sessionID), sessionTitle(sess.Title)),
		fmt.Sprintf("provider    %s / %s", provider, modelName),
		fmt.Sprintf("thinking    %s", thinking),
		fmt.Sprintf("mode        %s", mode),
		fmt.Sprintf("sandbox     %s (available=%v)", d.Sandbox.Backend, d.Sandbox.Available),
		fmt.Sprintf("trust       %v", d.TrustedWorkspace),
		fmt.Sprintf("tools       %d active, %d deferred", d.ActiveTools, d.DeferredTools),
		fmt.Sprintf("messages    %d", len(msgs)),
		fmt.Sprintf("turns       %d", turns),
		fmt.Sprintf("usage       in=%d out=%d cost=$%.4f%s", usage.InputTokens, usage.OutputTokens, usage.CostUSD, cacheUsageSuffix(usage)),
		fmt.Sprintf("context     ~%d tokens", m.contextTokens),
		fmt.Sprintf("version     %s", version.Version),
	}
	m.appendEntry(entry{kind: entryRaw, lines: lines})
}

func cacheUsageSuffix(u protocol.Usage) string {
	if u.CacheReadTokens == 0 && u.CacheWriteTokens == 0 {
		return ""
	}
	total := u.InputTokens
	if total <= 0 {
		total = u.CacheReadTokens + u.CacheWriteTokens
	}
	hit := 0.0
	if total > 0 {
		hit = float64(u.CacheReadTokens) * 100 / float64(total)
	}
	return fmt.Sprintf(" cache_read=%d cache_write=%d hit=%.0f%%", u.CacheReadTokens, u.CacheWriteTokens, hit)
}

func (m *model) cmdSession() {
	sess, err := m.rt.Store.GetSession(m.ctx, m.sessionID)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	msgs, _ := m.rt.Store.ListBranch(m.ctx, m.sessionID, "")
	usage, turns, _ := m.rt.SessionUsage(m.ctx, m.sessionID)
	lines := []string{
		brandStyle.Render("Session"),
		fmt.Sprintf("id          %s", sess.ID),
		fmt.Sprintf("title       %s", sessionTitle(sess.Title)),
		fmt.Sprintf("provider    %s / %s", sess.Provider, sess.Model),
		fmt.Sprintf("created     %s", sess.CreatedAt.Local().Format("2006-01-02 15:04")),
		fmt.Sprintf("updated     %s", sess.UpdatedAt.Local().Format("2006-01-02 15:04")),
		fmt.Sprintf("messages    %d", len(msgs)),
		fmt.Sprintf("turns       %d", turns),
		fmt.Sprintf("usage       in=%d out=%d cost=$%.4f%s", usage.InputTokens, usage.OutputTokens, usage.CostUSD, cacheUsageSuffix(usage)),
	}
	m.appendEntry(entry{kind: entryRaw, lines: lines})
}

func (m *model) cmdName(arg string) {
	if m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before renaming the session")
		return
	}
	title := strings.TrimSpace(arg)
	if title == "" {
		m.appendError("Usage: /name <title>")
		return
	}
	if err := m.rt.RenameSession(m.ctx, m.sessionID, title); err != nil {
		m.appendError(err.Error())
		return
	}
	m.refreshBanner()
	m.nextCmd = m.showToast("Session renamed to "+title, false)
}

func (m *model) cmdNew() {
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before starting a new session")
		return
	}
	sess, err := m.rt.NewSession(m.ctx, "New Session")
	if err != nil {
		m.appendError(err.Error())
		return
	}
	m.applySession(sess, nil)
	m.appendNotice("Started new session " + shortID(sess.ID))
}

func shellQuotePath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func formatMessageCount(n int) string {
	if n == 1 {
		return "1 msg"
	}
	return fmt.Sprintf("%d msgs", n)
}

func (m *model) buildResumePickerItems(allWorkspaces bool) ([]pickerItem, map[string]protocol.Session, error) {
	var (
		sessions []protocol.Session
		err      error
	)
	if allWorkspaces {
		sessions, err = m.rt.ListAllSessionsFiltered(m.ctx, 80, false)
	} else {
		sessions, err = m.rt.ListSessionsFiltered(m.ctx, 40, false)
	}
	if err != nil {
		return nil, nil, err
	}
	items := make([]pickerItem, 0, len(sessions))
	byID := make(map[string]protocol.Session, len(sessions))
	for _, sess := range sessions {
		if !allWorkspaces && sess.Workspace != m.rt.Config.Workspace {
			continue
		}
		byID[sess.ID] = sess
		title := m.resumeSessionTitle(sess)
		if sess.ID == m.sessionID {
			title += "  ✓ current"
		}
		// Unified 4-field metadata order across Mote / Angus / Niya:
		// <YYYY-MM-DD HH:MM> · <N msgs> · <workspace> · <short-id>
		meta := []string{
			sess.UpdatedAt.Local().Format("2006-01-02 15:04"),
			formatMessageCount(sess.MessageCount),
		}
		if dir := shortenPath(sess.Workspace, 24); dir != "" {
			meta = append(meta, dir)
		}
		meta = append(meta, shortID(sess.ID))
		items = append(items, pickerItem{
			label:  title,
			meta:   strings.Join(meta, " · "),
			search: sess.ID + " " + sess.Workspace + " " + sess.Provider + " " + sess.Model,
			value:  sess.ID,
		})
	}
	return items, byID, nil
}

func (m *model) cmdResume(arg string) {
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before resuming another session")
		return
	}
	trimmed := strings.TrimSpace(arg)
	low := strings.ToLower(trimmed)
	allWorkspaces := low == "--all" || low == "all"
	if trimmed != "" && !allWorkspaces {
		m.loadSessionByID(trimmed)
		return
	}
	items, byID, err := m.buildResumePickerItems(allWorkspaces)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	if len(items) == 0 && !allWorkspaces {
		other, _, otherErr := m.buildResumePickerItems(true)
		if otherErr == nil && len(other) > 0 {
			m.appendNotice(fmt.Sprintf("No saved sessions in this workspace (%d in other workspaces · run /resume --all)", len(other)))
			return
		}
		m.appendNotice("No saved sessions in this workspace")
		return
	}
	if len(items) == 0 {
		m.appendNotice("No saved sessions found across workspaces")
		return
	}
	applyScope := func(showAll bool) {
		nextItems, nextByID, listErr := m.buildResumePickerItems(showAll)
		if listErr != nil || m.picker == nil {
			return
		}
		allWorkspaces = showAll
		byID = nextByID
		m.picker.items = nextItems
		m.picker.index = 0
		if showAll {
			m.picker.title = "Resume session (all workspaces)"
			m.picker.footerHint = "  ↑/↓ select · Ctrl+A current workspace · Enter resume · Esc cancel"
		} else {
			m.picker.title = "Resume session"
			m.picker.footerHint = "  ↑/↓ select · Ctrl+A all workspaces · Enter resume · Esc cancel"
		}
	}
	title := "Resume session"
	footer := "  ↑/↓ select · Ctrl+A all workspaces · Enter resume · Esc cancel"
	if allWorkspaces {
		title = "Resume session (all workspaces)"
		footer = "  ↑/↓ select · Ctrl+A current workspace · Enter resume · Esc cancel"
	}
	m.openPicker(title, items, func(item pickerItem) tea.Cmd {
		id, _ := item.value.(string)
		if sess, ok := byID[id]; ok && sess.Workspace != "" && sess.Workspace != m.rt.Config.Workspace {
			cmd := fmt.Sprintf("cd %s && mote --session %s", shellQuotePath(sess.Workspace), sess.ID)
			m.appendNotice("Session belongs to " + sess.Workspace + " · run (copied): " + cmd)
			return copyNative(cmd)
		}
		m.loadSessionByID(id)
		return nil
	})
	m.picker.footerHint = footer
	m.picker.onToggleAll = func() {
		applyScope(!allWorkspaces)
	}
}

func (m *model) loadSessionByID(id string) {
	sess, msgs, err := m.rt.LoadSession(m.ctx, id)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	m.applySession(sess, msgs)
	m.appendNotice("Resumed session " + shortID(sess.ID) + " · " + m.resumeSessionTitle(sess))
}

func (m *model) cmdRewind(arg string) {
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before rewinding")
		return
	}
	if m.inPlanMode() {
		m.appendError("Plan mode is read-only; run /plan off before rewinding")
		return
	}
	if strings.TrimSpace(arg) != "" {
		m.rewindTo(strings.TrimSpace(arg))
		return
	}
	msgs, err := m.rt.Store.ListBranch(m.ctx, m.sessionID, "")
	if err != nil {
		m.appendError(err.Error())
		return
	}
	items := make([]pickerItem, 0)
	for _, msg := range msgs {
		if msg.Role != protocol.RoleUser || msg.Kind == "steer" || msg.Kind == "background_notice" {
			continue
		}
		items = append(items, pickerItem{
			label: truncateCells(oneLine(msg.Content), 70),
			desc:  fmt.Sprintf("%s · %s", shortID(msg.ID), msg.CreatedAt.Local().Format("01-02 15:04")),
			value: msg.ID,
		})
	}
	if len(items) == 0 {
		m.appendNotice("No user messages to rewind to")
		return
	}
	m.openPicker("Rewind to message", items, func(item pickerItem) tea.Cmd {
		id, _ := item.value.(string)
		m.rewindTo(id)
		return nil
	})
}

func (m *model) rewindTo(id string) {
	restored, err := m.rt.Rewind(m.ctx, m.sessionID, id)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	sess, msgs, err := m.rt.LoadSession(m.ctx, m.sessionID)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	m.applySession(sess, msgs)
	m.appendNotice(fmt.Sprintf("Rewound to %s (%d file(s) restored)", shortID(id), restored))
}

type btwDoneMsg struct {
	question string
	answer   string
	err      error
}

func (m *model) cmdUndo() {
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before undoing")
		return
	}
	if m.inPlanMode() {
		m.appendError("Plan mode is read-only; run /plan off before undoing")
		return
	}
	res, err := m.rt.Undo(m.ctx, m.sessionID)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	draftBefore := strings.TrimSpace(m.input.Value())
	sess, msgs, err := m.rt.LoadSession(m.ctx, m.sessionID)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	m.applySession(sess, msgs)
	if draftBefore == "" && strings.TrimSpace(res.UndonePrompt) != "" {
		m.input.SetValue(res.UndonePrompt)
		m.layout()
	}
	m.appendNotice(fmt.Sprintf("Undid last turn (%d file(s) restored; run /redo to restore)", res.FilesRestored))
}

func (m *model) cmdRedo() {
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before redoing")
		return
	}
	if m.inPlanMode() {
		m.appendError("Plan mode is read-only; run /plan off before redoing")
		return
	}
	restored, err := m.rt.Redo(m.ctx, m.sessionID)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	sess, msgs, err := m.rt.LoadSession(m.ctx, m.sessionID)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	m.applySession(sess, msgs)
	m.appendNotice(fmt.Sprintf("Redid turn (%d file(s) re-applied)", restored))
}

func (m *model) cmdBtw(arg string) {
	q := strings.TrimSpace(arg)
	if q == "" {
		m.appendError("Usage: /btw <question>")
		return
	}
	if m.asyncOp != "" {
		m.appendError("Finish or cancel the current background command before running /btw")
		return
	}
	sid := m.sessionID
	m.appendNotice("btw ? " + oneLine(q))
	m.nextCmd = m.startAsync("Answering side question", func(ctx context.Context) tea.Msg {
		ans, _, err := m.rt.AskSideQuestion(ctx, sid, q, nil)
		return btwDoneMsg{question: q, answer: ans, err: err}
	})
}

func (m *model) handleBtwDone(msg btwDoneMsg) tea.Cmd {
	label, cancelled := m.asyncOp, m.asyncCancelled
	m.finishAsync()
	m.asyncCancelled = false
	if msg.err != nil {
		if cancelled || errors.Is(msg.err, context.Canceled) {
			return m.showToast("Cancelled "+label, true)
		}
		m.appendError("btw: " + msg.err.Error())
		return nil
	}
	body := strings.TrimSpace(msg.answer)
	if body == "" {
		body = "(no answer)"
	}
	m.entries = append(m.entries, entry{kind: entryAssistant, text: "**[btw]** " + body})
	m.refreshViewport(true)
	return nil
}

func (m *model) cmdDiff(arg string) {
	arg = strings.TrimSpace(arg)
	if m.busy {
		m.appendError("Finish or cancel the current turn before running /diff")
		return
	}
	if _, ok := m.rt.Registry.Get("git_diff"); !ok {
		m.appendError("git_diff tool is not available")
		return
	}
	args := map[string]any{}
	path := ""
	if strings.EqualFold(arg, "staged") {
		args["staged"] = true
	} else if arg != "" {
		if strings.HasPrefix(arg, "-") || strings.ContainsAny(arg, "\r\n") {
			m.appendError("invalid diff path")
			return
		}
		path = arg
		args["path"] = path
	}
	detail := arg
	if detail == "" {
		detail = "working tree"
	}
	m.entries = append(m.entries, entry{kind: entryTool, title: "git diff", detail: detail, running: true})
	idx := len(m.entries) - 1
	m.refreshViewport(false)
	started := time.Now()
	sid := m.sessionID
	go func() {
		ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
		defer cancel()
		out, err := m.rt.RunUserGitDiff(ctx, sid, args)
		if err == nil {
			out = boundOutput(sanitizeOutput(out), 50*1024)
		}
		select {
		case m.evCh <- shellDone{output: out, err: err, idx: idx, dur: time.Since(started)}:
		case <-m.ctx.Done():
		}
	}()
}

func (m *model) cmdCopy(arg string) {
	m.nextCmd = nil
	var text string
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "", "last":
		text = m.lastEntryText(func(e entry) bool { return e.kind == entryAssistant })
	case "user":
		text = m.lastEntryText(func(e entry) bool { return e.kind == entryUser })
	case "tool":
		text = m.lastEntryText(func(e entry) bool { return e.kind == entryTool })
	case "selection":
		text = m.selectedText()
	case "code":
		text = lastCodeBlock(m.lastEntryText(func(e entry) bool { return e.kind == entryAssistant }))
	default:
		m.appendError("Usage: /copy [last|user|tool|selection|code]")
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		m.nextCmd = m.showToast("Nothing to copy", true)
		return
	}
	if len(text) > 1<<20 {
		text = text[:1<<20]
	}
	m.nextCmd = copyNative(text)
}

func (m *model) lastEntryText(match func(entry) bool) string {
	for i := len(m.entries) - 1; i >= 0; i-- {
		e := m.entries[i]
		if match(e) && strings.TrimSpace(e.text) != "" {
			return e.text
		}
	}
	return ""
}

func lastCodeBlock(text string) string {
	var blocks []string
	var cur strings.Builder
	in := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if in {
				blocks = append(blocks, cur.String())
				cur.Reset()
			}
			in = !in
			continue
		}
		if in {
			cur.WriteString(line)
			cur.WriteByte('\n')
		}
	}
	if len(blocks) == 0 {
		return ""
	}
	return strings.TrimRight(blocks[len(blocks)-1], "\n")
}

func (m *model) allowedTools() []string {
	if len(m.disabledTools) == 0 {
		return nil
	}
	active, deferred := m.rt.Registry.ListNames()
	names := append(append([]string{}, active...), deferred...)
	out := make([]string, 0, len(names))
	for _, name := range names {
		if !m.disabledTools[name] {
			out = append(out, name)
		}
	}
	return out
}

func (m *model) cmdTools(arg string) {
	arg = strings.TrimSpace(arg)
	switch {
	case arg == "" || strings.EqualFold(arg, "list"):
		m.showTools()
	case strings.EqualFold(arg, "reset"):
		if err := m.persistDisabledTools(map[string]bool{}); err != nil {
			m.appendError(err.Error())
			return
		}
		m.showTools()
		m.nextCmd = m.showToast("Enabled all tools for this session", false)
	case strings.HasPrefix(arg, "+") || strings.HasPrefix(arg, "-"):
		if err := m.toggleTools(arg); err != nil {
			m.appendError(err.Error())
			return
		}
	default:
		tool, ok := m.rt.Registry.Get(arg)
		if !ok {
			m.appendError("Unknown tool: " + arg)
			return
		}
		state := "enabled"
		if m.disabledTools[tool.Name()] {
			state = "disabled"
		}
		lines := []string{
			brandStyle.Render("Tool " + tool.Name()),
			"state       " + state,
			"risk        " + tool.RiskLevel(),
			"parallel    " + fmt.Sprint(tool.ParallelSafe()),
			"tainted     " + fmt.Sprint(tool.Tainted()),
			"description " + tool.Description(),
		}
		m.appendEntry(entry{kind: entryRaw, lines: lines})
	}
}

func (m *model) persistDisabledTools(next map[string]bool) error {
	disabled := make([]string, 0, len(next))
	for name, off := range next {
		if off {
			disabled = append(disabled, name)
		}
	}
	if err := m.rt.SetSessionDisabledTools(m.ctx, m.sessionID, disabled); err != nil {
		return err
	}
	m.disabledTools = next
	return nil
}

func (m *model) toggleTools(arg string) error {
	next := maps.Clone(m.disabledTools)
	if next == nil {
		next = map[string]bool{}
	}
	active, deferred := m.rt.Registry.ListNames()
	known := make(map[string]bool, len(active)+len(deferred))
	for _, name := range append(append([]string{}, active...), deferred...) {
		known[name] = true
	}
	for _, part := range strings.Split(arg, ",") {
		part = strings.TrimSpace(part)
		if len(part) < 2 || (part[0] != '+' && part[0] != '-') {
			return fmt.Errorf("usage: /tools +name,-name | reset")
		}
		name := strings.TrimSpace(part[1:])
		if !known[name] {
			return fmt.Errorf("unknown tool: %s", name)
		}
		if part[0] == '-' {
			next[name] = true
		} else {
			delete(next, name)
		}
	}
	if err := m.persistDisabledTools(next); err != nil {
		return err
	}
	m.showTools()
	return nil
}

func (m *model) showTools() {
	active, deferred := m.rt.Registry.ListNames()
	marker := func(name string) string {
		if m.disabledTools[name] {
			return "[off] "
		}
		return "      "
	}
	lines := []string{brandStyle.Render(fmt.Sprintf("Tools · %d active · %d deferred · %d disabled", len(active), len(deferred), len(m.disabledTools)))}
	lines = append(lines, "", dimStyle.Render("Active"))
	for _, name := range active {
		lines = append(lines, "  "+marker(name)+name)
	}
	if len(deferred) > 0 {
		lines = append(lines, "", dimStyle.Render("Deferred (use tool_search to activate)"))
		for _, name := range deferred {
			lines = append(lines, "  "+marker(name)+name)
		}
	}
	lines = append(lines, "", dimStyle.Render("Use /tools +name or /tools -name to toggle; /tools reset to enable all."))
	m.appendEntry(entry{kind: entryRaw, lines: lines})
}

func (m *model) cmdTrust(arg string) {
	arg = strings.ToLower(strings.TrimSpace(arg))
	workspace := m.rt.Config.Workspace
	trusted := security.IsWorkspaceTrusted(workspace)
	switch arg {
	case "", "status":
		status := "untrusted"
		if trusted {
			status = "trusted"
		}
		m.appendNotice(fmt.Sprintf("Workspace %s: %s", status, workspace))
		return
	case "allow", "true", "yes", "deny", "false", "no":
	default:
		m.appendError("Usage: /trust [status|allow|deny]")
		return
	}
	allow := arg == "allow" || arg == "true" || arg == "yes"
	label := "Allow project trust"
	desc := "Persist trust and load project .mote config/plugins/MCP after restart"
	if !allow {
		label = "Remove project trust"
		desc = "Remove this workspace from the trust list"
	}
	m.openPicker("Workspace trust", []pickerItem{
		{label: label, desc: desc, value: allow},
		{label: "Cancel", desc: "Leave trust unchanged", value: nil},
	}, func(item pickerItem) tea.Cmd {
		ok, _ := item.value.(bool)
		if item.value == nil {
			return nil
		}
		var err error
		if ok {
			err = security.TrustWorkspace(workspace)
		} else {
			err = security.UntrustWorkspace(workspace)
		}
		if err != nil {
			m.appendError(err.Error())
			return nil
		}
		if ok {
			return m.showToast("Workspace trusted · restart mote to load project config", false)
		}
		return m.showToast("Workspace trust removed", false)
	})
}

func (m *model) cmdLogout(arg string) {
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before logging out")
		return
	}
	provider := strings.ToLower(strings.TrimSpace(arg))
	if provider == "" {
		provider, _ = m.rt.SessionModel(m.sessionID)
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		m.appendError("No active provider")
		return
	}
	m.openPicker("Log out provider", []pickerItem{
		{label: "Log out " + provider, desc: "Remove the stored credential; environment keys are not deleted", value: true},
		{label: "Cancel", desc: "Keep the credential", value: false},
	}, func(item pickerItem) tea.Cmd {
		ok, _ := item.value.(bool)
		if !ok {
			return nil
		}
		res, err := m.rt.LogoutProvider(m.ctx, m.sessionID, provider)
		if err != nil {
			m.appendError(err.Error())
			return nil
		}
		if !res.Removed {
			if res.EnvKeyStillSet {
				return m.showToast("No stored credential for "+provider+"; environment key still active", true)
			}
			return m.showToast("No stored credential for "+provider, true)
		}
		msg := "Logged out " + provider
		if res.SwitchedTo != "" {
			msg += "; switched to " + res.SwitchedTo
		}
		if res.EnvKeyStillSet {
			msg += "; environment key still active"
		}
		m.refreshBanner()
		return m.showToast(msg, false)
	})
}
