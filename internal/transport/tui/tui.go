package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
)

const (
	defaultInputPlaceholder = "Ask anything · / commands · @file · !shell · Ctrl+J newline"
	busyInputPlaceholder    = "Type to steer · Tab queues follow-up"
)

type eventMsg protocol.Event
type turnDoneMsg struct {
	trace protocol.TurnTrace
	err   error
}
type approvalPromptMsg struct {
	req             protocol.ApprovalRequest
	reply           chan protocol.ApprovalDecision
	detached        bool
	parentSessionID string
}
type askPromptMsg struct {
	req   protocol.AskRequest
	reply chan protocol.AskResponse
}
type shellDelta struct {
	idx  int
	text string
}
type shellDone struct {
	output string
	err    error
	idx    int
	dur    time.Duration
}
type asyncCmdDoneMsg struct {
	op          string
	notice      string
	err         error
	refreshView bool
}
type tickMsg time.Time
type clipboardImageMsg struct {
	img protocol.ImageAttachment
	err error
}

type model struct {
	ctx       context.Context
	rt        *runtime.Runtime
	sessionID string
	prog      programStatusReporter
	progRest  programStatus
	width     int
	height    int

	vp    viewport.Model
	input textarea.Model

	entries       []entry
	nextEntryID   uint64
	expandedTurns map[string]bool
	lineTargets   map[int]clickTarget
	banner        []string

	bannerDirty bool
	bannerWidth int

	toast        string
	toastWarning bool
	toastUntil   time.Time
	quitArmedAt  time.Time

	asyncCancel    context.CancelFunc
	asyncCancelled bool

	streamBuf      strings.Builder
	thinkBuf       strings.Builder
	streamPending  bool
	lastStreamDraw time.Time

	busy           bool
	asyncOp        string
	phase          string
	phaseDetail    string
	turnStarted    time.Time
	thoughtStarted time.Time
	usage          protocol.Usage
	initDraft      *runtime.InstructionDraft
	contextTokens  int
	toolEntries    map[string]int
	toolBatchID    string
	toolBatchSeq   int
	thoughtEntry   int
	watchedTasks   map[string]bool
	taskCheck      time.Time

	gitBranch   string
	gitBranchAt time.Time

	autoIndex  int
	autoClosed bool
	lastInput  string

	menuCacheKey   string
	menuCacheKind  menuKind
	menuCacheItems []menuItem

	history      []string
	historyIdx   int
	historyDraft string
	historyPath  string
	prefs        uiPrefs

	historySearch      *historySearchState
	transcript         *transcriptState
	settings           *settingsState
	editingQueueID     string
	editingQueueKind   string
	approvalFullscreen bool

	login            *loginWizard
	picker           *pickerState
	plan             *planState
	selection        *selectionState
	draftImages      []protocol.ImageAttachment
	clipboardReading bool
	nativePaste      nativePasteState
	nativePasteOn    bool
	clipboardText    func() (string, error)
	now              func() time.Time
	disabledTools    map[string]bool

	queue               []tea.Msg
	queuedItems         []protocol.QueuedPrompt
	shellCancel         context.CancelFunc
	pendingApproval     *approvalPromptMsg
	approvalScroll      int
	approvalFeedbacking bool
	pendingAsk          *askPromptMsg
	askUI               *askUIState
	nextCmd             tea.Cmd

	initialPrompt string
	evCh          chan tea.Msg

	agentBadges    []statusBadge
	agentBadgesAt  time.Time
	agentBadgesSID string
}

// 8-dot Braille spinner with a single blank dot rotating clockwise around the
// perimeter (dots 1→4→5→6→8→7→3→2). Keep this exact order; 6-dot spinners
// (⠋..⠏) leave row 4 empty and visually float above ASCII x-height.
var spinnerFrames = []string{"⣾", "⣷", "⣯", "⣟", "⡿", "⢿", "⣻", "⣽"}

// Options configures an interactive TUI launch.
type Options struct {
	SessionID     string
	Approval      string
	InitialPrompt string
}

// RunWithOptions launches the TUI with optional initial prompt and session settings.
func RunWithOptions(ctx context.Context, rt *runtime.Runtime, opts Options) error {
	restoreConsole := prepareConsole()
	defer restoreConsole()
	// Signal-delivered Ctrl+C (for example when a Windows console sends
	// CTRL_C_EVENT instead of a key event) must behave like the Ctrl+C key
	// rather than aborting the program and skipping turn cancellation.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sess, err := rt.EnsureSession(ctx, strings.TrimSpace(opts.SessionID), "CLI Session", "", "")
	if err != nil {
		return err
	}
	msgs, err := rt.Store.ListBranch(ctx, sess.ID, "")
	if err != nil {
		return err
	}
	if opts.Approval != "" && sess.PermissionMode != "plan" && sess.PermissionMode != opts.Approval {
		sess.PermissionMode, err = rt.SetSessionMode(ctx, sess.ID, opts.Approval)
		if err != nil {
			return err
		}
	}
	m := newModel(ctx, rt, sess.ID)
	defer func() {
		rt.SetEventSink(nil)
		rt.SetBackgroundInteractionFactory(nil)
	}()
	m.applySession(sess, msgs)
	m.initialPrompt = strings.TrimSpace(opts.InitialPrompt)
	defer m.finishProgramStatus()
	p := tea.NewProgram(m, tea.WithContext(ctx), tea.WithoutSignalHandler())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	stopSig := make(chan struct{})
	var sigWG sync.WaitGroup
	sigWG.Add(1)
	go func() {
		defer sigWG.Done()
		for {
			select {
			case <-stopSig:
				return
			case <-sigCh:
				p.Send(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
			}
		}
	}()
	_, err = p.Run()
	signal.Stop(sigCh)
	close(stopSig)
	sigWG.Wait()
	return err
}

func newModel(ctx context.Context, rt *runtime.Runtime, sessionID string) *model {
	ta := textarea.New()
	ta.Prompt = ""
	ta.ShowLineNumbers = false
	ta.EndOfBufferCharacter = ' '
	ta.Placeholder = defaultInputPlaceholder
	ta.CharLimit = 32768
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = 6
	ta.MaxContentHeight = 32768
	keys := textarea.DefaultKeyMap()
	keys.InsertNewline = key.NewBinding(key.WithKeys("ctrl+j", "alt+enter", "shift+enter", "ctrl+enter"), key.WithHelp("ctrl+j", "newline"))
	keys.LinePrevious = key.NewBinding(key.WithKeys("up"), key.WithHelp("up", "previous line"))
	keys.LineNext = key.NewBinding(key.WithKeys("down"), key.WithHelp("down", "next line"))
	ta.KeyMap = keys

	plain := lipgloss.NewStyle()
	styles := textarea.DefaultDarkStyles()
	styles.Focused.Base = plain
	styles.Focused.CursorLine = plain
	styles.Focused.CursorLineNumber = plain
	styles.Focused.EndOfBuffer = plain
	styles.Focused.LineNumber = plain
	styles.Focused.Text = fg(theme.text)
	styles.Focused.Placeholder = fg(theme.dim)
	styles.Focused.Prompt = fg(theme.accent)
	if theme.colorsOn {
		styles.Focused.Selection = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.text)).Background(lipgloss.Color(theme.selectedBg))
	} else {
		styles.Focused.Selection = plain
	}
	styles.Blurred = styles.Focused
	styles.Cursor.Color = lipgloss.Color(theme.accent)
	styles.Cursor.Shape = tea.CursorBlock
	styles.Cursor.Blink = true
	ta.SetStyles(styles)
	ta.SetVirtualCursor(false)
	ta.Focus()

	vp := viewport.New()
	vp.SoftWrap = false

	m := &model{
		ctx:           ctx,
		rt:            rt,
		sessionID:     sessionID,
		width:         80,
		height:        24,
		vp:            vp,
		input:         ta,
		evCh:          make(chan tea.Msg, 256),
		toolEntries:   map[string]int{},
		thoughtEntry:  -1,
		disabledTools: map[string]bool{},
		historyIdx:    0,
		bannerDirty:   true,
		prog:          newProgramStatusReporter(),
		progRest:      psIdle,
		nativePasteOn: goruntime.GOOS == "windows",
		clipboardText: readClipboardText,
		now:           time.Now,
	}
	if rt != nil {
		m.prefs = loadUIPrefs(rt.Config.DataDir)
		if strings.TrimSpace(os.Getenv("MOTE_THEME")) == "" && m.prefs.Theme != "" {
			applyThemeName(m.prefs.Theme)
		}
		if !m.prefs.HistoryDisabled {
			m.historyPath = historyFilePath(rt.Config.DataDir, rt.Config.Workspace)
			m.history = loadHistoryFile(m.historyPath)
			m.historyIdx = len(m.history)
		}
		rt.SetEventSink(func(ev protocol.Event) {
			select {
			case m.evCh <- eventMsg(ev):
			case <-ctx.Done():
			}
		})
		rt.SetBackgroundInteractionFactory(func(parentID, childID, profile string) (protocol.ApprovalHook, protocol.AskHook) {
			approval := protocol.ApprovalHookFunc(func(reqCtx context.Context, req protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
				tag := fmt.Sprintf("[background %s #%s]", cmp.Or(profile, "subagent"), shortID(childID))
				if !strings.HasPrefix(req.Reason, "[background ") {
					if strings.TrimSpace(req.Reason) != "" {
						req.Reason = tag + " " + req.Reason
					} else {
						req.Reason = tag
					}
				}
				ch := make(chan protocol.ApprovalDecision, 1)
				select {
				case m.evCh <- approvalPromptMsg{req: req, reply: ch, detached: true, parentSessionID: parentID}:
				case <-reqCtx.Done():
					return protocol.ApprovalDecision{Approved: false}, reqCtx.Err()
				case <-ctx.Done():
					return protocol.ApprovalDecision{Approved: false}, ctx.Err()
				}
				select {
				case <-reqCtx.Done():
					return protocol.ApprovalDecision{Approved: false}, reqCtx.Err()
				case <-ctx.Done():
					return protocol.ApprovalDecision{Approved: false}, ctx.Err()
				case dec := <-ch:
					return dec, nil
				}
			})
			return approval, nil
		})
	}
	m.layout()
	m.refreshViewport(true)
	return m
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{waitEvent(m.ctx, m.evCh), m.syncProgramStatus()}
	if prompt := m.consumeInitialPrompt(); prompt != "" {
		m.rememberInput(prompt)
		m.layout()
		m.addUserMessage(prompt)
		cmds = append(cmds, m.startTurnWithOptions(prompt, turnOptions{ExpandMentions: true}))
	}
	return tea.Batch(cmds...)
}

func (m *model) consumeInitialPrompt() string {
	prompt := strings.TrimSpace(m.initialPrompt)
	m.initialPrompt = ""
	return prompt
}

func waitEvent(ctx context.Context, ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		select {
		case v := <-ch:
			return v
		case <-ctx.Done():
			return nil
		}
	}
}

func (m *model) tick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// ---------------------------------------------------------------------------
// Layout

func (m *model) contentWidth() int {
	return max(10, m.width-1)
}

func (m *model) bodyHeight() int {
	return max(3, m.height-m.dockHeight())
}

func (m *model) imageRows() int {
	if len(m.draftImages) > 0 {
		return 1
	}
	return 0
}

func (m *model) dockHeight() int {
	// status + step checklist + queued messages + attachment + input (top/bottom rules + textarea rows) + footer, plus autocomplete menu
	return 2 + m.stepChecklistHeight() + m.queuedMessageHeight() + m.imageRows() + max(1, m.input.Height()) + 2 + m.autoRows()
}

func (m *model) layout() {
	if m.rt == nil {
		return
	}
	m.input.SetWidth(max(6, m.contentWidth()-3))
	m.vp.SetWidth(m.contentWidth())
	m.vp.SetHeight(m.bodyHeight())
}

func (m *model) menuItems() (menuKind, []menuItem) {
	key := fmt.Sprintf("%t|%t|%t|%t|%t|%s|%d|%d", m.login != nil, m.picker != nil, m.pendingApproval != nil, m.pendingAsk != nil,
		m.autoClosed, m.input.Value(), m.input.Line(), m.input.Column())
	if key == m.menuCacheKey {
		return m.menuCacheKind, m.menuCacheItems
	}
	kind, items := m.computeMenu()
	m.menuCacheKey = key
	m.menuCacheKind = kind
	m.menuCacheItems = items
	return kind, items
}

func (m *model) computeMenu() (menuKind, []menuItem) {
	if m.login != nil || m.picker != nil || m.pendingApproval != nil || m.pendingAsk != nil || m.autoClosed || m.historySearch != nil || m.settings != nil || m.transcript != nil {
		return menuNone, nil
	}
	value := m.input.Value()
	if m.input.LineCount() == 1 {
		trimmed := strings.TrimSpace(value)
		if (value == "/" || isSlashCommandInput(value)) && !strings.ContainsAny(value, " \t") {
			query := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
			var exact, prefix []menuItem
			for _, cmd := range m.availableCommands() {
				name := strings.ToLower(cmd.name)
				if !strings.HasPrefix(name, query) {
					continue
				}
				item := menuItem{label: commandLabel(cmd), value: cmd.name, desc: cmd.desc}
				if name == query {
					exact = append(exact, item)
				} else {
					prefix = append(prefix, item)
				}
			}
			out := append(exact, prefix...)
			if len(out) > 0 {
				return menuSlash, out
			}
		}
	}
	if m.rt != nil {
		if _, partial, ok := m.activeMention(); ok {
			if items := completeFiles(m.rt.Config.Workspace, partial); len(items) > 0 {
				return menuFile, items
			}
		}
	}
	return menuNone, nil
}

func (m *model) autoRows() int {
	_, items := m.menuItems()
	if len(items) == 0 {
		return 0
	}
	rows := min(len(items), 6)
	if len(items) > rows {
		rows++
	}
	return rows
}

func (m *model) updateAutocomplete() {
	value := m.input.Value()
	if value != m.lastInput {
		m.autoClosed = false
		m.autoIndex = 0
		m.lastInput = value
	}
	_, items := m.menuItems()
	if len(items) == 0 {
		m.autoIndex = 0
		m.layout()
		return
	}
	m.autoIndex = min(m.autoIndex, len(items)-1)
	m.layout()
}

// ---------------------------------------------------------------------------
// Viewport content

func (m *model) refreshBanner() {
	m.bannerDirty = true
	m.bannerWidth = 0
}

func (m *model) ensureBanner(width int) {
	if !m.bannerDirty && m.bannerWidth == width {
		return
	}
	m.banner = buildBanner(m.rt, m.sessionID, width)
	m.bannerWidth = width
	m.bannerDirty = false
}

func (m *model) invalidateEntries() {
	for i := range m.entries {
		m.entries[i].invalidate()
	}
}

func (m *model) showBanner() bool {
	if m.busy || m.streamBuf.Len() > 0 || m.thinkBuf.Len() > 0 {
		return false
	}
	for i := range m.entries {
		switch m.entries[i].kind {
		case entryUser, entryAssistant, entryThinking, entryTool:
			return false
		}
	}
	return true
}

func (m *model) refreshViewport(forceBottom bool) {
	if m.rt == nil {
		return
	}
	m.trimEntries()
	width := m.contentWidth()
	atBottom := forceBottom || m.vp.AtBottom()

	var b strings.Builder
	lineCount := 0
	writeLines := func(lines []string) {
		for _, line := range lines {
			b.WriteString(fitLine(line, width))
			b.WriteByte('\n')
			lineCount++
		}
	}
	bannerOffset := 0
	if m.showBanner() {
		m.ensureBanner(width)
		writeLines(m.banner)
		bannerOffset = lineCount
	}
	entryLines, entryTargets := renderEntriesWithTargets(m.entries, width, m.rt.Config.ShowThoughts, m.expandedTurns)
	writeLines(entryLines)
	m.lineTargets = make(map[int]clickTarget, len(entryTargets))
	for idx, tgt := range entryTargets {
		m.lineTargets[bannerOffset+idx] = tgt
	}
	if m.streamBuf.Len() > 0 {
		writeLines(m.streamTail(width))
	}
	m.vp.SetContent(b.String())
	if atBottom {
		m.vp.GotoBottom()
	}
}

func (m *model) streamTail(width int) []string {
	raw := m.streamBuf.String()
	var rendered string
	if len(raw) > 48*1024 {
		rendered = strings.Join(wrapCells(raw, max(8, width-4)), "\n")
	} else {
		rendered = renderMarkdown(raw, max(8, width-4))
	}
	lines := strings.Split(rendered, "\n")
	out := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		if line == "" {
			out = append(out, "")
			continue
		}
		out = append(out, "  "+line)
	}
	out = append(out, "")
	return out
}

func (m *model) trimEntries() {
	const maxEntries = 600
	if len(m.entries) <= maxEntries {
		return
	}
	drop := len(m.entries) - maxEntries
	m.entries = append([]entry(nil), m.entries[drop:]...)
	m.selection = nil
	if m.thoughtEntry >= 0 {
		if m.thoughtEntry < drop {
			m.thoughtEntry = -1
		} else {
			m.thoughtEntry -= drop
		}
	}
	if len(m.toolEntries) > 0 {
		next := make(map[string]int, len(m.toolEntries))
		for id, idx := range m.toolEntries {
			if idx >= drop {
				next[id] = idx - drop
			}
		}
		m.toolEntries = next
	}
}

func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

func sanitizeOutput(s string) string {
	s = stripControl(xansi.Strip(s))
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.ReplaceAll(s, "\t", "    ")
}

func boundOutput(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n… (truncated)"
}

func (m *model) appendEntry(e entry) {
	if e.id == 0 {
		m.nextEntryID++
		e.id = m.nextEntryID
	}
	m.entries = append(m.entries, e)
	m.refreshViewport(false)
}

func (m *model) appendNotice(text string) {
	m.appendEntry(entry{kind: entryNotice, text: sanitizeOutput(text)})
}

func (m *model) appendError(text string) {
	m.appendEntry(entry{kind: entryError, text: sanitizeOutput(text)})
}

const toastDuration = 2 * time.Second

// showToast displays a transient message in the status row above the input.
// Unlike appendNotice it never becomes part of the transcript. Expiry is
// driven by the shared tick loop so a dropped command cannot leave it stuck.
func (m *model) showToast(text string, warning bool) tea.Cmd {
	m.toast = oneLine(sanitizeOutput(text))
	m.toastWarning = warning
	m.toastUntil = time.Now().Add(toastDuration)
	return m.tick()
}

func (m *model) clearExpiredToast(now time.Time) {
	if m.toast == "" || now.Before(m.toastUntil) {
		return
	}
	m.toast = ""
	m.toastWarning = false
}

func (m *model) startAsync(label string, run func(context.Context) tea.Msg) tea.Cmd {
	ctx, cancel := context.WithCancel(m.ctx)
	m.asyncCancel = cancel
	m.asyncCancelled = false
	m.asyncOp = label
	m.turnStarted = time.Now()
	return tea.Batch(m.tick(), func() tea.Msg { return run(ctx) })
}

func (m *model) finishAsync() {
	if m.asyncCancel != nil {
		m.asyncCancel()
		m.asyncCancel = nil
	}
	m.asyncOp = ""
}

func (m *model) cancelAsync() tea.Cmd {
	label := m.asyncOp
	if label == "" {
		return nil
	}
	if m.asyncCancel != nil {
		m.asyncCancel()
		m.asyncCancel = nil
	}
	m.asyncCancelled = true
	return m.showToast("Cancelling "+label, true)
}

func (m *model) addUserMessage(text string) {
	m.addUserMessageWithID(text, "")
}

func (m *model) addUserMessageWithID(text, messageID string) {
	m.selection = nil
	m.thoughtEntry = -1
	m.nextEntryID++
	m.entries = append(m.entries, entry{id: m.nextEntryID, kind: entryUser, text: text, messageID: messageID})
	m.refreshViewport(true)
}

// ---------------------------------------------------------------------------
// Update

func (m *model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Always handle non-input system, window, and background channel events
	// even while a picker or login overlay is open so evCh never starves.
	switch msg := msg.(type) {
	case agentWaitMsg:
		if msg.parent == m.sessionID {
			m.showAgentResult(msg.result, msg.err)
		}
		return m, nil

	case asyncCmdDoneMsg:
		label, cancelled := m.asyncOp, m.asyncCancelled
		m.finishAsync()
		m.asyncCancelled = false
		m.progRest = programStatusForAsync(msg.err, cancelled)
		if msg.err != nil {
			if cancelled || errors.Is(msg.err, context.Canceled) {
				return m, m.showToast("Cancelled "+label, true)
			}
			m.appendError(msg.err.Error())
			return m, nil
		}
		if msg.refreshView {
			m.refreshBanner()
			m.invalidateEntries()
			m.refreshGitBranch(true)
		}
		if msg.notice != "" {
			return m, m.showToast(msg.notice, false)
		}
		return m, nil

	case reviewDiffDoneMsg:
		return m, m.handleReviewDiffDone(msg)

	case btwDoneMsg:
		return m, m.handleBtwDone(msg)

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.selection = nil
		m.invalidateEntries()
		m.refreshBanner()
		m.layout()
		m.refreshViewport(false)
		return m, nil

	case approvalPromptMsg, askPromptMsg:
		m.queue = append(m.queue, msg)
		m.nextPrompt()
		m.layout()
		return m, waitEvent(m.ctx, m.evCh)

	case shellDelta:
		if msg.idx >= 0 && msg.idx < len(m.entries) {
			m.showLiveOutput(msg.idx, msg.text)
		}
		return m, waitEvent(m.ctx, m.evCh)
	case shellDone:
		m.shellCancel = nil
		m.progRest = programStatusForShell(msg.err)
		cleanOut := strings.TrimRight(sanitizeOutput(m.redact(msg.output)), "\n")
		if msg.idx >= 0 && msg.idx < len(m.entries) {
			e := &m.entries[msg.idx]
			e.running = false
			e.isError = msg.err != nil
			e.meta = formatDuration(msg.dur)
			e.durationMS = msg.dur.Milliseconds()
			if msg.err != nil {
				e.text = sanitizeOutput(m.redact(msg.err.Error()))
			} else if strings.TrimSpace(cleanOut) != "" {
				e.text = cleanOut
				e.expanded = true
			}
			e.invalidate()
		}
		if msg.err != nil {
			m.appendError(m.redact(msg.err.Error()))
		} else {
			m.refreshViewport(false)
		}
		return m, waitEvent(m.ctx, m.evCh)

	case eventMsg:
		return m, m.handleEvent(protocol.Event(msg))

	case turnDoneMsg:
		m.progRest = programStatusForTurn(msg.trace.StopReason, msg.err)
		m.thoughtEntry = -1
		m.busy = false
		m.phase = ""
		m.phaseDetail = ""
		m.clearForegroundPrompts()
		m.flushThinking()
		m.flushStream()
		m.finishPlanTurn()
		m.refreshGitBranch(true)
		if msg.err != nil {
			m.appendError("Turn failed: " + msg.err.Error())
		}
		receipt := usageReceipt(m.turnStarted, msg.trace.Usage)
		if msg.trace.Usage.InputTokens+msg.trace.Usage.OutputTokens > 0 || msg.trace.Usage.CostUSD > 0 {
			m.appendEntry(entry{kind: entryReceipt, text: receipt})
		}
		m.refreshViewport(false)
		if msg.err == nil && msg.trace.StopReason != "cancelled" && m.rt != nil {
			if next, ok := m.popNextQueuedTurn(); ok {
				m.syncQueued()
				displayText := next.Text
				if displayText == "" && len(next.Images) > 0 {
					displayText = formatImageBadges(len(next.Images))
				}
				m.addUserMessage(displayText)
				return m, tea.Batch(waitEvent(m.ctx, m.evCh), m.startTurnWithOptions(next.Text, turnOptions{
					Images:         next.Images,
					ExpandMentions: true,
				}))
			}
		}
		m.syncQueued()
		return m, waitEvent(m.ctx, m.evCh)

	case goalDoneMsg:
		stopReason := protocol.StopReason("end_turn")
		if msg.err != nil || msg.state.Status == runtime.GoalBlocked {
			stopReason = "error"
		} else if msg.state.Status == runtime.GoalCancelled {
			stopReason = "cancelled"
		}
		m.progRest = programStatusForTurn(stopReason, msg.err)
		m.thoughtEntry = -1
		m.busy = false
		m.phase = ""
		m.phaseDetail = ""
		m.clearForegroundPrompts()
		m.flushThinking()
		m.flushStream()
		m.finishPlanTurn()
		m.refreshGitBranch(true)
		if msg.err != nil && !errors.Is(msg.err, context.Canceled) {
			m.appendError("Goal failed: " + msg.err.Error())
		}
		receipt := usageReceipt(m.turnStarted, msg.state.Usage)
		if msg.state.Usage.InputTokens+msg.state.Usage.OutputTokens > 0 || msg.state.Usage.CostUSD > 0 {
			m.appendEntry(entry{kind: entryReceipt, text: fmt.Sprintf("goal %s (%d/%d cycles) · %s", msg.state.Status, msg.state.Cycle, msg.state.MaxCycles, receipt)})
		}
		m.refreshViewport(false)
		if msg.err == nil && msg.state.Status == runtime.GoalCompleted {
			if next, ok := m.popNextQueuedTurn(); ok {
				displayText := next.Text
				if displayText == "" && len(next.Images) > 0 {
					displayText = formatImageBadges(len(next.Images))
				}
				m.addUserMessage(displayText)
				return m, tea.Batch(waitEvent(m.ctx, m.evCh), m.startTurnWithOptions(next.Text, turnOptions{
					Images:         next.Images,
					ExpandMentions: true,
				}))
			}
		}
		m.syncQueued()
		return m, waitEvent(m.ctx, m.evCh)

	case tickMsg:
		m.clearExpiredToast(time.Now())
		if time.Since(m.taskCheck) >= time.Second {
			m.pollTasks()
		}
		if len(m.watchedTasks) == 0 && !m.busy && m.shellCancel == nil && m.asyncOp == "" && m.toast == "" {
			return m, nil
		}
		if m.streamPending && time.Since(m.lastStreamDraw) >= 80*time.Millisecond {
			m.streamPending = false
			m.lastStreamDraw = time.Now()
			m.refreshViewport(false)
		}
		return m, m.tick()

	case copiedMsg:
		if msg.chars == 0 {
			return m, m.showToast(copyNotice(msg), true)
		}
		if msg.err != nil {
			// OSC52 is the fallback when the native clipboard is unavailable
			// (for example over SSH or with MOTE_NO_NATIVE_CLIPBOARD).
			return m, tea.Batch(tea.SetClipboard(msg.text), m.showToast(fmt.Sprintf("Copied %d chars via OSC52", msg.chars), false))
		}
		return m, m.showToast(copyNotice(msg), false)

	case clipboardImageMsg:
		m.clipboardReading = false
		if msg.err != nil {
			return m, m.showToast("Image paste: "+msg.err.Error(), true)
		}
		chip, sizeKiB := m.attachDraftImage(msg.img)
		m.layout()
		m.refreshViewport(false)
		return m, m.showToast(fmt.Sprintf("Attached image %s (%d KiB) · Backspace on empty input or /paste clear", chip, sizeKiB), false)

	case editorFinishedMsg:
		return m.handleEditorFinished(msg)
	}

	if m.login != nil {
		return m.updateLogin(msg)
	}
	if m.picker != nil {
		return m.updatePicker(msg)
	}
	if m.settings != nil {
		return m.handleSettings(msg)
	}
	if m.transcript != nil {
		return m.handleTranscript(msg)
	}
	if m.historySearch != nil {
		return m.handleHistorySearch(msg)
	}

	switch msg := msg.(type) {
	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case tea.PasteMsg:
		if m.shellCancel != nil || (m.pendingApproval != nil && !m.approvalFeedbacking) || (m.askUI != nil && !m.askUI.otherMode) {
			return m, nil
		}
		if handled, cmd := m.handlePastedText(msg.Content); handled {
			return m, cmd
		}
		msg.Content = normalizePastedText(msg.Content)
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.historyIdx = len(m.history)
		m.updateAutocomplete()
		return m, cmd
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	updated, cmd := m.update(msg)
	if mm, ok := updated.(*model); ok {
		if raw := mm.syncProgramStatus(); raw != nil {
			cmd = tea.Batch(cmd, raw)
		}
	}
	return updated, cmd
}

func (m *model) handleEvent(ev protocol.Event) tea.Cmd {
	if ev.SessionID != "" && m.sessionID != "" && ev.SessionID != m.sessionID {
		return waitEvent(m.ctx, m.evCh)
	}
	switch ev.Type {
	case protocol.EventTurnStart:
		m.busy = true
		m.phase = "Thinking"
		m.phaseDetail = ""
		m.thoughtStarted = time.Time{}
		m.toolBatchID = ""
	case protocol.EventThinkingDelta:
		if s, ok := ev.Payload["text"].(string); ok && s != "" {
			m.toolBatchID = ""
			if m.thoughtStarted.IsZero() {
				m.thoughtStarted = time.Now()
			}
			m.thinkBuf.WriteString(s)
			m.phase = "Thought"
			m.phaseDetail = truncateCells(oneLine(lastRunes(m.thinkBuf.String(), 160)), 60)
		}
	case protocol.EventTextDelta:
		if s, ok := ev.Payload["text"].(string); ok && s != "" {
			m.toolBatchID = ""
			m.flushThinking()
			m.streamBuf.WriteString(s)
			m.phase = "Generating"
			m.phaseDetail = ""
			m.streamPending = true
			if time.Since(m.lastStreamDraw) >= 80*time.Millisecond {
				m.streamPending = false
				m.lastStreamDraw = time.Now()
				m.refreshViewport(false)
			}
		}
	case protocol.EventToolCallStart:
		name, _ := ev.Payload["tool_name"].(string)
		args, _ := ev.Payload["args"].(map[string]any)
		callID, _ := ev.Payload["call_id"].(string)
		if protocol.PayloadSubagentID(ev.Payload) != "" {
			m.phase = "Subagent"
			m.phaseDetail = name
			for idx := len(m.entries) - 1; idx >= 0; idx-- {
				if m.entries[idx].kind == entryTool && m.entries[idx].running && m.entries[idx].title == "spawn_agent" {
					summary := strings.TrimSpace(cmp.Or(name, "tool") + " " + summarizeToolArgs(name, args))
					m.showLiveOutput(idx, "▸ "+summary+"\n")
					break
				}
			}
			return waitEvent(m.ctx, m.evCh)
		}
		m.flushThinking()
		m.flushStream()
		m.phase = "Running tool"
		m.phaseDetail = name
		if name == "update_plan" {
			// The live checklist replaces this tool row in the transcript.
			m.refreshViewport(false)
			return waitEvent(m.ctx, m.evCh)
		}
		if m.toolBatchID == "" {
			m.toolBatchSeq++
			m.toolBatchID = fmt.Sprintf("b%d", m.toolBatchSeq)
		}
		var patchFiles []string
		if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
			if patch, ok := args["patch"].(string); ok {
				patchFiles = patchTargets(patch)
			}
		}
		m.noteToolActivity(name)
		m.entries = append(m.entries, entry{
			kind:       entryTool,
			title:      cmp.Or(name, "tool"),
			detail:     summarizeToolArgs(name, args),
			batchID:    m.toolBatchID,
			startedAt:  time.Now(),
			patchFiles: patchFiles,
			running:    true,
			expanded:   m.prefs.ExpandToolOutput,
		})
		if callID != "" {
			m.toolEntries[callID] = len(m.entries) - 1
		}
		m.refreshViewport(false)
	case protocol.EventToolOutputDelta:
		if protocol.PayloadSubagentID(ev.Payload) != "" {
			return waitEvent(m.ctx, m.evCh)
		}
		id, _ := ev.Payload["call_id"].(string)
		if idx, ok := m.toolEntries[id]; ok && idx >= 0 && idx < len(m.entries) {
			text, _ := ev.Payload["text"].(string)
			m.showLiveOutput(idx, text)
		}
	case protocol.EventToolCallResult:
		if protocol.PayloadSubagentID(ev.Payload) != "" {
			return waitEvent(m.ctx, m.evCh)
		}
		name, _ := ev.Payload["tool_name"].(string)
		callID, _ := ev.Payload["call_id"].(string)
		isErr, _ := ev.Payload["is_error"].(bool)
		content, _ := ev.Payload["content"].(string)
		content = boundOutput(sanitizeOutput(content), 8192)
		duration, _ := protocol.PayloadInt64(ev.Payload, "duration_ms")
		if name == "update_plan" && !isErr {
			m.phase = "Thinking"
			m.phaseDetail = ""
			return waitEvent(m.ctx, m.evCh)
		}
		if isErr && name != "update_plan" {
			m.noteToolFailure()
		}
		idx, ok := m.toolEntries[callID]
		if !ok || idx < 0 || idx >= len(m.entries) {
			m.entries = append(m.entries, entry{kind: entryTool, title: cmp.Or(name, "tool")})
			idx = len(m.entries) - 1
		}
		e := &m.entries[idx]
		e.title = cmp.Or(name, e.title)
		e.running = false
		e.finishedAt = time.Now()
		e.isError = isErr
		e.expanded = e.expanded || m.prefs.ExpandToolOutput
		e.text = content
		if e.detail == "" {
			e.detail = summarizeToolResult(content)
		}
		e.meta = formatDurationMS(int(duration))
		e.durationMS = duration
		e.invalidate()
		delete(m.toolEntries, callID)
		if len(m.toolEntries) == 0 {
			m.toolBatchID = ""
		}
		m.phase = "Thinking"
		m.phaseDetail = ""
		m.refreshViewport(false)
	case protocol.EventUsage:
		isSubagent := protocol.PayloadSubagentID(ev.Payload) != ""
		if in, ok := protocol.PayloadInt(ev.Payload, "input_tokens"); ok {
			m.usage.InputTokens += in
			if !isSubagent {
				m.contextTokens = in
			}
		}
		if out, ok := protocol.PayloadInt(ev.Payload, "output_tokens"); ok {
			m.usage.OutputTokens += out
		}
		if cacheRead, ok := protocol.PayloadInt(ev.Payload, "cache_read_tokens"); ok {
			m.usage.CacheReadTokens += cacheRead
		}
		if cacheWrite, ok := protocol.PayloadInt(ev.Payload, "cache_write_tokens"); ok {
			m.usage.CacheWriteTokens += cacheWrite
		}
		if reasoning, ok := protocol.PayloadInt(ev.Payload, "reasoning_tokens"); ok {
			m.usage.ReasoningTokens += reasoning
		}
		if cost, ok := ev.Payload["cost_usd"].(float64); ok {
			m.usage.CostUSD += cost
		}
	case protocol.EventError:
		m.flushThinking()
		m.flushStream()
		m.phase = "Error"
		m.phaseDetail = ""
		if msg, ok := ev.Payload["error"].(string); ok {
			m.appendError(msg)
		}
	case protocol.EventNotice:
		m.agentBadgesAt = time.Time{}
		if text, ok := ev.Payload["message"].(string); ok && text != "" {
			m.appendNotice(text)
		}
	case protocol.EventCompaction:
		count, _ := protocol.PayloadInt(ev.Payload, "messages")
		return tea.Batch(m.showToast(fmt.Sprintf("Conversation compacted (%d messages summarized)", count), false), waitEvent(m.ctx, m.evCh))
	case protocol.EventPlanUpdated:
		if protocol.PayloadSubagentID(ev.Payload) == "" {
			if items, ok := ev.Payload["items"].([]protocol.PlanItem); ok {
				m.handlePlanUpdate(items)
			}
		}
	case protocol.EventSteerInjected:
		m.flushThinking()
		m.flushStream()
		m.syncQueued()
		text, _ := ev.Payload["text"].(string)
		id, _ := ev.Payload["id"].(string)
		if text != "" {
			m.addUserMessageWithID(text, id)
		}
	case protocol.EventQueueUpdate:
		m.syncQueued()
	}
	return waitEvent(m.ctx, m.evCh)
}

func (m *model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	now := m.keyTime()
	if m.nativePasteOn {
		if key == "ctrl+j" && m.nativePaste.skipLF {
			m.nativePaste.skipLF = false
			return m, nil
		}
		if key != "enter" {
			m.nativePaste.skipLF = false
		}
		if msg.Text != "" && key != "enter" {
			m.nativePaste.lastTextAt = now
		}
	}
	if key != "ctrl+c" {
		m.quitArmedAt = time.Time{}
	}
	if m.editingQueueID != "" {
		switch key {
		case "esc", "ctrl+c":
			m.cancelQueueEdit()
			return m, nil
		case "enter":
			if m.nativePasteOn && m.pastedEnter(now) {
				m.nativePaste.skipLF = true
				m.input.InsertString("\n")
				return m, nil
			}
			return m, m.saveQueueEdit()
		}
	}

	if m.shellCancel != nil {
		if key == "ctrl+c" || key == "esc" {
			m.shellCancel()
		}
		return m, nil
	}
	if m.asyncOp != "" && (key == "ctrl+c" || key == "esc") {
		return m, m.cancelAsync()
	}
	if m.pendingApproval != nil && key != "ctrl+c" {
		if m.approvalFeedbacking {
			switch key {
			case "esc":
				m.approvalFeedbacking = false
				m.input.SetValue("")
				m.input.Placeholder = defaultInputPlaceholder
				m.layout()
				return m, nil
			case "enter":
				reason := cmp.Or(strings.TrimSpace(m.input.Value()), "denied in TUI")
				m.input.SetValue("")
				m.input.Placeholder = defaultInputPlaceholder
				m.approvalFeedbacking = false
				m.approvalScroll = 0
				m.approvalFullscreen = false
				m.pendingApproval.reply <- protocol.ApprovalDecision{Approved: false, Reason: reason}
				m.pendingApproval = nil
				m.nextPrompt()
				m.layout()
				m.appendNotice("Denied tool execution: " + reason)
				return m, nil
			}
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.layout()
			return m, cmd
		}
		switch strings.ToLower(key) {
		case "y":
			m.approvalScroll = 0
			m.approvalFullscreen = false
			m.pendingApproval.reply <- protocol.ApprovalDecision{Approved: true}
			m.pendingApproval = nil
			m.nextPrompt()
			m.layout()
			m.appendNotice("Approved tool execution")
		case "a":
			req := m.pendingApproval.req
			if !canSessionGrantCoverApproval(req.Provenance.Stage) {
				m.approvalScroll = 0
				m.approvalFullscreen = false
				m.pendingApproval.reply <- protocol.ApprovalDecision{Approved: true}
				m.pendingApproval = nil
				m.nextPrompt()
				m.layout()
				m.appendNotice("Approved once (sensitive/ask rules cannot be persisted for the session)")
				return m, nil
			}
			m.approvalScroll = 0
			m.approvalFullscreen = false
			m.pendingApproval.reply <- protocol.ApprovalDecision{Approved: true, AlwaysAllow: true}
			m.pendingApproval = nil
			drained := m.grantAndDrainQueuedApprovals(req)
			m.nextPrompt()
			m.layout()
			notice := approvalAlwaysNotice(req)
			if drained > 0 {
				notice += fmt.Sprintf(" (+%d queued approved)", drained)
			}
			m.appendNotice(notice)
		case "n", "esc":
			m.approvalScroll = 0
			m.approvalFullscreen = false
			m.pendingApproval.reply <- protocol.ApprovalDecision{Approved: false, Reason: "denied in TUI"}
			m.pendingApproval = nil
			m.nextPrompt()
			m.layout()
			m.appendNotice("Denied tool execution")
		case "f":
			m.approvalFeedbacking = true
			m.input.SetValue("")
			m.input.Placeholder = "Reason for denying · Enter send · Esc back"
			m.layout()
		case "up", "k":
			m.approvalScroll = max(0, m.approvalScroll-1)
		case "down", "j":
			m.approvalScroll++
		case "pgup":
			m.approvalScroll = max(0, m.approvalScroll-10)
		case "pgdown":
			m.approvalScroll += 10
		case "v":
			m.approvalFullscreen = !m.approvalFullscreen
			m.layout()
		}
		return m, nil
	}
	if m.askUI != nil {
		return m.handleAskKey(msg)
	}

	switch key {
	case "ctrl+c":
		if m.busy {
			m.rt.StopGoal(m.sessionID)
			m.rt.CancelTurn(m.ctx, m.sessionID, "")
			return m, m.showToast("Cancelled active turn", true)
		}
		if m.pendingApproval != nil {
			m.approvalScroll = 0
			m.approvalFeedbacking = false
			m.approvalFullscreen = false
			m.input.Placeholder = defaultInputPlaceholder
			m.pendingApproval.reply <- protocol.ApprovalDecision{Approved: false, Reason: "denied in TUI"}
			m.pendingApproval = nil
			m.nextPrompt()
			m.layout()
			m.appendNotice("Denied tool execution")
			return m, nil
		}
		cleared := false
		if strings.TrimSpace(m.input.Value()) != "" || len(m.draftImages) > 0 {
			m.input.SetValue("")
			m.resetDraftImages()
			m.historyIdx = len(m.history)
			m.updateAutocomplete()
			cleared = true
		}
		if !m.quitArmedAt.IsZero() && time.Since(m.quitArmedAt) <= toastDuration {
			return m, tea.Quit
		}
		m.quitArmedAt = time.Now()
		msg := "Press Ctrl+C again to quit"
		if cleared {
			msg = "Input cleared · Ctrl+C again to quit"
		}
		return m, m.showToast(msg, true)
	case "esc":
		if m.busy {
			m.rt.StopGoal(m.sessionID)
			m.rt.CancelTurn(m.ctx, m.sessionID, "")
			return m, m.showToast("Cancelled active turn", true)
		}
		if _, items := m.menuItems(); len(items) > 0 {
			m.autoClosed = true
			m.layout()
			return m, nil
		}
		if m.selection != nil {
			m.selection = nil
			return m, nil
		}
	case "backspace":
		if m.input.Value() == "" && m.popLastDraftImage() {
			m.layout()
			m.refreshViewport(false)
			return m, nil
		}
	case "ctrl+v":
		if goruntime.GOOS != "windows" {
			return m, m.pasteImage()
		}
	case "alt+v":
		return m, m.pasteImage()
	case "ctrl+r":
		m.openHistorySearch()
		return m, nil
	case "ctrl+g":
		return m, m.openExternalEditor()
	case "ctrl+o":
		return m, m.toggleLatestCollapse()
	case "ctrl+t":
		if m.rt != nil {
			m.rt.Config.ShowThoughts = !m.rt.Config.ShowThoughts
			m.refreshViewport(false)
			if m.rt.Config.ShowThoughts {
				return m, m.showToast("Showing thinking blocks", false)
			}
			return m, m.showToast("Hiding thinking blocks", false)
		}
		return m, nil
	case "shift+tab":
		if !m.busy && m.asyncOp == "" && m.rt != nil {
			return m, m.cyclePermissionMode()
		}
		return m, nil
	case "pgup":
		m.vp.PageUp()
		return m, nil
	case "pgdown":
		m.vp.PageDown()
		return m, nil
	case "home":
		m.vp.GotoTop()
		return m, nil
	case "end":
		m.vp.GotoBottom()
		return m, nil
	case "up":
		if _, items := m.menuItems(); len(items) > 0 {
			m.autoIndex = (m.autoIndex - 1 + len(items)) % len(items)
			return m, nil
		}
		if m.input.Line() == 0 {
			if m.historyIdx > 0 && (m.historyIdx < len(m.history) || m.input.Value() == "") {
				m.historyPrev()
				return m, nil
			}
			if m.input.Value() == "" && len(m.history) > 0 {
				m.historyIdx = len(m.history)
				m.historyPrev()
				return m, nil
			}
		}
	case "ctrl+p":
		m.historyPrev()
		return m, nil
	case "down":
		if _, items := m.menuItems(); len(items) > 0 {
			m.autoIndex = (m.autoIndex + 1) % len(items)
			return m, nil
		}
		if m.input.Line() >= m.input.LineCount()-1 && m.historyIdx < len(m.history) {
			m.historyNext()
			return m, nil
		}
	case "ctrl+n":
		m.historyNext()
		return m, nil
	case "tab":
		if kind, items := m.menuItems(); len(items) > 0 {
			m.autoIndex = min(max(m.autoIndex, 0), len(items)-1)
			if kind == menuSlash {
				value := "/" + items[m.autoIndex].value + " "
				m.input.SetValue(value)
				m.updateAutocomplete()
			} else {
				m.completeFile(items[m.autoIndex])
			}
			return m, nil
		}
		if m.busy && (strings.TrimSpace(m.input.Value()) != "" || len(m.draftImages) > 0) {
			return m, m.enqueueFollowUpFromInput()
		}
	case "enter":
		if m.nativePasteOn && m.pastedEnter(now) {
			m.nativePaste.skipLF = true
			m.input.InsertString("\n")
			m.historyIdx = len(m.history)
			m.updateAutocomplete()
			m.layout()
			return m, nil
		}
		m.nativePaste.skipLF = false
		// Trailing backslash continuation (`\` + Enter inserts a newline, matching niya).
		if curLines := strings.Split(m.input.Value(), "\n"); m.input.Line() >= 0 && m.input.Line() < len(curLines) {
			lineRunes := []rune(curLines[m.input.Line()])
			if m.input.Column() == len(lineRunes) && len(lineRunes) > 0 && lineRunes[len(lineRunes)-1] == '\\' {
				m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
				m.input.InsertString("\n")
				m.updateAutocomplete()
				return m, nil
			}
		}
		if kind, items := m.menuItems(); len(items) > 0 {
			m.autoIndex = min(max(m.autoIndex, 0), len(items)-1)
			selected := items[m.autoIndex]
			if kind == menuFile {
				m.completeFile(selected)
				return m, nil
			}
			trimmed := strings.TrimSpace(m.input.Value())
			if !strings.EqualFold(trimmed, "/"+selected.value) {
				m.input.SetValue("/" + selected.value + " ")
				m.updateAutocomplete()
				return m, nil
			}
		}
		if m.asyncOp != "" {
			return m, m.showToast("Wait for "+m.asyncOp+" to finish · Esc cancels", true)
		}
		text := strings.TrimSpace(m.input.Value())
		images := slices.Clone(m.draftImages)
		m.input.SetValue("")
		m.historyIdx = len(m.history)
		m.updateAutocomplete()
		if text == "" && len(images) == 0 {
			return m, nil
		}
		if m.busy {
			if isSlashCommandInput(text) {
				switch strings.ToLower(strings.Fields(text)[0]) {
				case "/context", "/help", "/init", "/mode", "/status", "/goal":
					m.handleSlash(text)
					cmd := m.nextCmd
					m.nextCmd = nil
					return m, cmd
				}
			}
			if !strings.Contains(text, "\n") && (text == "/agents" || strings.HasPrefix(text, "/agents ")) {
				m.cmdAgents(strings.TrimSpace(strings.TrimPrefix(text, "/agents")))
				cmd := m.nextCmd
				m.nextCmd = nil
				return m, cmd
			}
			if !strings.Contains(text, "\n") && strings.HasPrefix(text, "/queue ") {
				qText := strings.TrimSpace(strings.TrimPrefix(text, "/queue"))
				if qText != "" || len(images) > 0 {
					m.queueFollowUp(qText, images)
				}
				cmd := m.nextCmd
				m.nextCmd = nil
				return m, cmd
			}
			if len(images) > 0 {
				m.queueFollowUp(text, images)
				cmd := m.nextCmd
				m.nextCmd = nil
				return m, cmd
			}
			if text != "" {
				decision, err := m.rt.SubmitInput(m.ctx, runtime.SubmitInput{
					SessionID: m.sessionID,
					Text:      text,
					Mode:      runtime.SubmitStartOrSteer,
				})
				if err != nil {
					return m, m.showToast("Steer rejected: "+cmp.Or(decision.Reason, err.Error()), true)
				}
				m.rememberInput(text)
				if decision.Outcome == "started" {
					m.rt.FinishTurn(m.sessionID, decision.TurnID)
					m.queueFollowUp(text, nil)
					cmd := m.nextCmd
					m.nextCmd = nil
					return m, cmd
				}
				m.syncQueued()
				return m, nil
			}
			return m, nil
		}
		if text == "" && len(images) > 0 {
			m.resetDraftImages()
			m.layout()
			m.addUserMessage(formatImageBadges(len(images)))
			return m, m.startTurnWithOptions("", turnOptions{Images: images, ExpandMentions: true})
		}
		singleLine := !strings.Contains(text, "\n")
		if singleLine && strings.HasPrefix(text, "!") {
			if m.inPlanMode() {
				m.appendError("Plan mode is read-only; run /plan off before using !shell")
				return m, nil
			}
			return m, m.runShellEscape(strings.TrimSpace(text[1:]))
		}
		if isSlashCommandInput(text) {
			m.rememberInput(text)
			quit := m.handleSlash(text)
			if quit {
				return m, tea.Quit
			}
			if m.nextCmd != nil {
				cmd := m.nextCmd
				m.nextCmd = nil
				return m, cmd
			}
			if m.busy || m.shellCancel != nil || m.asyncOp != "" {
				return m, m.tick()
			}
			return m, nil
		}
		m.rememberInput(text)
		m.resetDraftImages()
		m.layout()
		displayText := text
		if len(images) > 0 && !imageChipRe.MatchString(displayText) {
			displayText += " " + formatImageBadges(len(images))
		}
		m.addUserMessage(displayText)
		turn := m.startTurnWithOptions(text, turnOptions{Images: images, ExpandMentions: true})
		if len(images) > 0 {
			return m, tea.Batch(m.showToast(fmt.Sprintf("%d image(s) attached", len(images)), false), turn)
		}
		return m, turn
	}

	before := m.input.Value()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != before {
		m.historyIdx = len(m.history)
	}
	m.updateAutocomplete()
	return m, cmd
}

func (m *model) rememberInput(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if n := len(m.history); n == 0 || m.history[n-1] != text {
		m.history = append(m.history, text)
		if len(m.history) > historyMaxEntries {
			m.history = m.history[len(m.history)-historyMaxEntries:]
		}
		if !m.prefs.HistoryDisabled && m.historyPath != "" {
			saveHistoryEntry(m.historyPath, text)
			trimHistoryFile(m.historyPath)
		}
	}
	m.historyIdx = len(m.history)
	m.historyDraft = ""
}

func (m *model) historyPrev() {
	if len(m.history) == 0 {
		return
	}
	if m.historyIdx == len(m.history) {
		m.historyDraft = m.input.Value()
	}
	if m.historyIdx > 0 {
		m.historyIdx--
	}
	value := m.history[m.historyIdx]
	m.input.SetValue(value)
	m.updateAutocomplete()
}

func (m *model) historyNext() {
	if len(m.history) == 0 || m.historyIdx >= len(m.history) {
		return
	}
	m.historyIdx++
	if m.historyIdx == len(m.history) {
		m.input.SetValue(m.historyDraft)
		m.updateAutocomplete()
		return
	}
	value := m.history[m.historyIdx]
	m.input.SetValue(value)
	m.updateAutocomplete()
}

func canCollapse(e *entry) bool {
	if e.running || strings.TrimSpace(e.text) == "" {
		return false
	}
	return e.kind == entryThinking || e.kind == entryTool
}

func (m *model) toggleLatestCollapse() tea.Cmd {
	m.selection = nil
	// Prefer toggling the most recent rendered target (turn roll-up, group, or entry).
	latestLine := -1
	var latestTarget clickTarget
	for line, tgt := range m.lineTargets {
		if line > latestLine {
			latestLine = line
			latestTarget = tgt
		}
	}
	if latestLine >= 0 && m.applyClickTarget(latestTarget) {
		return nil
	}
	for i := len(m.entries) - 1; i >= 0; i-- {
		e := &m.entries[i]
		if isGroupableTool(e) {
			start, end := toolGroupRun(m.entries, i)
			if !toolGroupCollapsible(m.entries[start:end]) {
				i = start
				continue
			}
			expand := !toolGroupExpanded(m.entries[start:end])
			for k := start; k < end; k++ {
				m.entries[k].expanded = expand
				m.entries[k].invalidate()
			}
			m.refreshViewport(false)
			return nil
		}
		if canCollapse(e) {
			e.expanded = !e.expanded
			e.invalidate()
			m.refreshViewport(false)
			return nil
		}
	}
	return m.showToast("Nothing to expand yet", true)
}

func (m *model) applyClickTarget(tgt clickTarget) bool {
	switch tgt.kind {
	case clickTurn:
		if m.expandedTurns == nil {
			m.expandedTurns = map[string]bool{}
		}
		if m.expandedTurns[tgt.turnKey] {
			delete(m.expandedTurns, tgt.turnKey)
		} else {
			m.expandedTurns[tgt.turnKey] = true
		}
		m.refreshViewport(false)
		return true
	case clickGroup:
		if tgt.start < 0 || tgt.end > len(m.entries) || tgt.start >= tgt.end {
			return false
		}
		expand := !toolGroupExpanded(m.entries[tgt.start:tgt.end])
		for k := tgt.start; k < tgt.end; k++ {
			m.entries[k].expanded = expand
			m.entries[k].invalidate()
		}
		m.refreshViewport(false)
		return true
	case clickEntry:
		if tgt.start < 0 || tgt.start >= len(m.entries) {
			return false
		}
		m.entries[tgt.start].expanded = !m.entries[tgt.start].expanded
		m.entries[tgt.start].invalidate()
		m.refreshViewport(false)
		return true
	default:
		return false
	}
}

func (m *model) handleTranscriptClick(line int) bool {
	tgt, ok := m.lineTargets[line]
	if !ok {
		return false
	}
	return m.applyClickTarget(tgt)
}

func (m *model) setCollapseAll(expanded bool) {
	m.selection = nil
	if expanded {
		if m.expandedTurns == nil {
			m.expandedTurns = map[string]bool{}
		}
		for _, key := range collectHeavyTurnKeys(m.entries, m.contentWidth(), m.rt.Config.ShowThoughts) {
			m.expandedTurns[key] = true
		}
	} else {
		clear(m.expandedTurns)
	}
	for i := range m.entries {
		e := &m.entries[i]
		if e.kind == entryThinking || e.kind == entryTool {
			e.expanded = expanded
			e.invalidate()
		}
	}
	m.refreshViewport(false)
}

// ---------------------------------------------------------------------------
// Turns

func (m *model) flushThinking() {
	if m.thinkBuf.Len() == 0 {
		return
	}
	text := m.thinkBuf.String()
	m.thinkBuf.Reset()
	meta := ""
	if !m.thoughtStarted.IsZero() {
		meta = formatDuration(time.Since(m.thoughtStarted))
	}
	m.thoughtStarted = time.Time{}
	m.thoughtEntry = len(m.entries)
	m.entries = append(m.entries, entry{kind: entryThinking, text: text, meta: meta})
}

func (m *model) flushStream() {
	if m.streamBuf.Len() == 0 {
		return
	}
	text := m.streamBuf.String()
	m.streamBuf.Reset()
	m.streamPending = false
	m.entries = append(m.entries, entry{kind: entryAssistant, text: text})
	m.refreshViewport(false)
}

type turnOptions struct {
	ReadOnly       bool
	ExpandMentions bool
	ApprovalMode   string
	SystemExtra    string
	Images         []protocol.ImageAttachment
}

func (m *model) startTurn(prompt string) tea.Cmd {
	return m.startTurnWithOptions(prompt, turnOptions{ExpandMentions: true})
}

func (m *model) startTurnWithOptions(prompt string, opts turnOptions) tea.Cmd {
	decision, subErr := m.rt.SubmitInput(m.ctx, runtime.SubmitInput{
		SessionID: m.sessionID,
		Text:      prompt,
		Images:    opts.Images,
		Mode:      runtime.SubmitStartOrReject,
	})
	if subErr != nil {
		m.busy = false
		m.phase = ""
		m.appendError("Cannot start turn: " + cmp.Or(decision.Reason, subErr.Error()))
		return nil
	}
	turnID := decision.TurnID
	m.busy = true
	m.phase = "Thinking"
	m.phaseDetail = ""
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
	go func() {
		turnCtx, cancel := context.WithCancel(m.ctx)
		defer cancel()
		m.rt.AttachTurnCancel(sessionID, turnID, cancel)
		released := false
		release := func() {
			if !released {
				released = true
				m.rt.FinishTurn(sessionID, turnID)
			}
		}
		defer release()
		approvalHook := protocol.ApprovalHookFunc(func(ctx context.Context, req protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
			ch := make(chan protocol.ApprovalDecision, 1)
			post(approvalPromptMsg{req: req, reply: ch})
			select {
			case <-ctx.Done():
				return protocol.ApprovalDecision{Approved: false}, ctx.Err()
			case dec := <-ch:
				return dec, nil
			}
		})
		askHook := protocol.AskHookFunc(func(ctx context.Context, req protocol.AskRequest) (protocol.AskResponse, error) {
			ch := make(chan protocol.AskResponse, 1)
			post(askPromptMsg{req: req, reply: ch})
			select {
			case <-ctx.Done():
				return protocol.AskResponse{}, ctx.Err()
			case ans := <-ch:
				return ans, nil
			}
		})
		trace, err := m.rt.RunTurn(turnCtx, runtime.TurnInput{
			SessionID:      sessionID,
			TurnID:         turnID,
			Prompt:         prompt,
			Images:         opts.Images,
			ReadOnly:       opts.ReadOnly,
			ExpandMentions: opts.ExpandMentions,
			AllowedTools:   allowedTools,
			ApprovalMode:   opts.ApprovalMode,
			SystemExtra:    opts.SystemExtra,
			ApprovalHook:   approvalHook,
			AskHook:        askHook,
		}, func(ev protocol.Event) {
			post(eventMsg(ev))
		})
		release()
		post(turnDoneMsg{trace: trace, err: err})
	}()
	return m.tick()
}

func (m *model) clearForegroundPrompts() {
	m.pendingAsk = nil
	m.askUI = nil
	if m.pendingApproval != nil && !m.pendingApproval.detached {
		m.pendingApproval = nil
		m.approvalScroll = 0
		m.approvalFeedbacking = false
		m.approvalFullscreen = false
	}
	if len(m.queue) > 0 {
		kept := m.queue[:0]
		for _, item := range m.queue {
			if ap, ok := item.(approvalPromptMsg); ok && ap.detached {
				kept = append(kept, item)
			}
		}
		m.queue = kept
	}
	if m.pendingApproval == nil {
		m.input.Placeholder = defaultInputPlaceholder
		m.nextPrompt()
	}
}

func (m *model) nextPrompt() {
	if m.pendingApproval != nil || m.pendingAsk != nil || len(m.queue) == 0 {
		return
	}
	switch v := m.queue[0].(type) {
	case approvalPromptMsg:
		m.pendingApproval = &v
		m.approvalScroll = 0
		m.approvalFeedbacking = false
		m.approvalFullscreen = false
	case askPromptMsg:
		m.pendingAsk = &v
		m.askUI = newAskUIState(v)
		if m.askUI.otherMode {
			m.input.Placeholder = "Answer: " + m.askUI.current().Question
		}
	}
	m.queue = m.queue[1:]
}

func (m *model) showLiveOutput(idx int, text string) {
	e := &m.entries[idx]
	e.text += sanitizeOutput(text)
	if len(e.text) > 8192 {
		e.text = strings.ToValidUTF8(e.text[len(e.text)-8192:], "")
	}
	e.invalidate()
	m.refreshViewport(false)
}

func (m *model) runShellEscape(command string) tea.Cmd {
	if _, ok := m.rt.Registry.Get("run_command"); !ok {
		return m.showToast("Shell disabled", true)
	}
	m.entries = append(m.entries, entry{kind: entryTool, title: "shell", detail: command, running: true})
	idx := len(m.entries) - 1
	started := time.Now()
	m.turnStarted = started
	m.refreshViewport(false)
	if m.shellCancel != nil {
		m.shellCancel()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.shellCancel = cancel
	sid := m.sessionID
	go func() {
		defer cancel()
		var streamMu sync.Mutex
		streams := map[string]*security.Stream{"stdout": m.rt.Redactor.Stream(), "stderr": m.rt.Redactor.Stream()}
		send := func(text string) {
			if text != "" {
				select {
				case m.evCh <- shellDelta{idx, text}:
				case <-ctx.Done():
				}
			}
		}
		runCtx := tools.WithOutput(ctx, func(name, text string) {
			streamMu.Lock()
			st := streams[name]
			if st == nil {
				st = m.rt.Redactor.Stream()
				streams[name] = st
			}
			out := st.Push(text)
			streamMu.Unlock()
			send(out)
		})
		out, err := m.rt.RunUserShell(runCtx, sid, command)
		streamMu.Lock()
		flushed := make([]string, 0, len(streams))
		for _, stream := range streams {
			flushed = append(flushed, stream.Flush())
		}
		streamMu.Unlock()
		for _, text := range flushed {
			send(text)
		}
		select {
		case m.evCh <- shellDone{output: out, err: err, idx: idx, dur: time.Since(started)}:
		case <-m.ctx.Done():
		}
	}()
	return m.tick()
}

func (m *model) cyclePermissionMode() tea.Cmd {
	if m.inPlanMode() {
		return m.showToast("Plan mode is read-only; run /plan off first", true)
	}
	order := config.ApprovalModeNames()
	cur := m.rt.Policy.SessionMode(m.sessionID)
	nextIdx := 0
	for i, name := range order {
		if name == cur {
			nextIdx = (i + 1) % len(order)
			break
		}
	}
	mode, err := m.rt.SetSessionMode(m.ctx, m.sessionID, order[nextIdx])
	if err != nil {
		return m.showToast("Invalid mode: "+err.Error(), true)
	}
	if mode == "plan" {
		m.trackPlanMode(cur)
	}
	return m.showToast("Mode set to "+mode, false)
}

const maxVisibleQueued = 5

func normalizePastedText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func (m *model) queueFollowUp(text string, images []protocol.ImageAttachment) {
	if m.rt == nil {
		return
	}
	if _, err := m.rt.QueueFollowUp(m.ctx, m.sessionID, text, images); err != nil {
		m.appendError("Queue follow-up failed: " + err.Error())
		return
	}
	m.rememberInput(text)
	m.resetDraftImages()
	m.syncQueued()
	m.layout()
}

func (m *model) enqueueFollowUpFromInput() tea.Cmd {
	text := strings.TrimSpace(m.input.Value())
	images := m.draftImages
	if text == "" && len(images) == 0 {
		return nil
	}
	m.input.SetValue("")
	m.historyIdx = len(m.history)
	m.updateAutocomplete()
	m.queueFollowUp(text, images)
	cmd := m.nextCmd
	m.nextCmd = nil
	return cmd
}

func (m *model) syncQueued() {
	prevHeight := m.queuedMessageHeight()
	if m.rt == nil {
		m.queuedItems = nil
	} else if steering, followUps, err := m.rt.ListQueue(m.ctx, m.sessionID); err == nil {
		items := make([]protocol.QueuedPrompt, 0, len(steering)+len(followUps))
		items = append(items, steering...)
		items = append(items, followUps...)
		m.queuedItems = items
	}
	if m.queuedMessageHeight() != prevHeight {
		atBottom := m.vp.AtBottom()
		m.layout()
		if atBottom {
			m.vp.GotoBottom()
		}
	}
}

func (m *model) popNextQueuedTurn() (protocol.QueuedPrompt, bool) {
	if m.rt == nil {
		return protocol.QueuedPrompt{}, false
	}
	if steering, _, err := m.rt.ListQueue(m.ctx, m.sessionID); err == nil && len(steering) > 0 {
		if removed, rErr := m.rt.RemoveQueued(m.ctx, m.sessionID, steering[0].ID); rErr == nil && removed {
			return steering[0], true
		}
	}
	if next, ok, qErr := m.rt.PopFollowUp(m.ctx, m.sessionID); qErr == nil && ok {
		return next, true
	}
	return protocol.QueuedPrompt{}, false
}

func (m *model) queuedMessageHeight() int {
	return min(len(m.queuedItems), maxVisibleQueued)
}

func formatQueuedLine(item protocol.QueuedPrompt, width int) string {
	clean := normalizePastedText(strings.TrimSpace(sanitizeOutput(item.Text)))
	var firstLine string
	extraLines := 0
	if clean != "" {
		lines := strings.Split(clean, "\n")
		for i, line := range lines {
			if trimmed := oneLine(line); trimmed != "" {
				firstLine = trimmed
				extraLines = len(lines) - i - 1
				break
			}
		}
		if firstLine == "" {
			extraLines = max(0, len(lines)-1)
		}
	}
	var suffixParts []string
	if extraLines == 1 {
		suffixParts = append(suffixParts, "(+1 line)")
	} else if extraLines > 1 {
		suffixParts = append(suffixParts, fmt.Sprintf("(+%d lines)", extraLines))
	}
	if len(item.Images) > 0 {
		imgTag := fmt.Sprintf("[%d image(s)]", len(item.Images))
		if firstLine == "" {
			firstLine = imgTag
		} else {
			suffixParts = append(suffixParts, imgTag)
		}
	}
	if firstLine == "" {
		firstLine = "(empty)"
	}
	suffix := ""
	if len(suffixParts) > 0 {
		suffix = " " + strings.Join(suffixParts, " ")
	}
	const prefixWidth = 4 // "  ▸ "
	avail := max(4, width-prefixWidth-lipgloss.Width(suffix))
	preview := truncateCells(firstLine, avail)
	row := "  " + dimStyle.Render("▸ ") + mutedStyle.Render(preview)
	if suffix != "" {
		row += dimStyle.Render(suffix)
	}
	return fitLine(row, width)
}

func (m *model) queuedMessageLines(width int) []string {
	if len(m.queuedItems) == 0 {
		return nil
	}
	limit := len(m.queuedItems)
	overflow := 0
	if limit > maxVisibleQueued {
		limit = maxVisibleQueued - 1
		overflow = len(m.queuedItems) - limit
	}
	out := make([]string, 0, min(len(m.queuedItems), maxVisibleQueued))
	for _, item := range m.queuedItems[:limit] {
		out = append(out, formatQueuedLine(item, width))
	}
	if overflow > 0 {
		more := fmt.Sprintf("+%d more queued (/queue to manage)", overflow)
		out = append(out, fitLine("  "+dimStyle.Render("▸ "+more), width))
	}
	return out
}

func (m *model) refreshGitBranch(force bool) string {
	if m.rt == nil {
		return ""
	}
	if !force && !m.gitBranchAt.IsZero() && time.Since(m.gitBranchAt) < 5*time.Second {
		return m.gitBranch
	}
	m.gitBranch = detectGitBranch(m.rt.Config.Workspace)
	m.gitBranchAt = time.Now()
	return m.gitBranch
}

func (m *model) openModelPicker() {
	type modelChoice struct {
		provider string
		model    string
	}
	curProv, curModel := m.rt.SessionModel(m.sessionID)
	seen := map[string]bool{}
	var items []pickerItem
	add := func(prov, mod, desc string) {
		key := prov + "/" + mod
		if prov == "" || mod == "" || seen[key] {
			return
		}
		seen[key] = true
		label := key
		if prov == curProv && mod == curModel {
			label += " (active)"
		}
		items = append(items, pickerItem{label: label, desc: desc, value: modelChoice{provider: prov, model: mod}})
	}
	profiles := m.rt.Profiles()
	for _, name := range slices.Sorted(maps.Keys(profiles)) {
		prof := profiles[name]
		add(name, prof.Model, "configured profile")
		if info, ok := config.ProviderInfo(providerKind(m.rt, name)); ok {
			for _, mod := range info.Models {
				add(name, mod, info.DisplayName)
			}
		}
	}
	if len(items) == 0 {
		return
	}
	m.openPicker("Select model", items, func(item pickerItem) tea.Cmd {
		choice, _ := item.value.(modelChoice)
		if err := m.rt.SwitchSessionModel(m.sessionID, choice.provider, choice.model); err != nil {
			m.appendError(err.Error())
			return nil
		}
		m.refreshBanner()
		return m.showToast("Switched to "+choice.provider+" / "+choice.model, false)
	})
}

func (m *model) openThinkingPicker(levels []string, current string) {
	items := make([]pickerItem, 0, len(levels))
	for _, lvl := range levels {
		label := lvl
		if lvl == current {
			label += " (active)"
		}
		items = append(items, pickerItem{label: label, value: lvl})
	}
	m.openPicker("Thinking level", items, func(item pickerItem) tea.Cmd {
		lvl, _ := item.value.(string)
		level, err := m.rt.SetThinkingLevel(m.sessionID, lvl)
		if err != nil {
			m.appendError(err.Error())
			return nil
		}
		m.refreshBanner()
		return m.showToast("Thinking level set to "+level, false)
	})
}

func formatDuration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func formatDurationMS(ms int) string {
	if ms <= 0 {
		return ""
	}
	return formatDuration(time.Duration(ms) * time.Millisecond)
}

func summarizeToolArgs(name string, args map[string]any) string {
	str := func(keys ...string) string {
		for _, key := range keys {
			if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
				return truncateCells(oneLine(sanitizeOutput(v)), 90)
			}
		}
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read_file", "write_file", "edit_file", "delete_file", "read", "write", "edit":
		if v := str("path", "file_path"); v != "" {
			return v
		}
	case "move_file":
		src, dst := str("source", "from"), str("destination", "to")
		if src != "" || dst != "" {
			return strings.TrimSpace(src + " → " + dst)
		}
	case "list_dir", "list_directory":
		if v := str("path"); v != "" {
			return v
		}
		return "."
	case "grep":
		if pat := str("pattern"); pat != "" {
			if where := str("path", "glob"); where != "" {
				return truncateCells(pat+" in "+where, 90)
			}
			return pat
		}
	case "glob":
		if pat := str("pattern"); pat != "" {
			if where := str("path"); where != "" {
				return truncateCells(pat+" in "+where, 90)
			}
			return pat
		}
	case "run_command":
		if v := str("command"); v != "" {
			return v
		}
	case "write_stdin":
		if v := str("text"); v != "" {
			return truncateCells(strings.TrimSpace(v), 90)
		}
	case "bash_output", "kill_shell":
		if v := str("job_id", "id"); v != "" {
			return v
		}
	case "apply_patch":
		if patch, ok := args["patch"].(string); ok {
			switch paths := patchTargets(patch); len(paths) {
			case 0:
			case 1:
				return paths[0]
			default:
				return fmt.Sprintf("%d files", len(paths))
			}
		}
	case "browser":
		action := str("action")
		target := str("url", "selector", "ref", "text", "path")
		if action != "" && target != "" {
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
				target = shortenWebURL(target)
			}
			return truncateCells(action+" "+target, 90)
		}
		if action != "" {
			return action
		}
	case "spawn_agent", "task":
		profile := str("profile", "role", "agent_profile")
		desc := str("title", "description", "task")
		if profile != "" && desc != "" {
			return truncateCells(profile+" ("+desc+")", 90)
		}
		if desc != "" {
			return desc
		}
		if profile != "" {
			return profile
		}
	case "wait_agent", "send_agent", "cancel_agent", "agent_changes", "merge_agent", "answer_agent":
		if id := str("agent_id", "id"); id != "" {
			return "#" + shortID(id)
		}
	case "load_skill", "use_skill":
		if v := str("name", "skill"); v != "" {
			return v
		}
	case "memory":
		action := str("action")
		scope := str("scope")
		text := str("text", "id")
		prefix := action
		if prefix != "" && scope != "" {
			prefix = action + "(" + scope + ")"
		}
		if prefix != "" && text != "" {
			return truncateCells(prefix+": "+text, 90)
		}
		if prefix != "" {
			return prefix
		}
	case "git_commit":
		if v := str("message"); v != "" {
			return v
		}
	}
	for _, key := range []string{"command", "path", "file_path", "pattern", "query", "url", "task", "description"} {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			return truncateCells(oneLine(sanitizeOutput(v)), 90)
		}
	}
	if len(args) == 0 {
		return ""
	}
	return truncateCells(oneLine(sanitizeOutput(protocol.MarshalJSONString(args))), 90)
}

func patchTargets(patch string) []string {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		p = strings.TrimPrefix(p, "a/")
		p = strings.TrimPrefix(p, "b/")
		if p == "" || p == "/dev/null" || seen[p] {
			return
		}
		seen[p] = true
		paths = append(paths, p)
	}
	for _, line := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "+++ "):
			add(strings.TrimPrefix(line, "+++ "))
		case strings.HasPrefix(line, "--- "):
			add(strings.TrimPrefix(line, "--- "))
		}
	}
	return paths
}

func summarizeToolResult(content string) string {
	for _, line := range strings.Split(sanitizeOutput(content), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return truncateCells(oneLine(line), 110)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Slash commands

func (m *model) handleSlash(line string) (quit bool) {
	fields := strings.Fields(line)
	cmd := strings.ToLower(fields[0])
	arg := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))

	switch cmd {
	case "/quit", "/exit":
		return true
	case "/clear":
		m.entries = nil
		m.selection = nil
		m.expandedTurns = nil
		m.lineTargets = nil
		m.thoughtEntry = -1
		if m.plan != nil {
			m.plan.items = nil
			m.plan.entry = -1
		}
		m.layout()
		m.refreshViewport(true)
	case "/help":
		m.appendEntry(entry{kind: entryRaw, lines: helpLines(m.contentWidth(), arg, m.availableCommands())})
	case "/context":
		m.cmdContext()
	case "/init":
		m.cmdInit(arg)
	case "/status":
		m.cmdStatus()
	case "/session":
		m.cmdSession()
	case "/name":
		m.cmdName(arg)
	case "/new":
		m.cmdNew()
	case "/resume":
		m.cmdResume(arg)
	case "/changes":
		m.cmdChanges(arg)
	case "/rewind":
		m.cmdRewind(arg)
	case "/undo":
		m.cmdUndo()
	case "/redo":
		m.cmdRedo()
	case "/btw":
		m.cmdBtw(arg)
	case "/diff":
		m.cmdDiff(arg)
	case "/copy":
		m.cmdCopy(arg)
	case "/tools":
		m.cmdTools(arg)
	case "/trust":
		m.cmdTrust(arg)
	case "/logout":
		m.cmdLogout(arg)
	case "/plan":
		m.cmdPlan(arg)
	case "/goal":
		m.cmdGoal(arg)
	case "/review":
		m.cmdReview(arg)
	case "/tasks":
		m.cmdTasks(arg)
	case "/agents":
		m.cmdAgents(arg)
	case "/search":
		m.cmdSearch(arg)
	case "/export":
		m.cmdExport(arg)
	case "/paste":
		m.cmdPaste(arg)
	case "/queue":
		if arg == "" {
			m.openQueuePicker()
		} else if m.busy {
			m.queueFollowUp(arg, m.draftImages)
		} else {
			m.addUserMessage(arg)
			m.nextCmd = m.startTurn(arg)
		}
	case "/transcript":
		m.cmdTranscript()
	case "/settings":
		m.openSettings()
	case "/login":
		if m.busy || m.asyncOp != "" || m.shellCancel != nil || m.pendingApproval != nil || m.pendingAsk != nil {
			m.appendError("Finish or cancel the current operation before logging in")
			return false
		}
		m.selection = nil
		prov, _ := m.rt.SessionModel(m.sessionID)
		m.login = newLoginWizard(m.contentWidth(), prov)
		return false
	case "/thinking":
		if arg == "" {
			prov, model := m.rt.SessionModel(m.sessionID)
			levels := config.ThinkingLevelsFor(providerKind(m.rt, prov), model)
			current := cmp.Or(m.rt.ThinkingLevel(m.sessionID), "default")
			if len(levels) == 0 {
				m.appendNotice(fmt.Sprintf("Thinking level: not adjustable for %s", model))
			} else {
				m.appendNotice(fmt.Sprintf("Thinking level: %s (options: %s)", current, strings.Join(levels, ", ")))
				m.openThinkingPicker(levels, current)
			}
			return false
		}
		level, err := m.rt.SetThinkingLevel(m.sessionID, arg)
		if err != nil {
			m.appendError(err.Error())
			return false
		}
		m.refreshBanner()
		m.nextCmd = m.showToast("Thinking level set to "+level, false)
	case "/model":
		if len(fields) == 1 {
			p, mod := m.rt.SessionModel(m.sessionID)
			m.appendNotice(fmt.Sprintf("Active model: %s / %s", p, mod))
			m.openModelPicker()
		} else if len(fields) == 2 && strings.EqualFold(fields[1], "refresh") {
			if m.busy || m.asyncOp != "" {
				m.appendError("Finish or cancel the current operation before refreshing the model catalog")
				return false
			}
			m.nextCmd = m.startAsync("Refreshing model catalog (models.dev)", func(ctx context.Context) tea.Msg {
				count, err := config.RefreshModelCatalog(ctx, "", nil)
				return asyncCmdDoneMsg{
					op:     "model-refresh",
					notice: fmt.Sprintf("Refreshed model catalog from models.dev (%d models synced)", count),
					err:    err,
				}
			})
		} else if len(fields) == 2 {
			if err := m.rt.SwitchSessionModel(m.sessionID, "", fields[1]); err != nil {
				m.appendError(err.Error())
			} else {
				m.refreshBanner()
				m.nextCmd = m.showToast("Switched model to "+fields[1], false)
			}
		} else {
			if err := m.rt.SwitchSessionModel(m.sessionID, fields[1], fields[2]); err != nil {
				m.appendError(err.Error())
			} else {
				m.refreshBanner()
				m.nextCmd = m.showToast("Switched to "+fields[1]+" / "+fields[2], false)
			}
		}
	case "/mode":
		if arg == "" {
			m.appendNotice("Current mode: " + m.rt.Policy.SessionMode(m.sessionID))
		} else if m.inPlanMode() {
			m.appendError("Plan mode is read-only; run /plan off before changing modes")
		} else {
			prev := m.rt.Policy.SessionMode(m.sessionID)
			mode, err := m.rt.SetSessionMode(m.ctx, m.sessionID, arg)
			if err != nil {
				m.appendError("Invalid mode: " + err.Error())
			} else {
				if mode == "plan" {
					m.trackPlanMode(prev)
				}
				m.nextCmd = m.showToast("Mode set to "+mode, false)
			}
		}
	case "/expand":
		switch strings.ToLower(arg) {
		case "", "last":
			m.nextCmd = m.toggleLatestCollapse()
		case "all":
			m.setCollapseAll(true)
			m.nextCmd = m.showToast("Expanded thinking and tool output", false)
		case "collapse", "none":
			m.setCollapseAll(false)
			m.nextCmd = m.showToast("Collapsed thinking and tool output", false)
		default:
			m.appendError("Usage: /expand [last|all|collapse]")
		}
	case "/compact":
		if m.busy || m.asyncOp != "" {
			m.appendError("Finish or cancel the current operation before compacting")
			return false
		}
		sid := m.sessionID
		m.nextCmd = m.startAsync("Compacting conversation", func(ctx context.Context) tea.Msg {
			_, err := m.rt.Compact(ctx, sid)
			return asyncCmdDoneMsg{op: "compact", notice: "Conversation compacted", err: err}
		})
	case "/fork":
		if m.busy || m.asyncOp != "" {
			m.appendError("Finish or cancel the current operation before forking")
			return
		}
		if f, err := m.rt.Fork(m.ctx, m.sessionID, "", arg); err != nil {
			m.appendError(err.Error())
		} else {
			msgs, err := m.rt.Store.ListBranch(m.ctx, f.ID, "")
			if err != nil {
				m.appendError(err.Error())
				return
			}
			m.applySession(f, msgs)
			m.appendNotice("Forked into session " + f.ID)
		}
	case "/skills":
		skills := m.rt.ListSkills()
		if len(skills) == 0 {
			m.appendNotice("No skills discovered")
		} else {
			for _, s := range skills {
				m.entries = append(m.entries, entry{kind: entryNotice, text: sanitizeOutput(fmt.Sprintf("skill %-20s %s [%s]", s.Name, s.Description, s.Source))})
			}
			m.refreshViewport(false)
		}
	case "/plugins":
		plugs := m.rt.Plugins.List()
		if len(plugs) == 0 {
			m.appendNotice("No plugins loaded")
		} else {
			for _, p := range plugs {
				m.entries = append(m.entries, entry{kind: entryNotice, text: sanitizeOutput(fmt.Sprintf("plugin %-16s tools=%v err=%s", p.Name, p.Tools, p.Error))})
			}
			m.refreshViewport(false)
		}
	case "/mcp":
		servers := m.rt.MCP.Status()
		if len(servers) == 0 {
			m.appendNotice("No MCP servers configured")
		} else {
			for _, s := range servers {
				m.entries = append(m.entries, entry{kind: entryNotice, text: sanitizeOutput(fmt.Sprintf("mcp %-16s connected=%v tools=%d err=%s", s.Name, s.Connected, s.ToolCount, s.Error))})
			}
			m.refreshViewport(false)
		}
	case "/audit":
		evts, _ := m.rt.Store.ListAudit(m.ctx, m.sessionID, 15)
		if len(evts) == 0 {
			m.appendNotice("No audit events recorded for this session")
		} else {
			for _, a := range evts {
				m.entries = append(m.entries, entry{kind: entryNotice, text: sanitizeOutput(fmt.Sprintf("[%s] %s/%s -> %s", a.Timestamp.Format("15:04:05"), a.Category, a.Action, a.Outcome))})
			}
			m.refreshViewport(false)
		}
	case "/doctor":
		d := m.rt.Doctor()
		m.appendNotice(fmt.Sprintf("provider=%s/%s key=%v mode=%s sandbox=%s(%v) browser=%v tools=%d active/%d deferred skills=%d",
			d.Provider, d.Model, d.APIKeyConfigured, d.ApprovalMode, d.Sandbox.Backend, d.Sandbox.Available, d.BrowserAvailable, d.ActiveTools, d.DeferredTools, d.SkillsCount))
	case "/reload":
		if m.busy || m.asyncOp != "" {
			m.appendError("Finish or cancel the current operation before reloading")
			return false
		}
		m.nextCmd = m.startAsync("Reloading extensions", func(ctx context.Context) tea.Msg {
			err := m.rt.Reload(ctx)
			return asyncCmdDoneMsg{op: "reload", notice: "Reloaded skills, plugins, MCP, and instructions", err: err, refreshView: true}
		})
	default:
		name := strings.TrimPrefix(cmd, "/")
		if pCmd, ok := m.rt.Plugins.Command(name); ok {
			out, err := pCmd.Execute(m.ctx, arg)
			if err != nil {
				m.appendError(err.Error())
			} else {
				m.appendNotice(out)
			}
			return false
		}
		if cCmd, ok := m.rt.Commands[name]; ok {
			expanded := cCmd.Expand(arg)
			m.addUserMessage(expanded)
			m.startTurn(expanded)
			return false
		}
		m.appendError("Unknown command: " + cmd + " (type /help)")
	}
	return false
}

// ---------------------------------------------------------------------------
// View

// applyViewColors sets the terminal foreground. The dark scheme leaves the
// background untouched so the terminal theme shows through, matching Agy.
func applyViewColors(v *tea.View) {
	if !theme.colorsOn {
		return
	}
	if theme.background != "" {
		v.BackgroundColor = lipgloss.Color(theme.background)
	}
	v.ForegroundColor = lipgloss.Color(theme.text)
}

func (m *model) View() tea.View {
	if m.width <= 0 || m.height <= 0 {
		v := tea.NewView("")
		v.AltScreen = true
		return v
	}
	width := m.contentWidth()
	if m.login != nil {
		lines := strings.Split(m.loginView(m.width, m.height), "\n")
		for i := range lines {
			lines[i] = fitLine(lines[i], width)
		}
		v := tea.NewView(strings.Join(lines, "\n"))
		v.AltScreen = true
		v.WindowTitle = "mote · login"
		v.MouseMode = tea.MouseModeNone
		applyViewColors(&v)
		return v
	}
	if m.picker != nil {
		v := tea.NewView(m.pickerView(m.width, m.height))
		v.AltScreen = true
		v.WindowTitle = "mote · " + m.picker.title
		v.MouseMode = tea.MouseModeNone
		applyViewColors(&v)
		return v
	}
	if m.settings != nil {
		v := tea.NewView(m.settingsView(m.width, m.height))
		v.AltScreen = true
		v.WindowTitle = "mote · settings"
		v.MouseMode = tea.MouseModeNone
		applyViewColors(&v)
		return v
	}
	if m.transcript != nil {
		lines := m.transcriptView(width, m.height)
		for i := range lines {
			lines[i] = fitLine(lines[i], width)
		}
		v := tea.NewView(strings.Join(lines, "\n"))
		v.AltScreen = true
		v.WindowTitle = "mote · transcript"
		v.MouseMode = tea.MouseModeNone
		applyViewColors(&v)
		return v
	}

	var body []string
	modalActive := m.pendingApproval != nil || m.askUI != nil || m.historySearch != nil
	if m.historySearch != nil {
		body = m.historySearchView(width, m.bodyHeight())
	} else if m.pendingApproval != nil {
		body = m.approvalModal(width)
	} else if m.askUI != nil {
		body = m.askModal(width)
	} else {
		body = strings.Split(m.vp.View(), "\n")
	}
	for len(body) < m.bodyHeight() {
		body = append(body, "")
	}
	if len(body) > m.bodyHeight() {
		body = body[:m.bodyHeight()]
	}
	if !modalActive {
		m.applySelection(body, m.vp.YOffset())
	}

	menuLines := m.autocompleteMenu(width)
	status := m.statusLine(width)
	stepLines := m.stepChecklistLines(width)
	queueLines := m.queuedMessageLines(width)
	imageLine := m.imageLine(width)
	inputLines, cursorX, cursorY := m.inputLines(width)
	footer := m.footerLine(width)

	all := make([]string, 0, len(body)+len(menuLines)+len(stepLines)+len(queueLines)+len(inputLines)+4)
	all = append(all, body...)
	all = append(all, menuLines...)
	all = append(all, status)
	all = append(all, stepLines...)
	all = append(all, queueLines...)
	if imageLine != "" {
		all = append(all, imageLine)
	}
	all = append(all, inputLines...)
	all = append(all, footer)
	for i, line := range all {
		all[i] = fitLine(line, width)
	}
	for len(all) < m.height {
		all = append(all, "")
	}
	if len(all) > m.height {
		all = all[:m.height]
	}

	v := tea.NewView(strings.Join(all, "\n"))
	v.AltScreen = true
	v.WindowTitle = "mote"
	if !modalActive {
		v.MouseMode = tea.MouseModeCellMotion
	}
	applyViewColors(&v)
	showCursor := (!modalActive || m.approvalFeedbacking || (m.askUI != nil && m.askUI.otherMode)) && m.historySearch == nil
	if showCursor {
		row := m.bodyHeight() + len(menuLines) + 1 + len(stepLines) + len(queueLines) + m.imageRows() + cursorY
		v.Cursor = tea.NewCursor(min(cursorX, width-1), min(row, m.height-1))
	}
	return v
}

func (m *model) statusLine(width int) string {
	base := m.baseStatusLine(width)
	if m.toast == "" {
		return base
	}
	badge := successStyle.Render("✓ " + m.toast)
	if m.toastWarning {
		badge = warningStyle.Render("! " + m.toast)
	}
	if base == "" {
		return fitLine("  "+badge, width)
	}
	combined := base + mutedStyle.Render(" · ") + badge
	if lipgloss.Width(combined) <= width {
		return combined
	}
	// Keep the transient toast readable instead of letting a long running
	// status swallow it; it disappears on its own shortly.
	return fitLine("  "+badge, width)
}

func (m *model) baseStatusLine(width int) string {
	if m.pendingApproval != nil {
		if m.approvalFeedbacking {
			return fitLine("  "+brandStyle.Render("? ")+textStyle.Render("Type denial feedback below")+mutedStyle.Render(" · Enter send · Esc back"), width)
		}
		label := "Approval required"
		if queued := m.queuedApprovalCount(); queued > 0 {
			label = fmt.Sprintf("Approval required (1/%d)", queued+1)
		}
		return fitLine("  "+errorStyle.Render(label)+mutedStyle.Render(" · y allow · a always · n/Esc deny · f feedback · v full · ↑/↓ scroll"), width)
	}
	if m.askUI != nil {
		q := truncateCells(oneLine(m.askUI.current().Question), max(10, width-32))
		hint := " · ↑/↓ select · Enter confirm · Esc cancel"
		if m.askUI.otherMode {
			hint = " · type answer below · Esc cancel"
		}
		return fitLine("  "+brandStyle.Render("? ")+textStyle.Render(q)+mutedStyle.Render(hint), width)
	}
	if m.shellCancel != nil || m.asyncOp != "" {
		elapsed := time.Since(m.turnStarted).Seconds()
		frame := spinnerFrames[int(time.Since(m.turnStarted)/(100*time.Millisecond))%len(spinnerFrames)]
		label := cmp.Or(m.asyncOp, "Running shell command")
		hint := fmt.Sprintf(" (%.0fs)", elapsed)
		if m.shellCancel != nil {
			hint = fmt.Sprintf(" (%.0fs · Esc to cancel)", elapsed)
		}
		return fitLine("  "+brandStyle.Render(frame+" "+label)+mutedStyle.Render(hint), width)
	}
	if m.busy {
		elapsed := time.Since(m.turnStarted).Seconds()
		frame := spinnerFrames[int(time.Since(m.turnStarted)/(100*time.Millisecond))%len(spinnerFrames)]
		phase := cmp.Or(m.phase, "Working")
		row := "  " + brandStyle.Render(frame+" "+phase) + mutedStyle.Render(fmt.Sprintf(" (%.0fs · Esc to interrupt)", elapsed))
		if m.phaseDetail != "" {
			row += mutedStyle.Render(" · " + truncateCells(m.phaseDetail, max(10, width-lipgloss.Width(row)-8)))
		}
		if len(m.queue) > 0 {
			row += dimStyle.Render(fmt.Sprintf(" · %d waiting", len(m.queue)))
		}
		if !m.vp.AtBottom() {
			row += dimStyle.Render(" · ↓ End")
		}
		return fitLine(row, width)
	}
	var parts []string
	if len(m.queue) > 0 {
		parts = append(parts, fmt.Sprintf("%d interaction(s) waiting", len(m.queue)))
	}
	if !m.vp.AtBottom() {
		pct := int(m.vp.ScrollPercent() * 100)
		parts = append(parts, fmt.Sprintf("↓ %d%% (End for bottom)", pct))
	}
	if len(parts) > 0 {
		return fitLine("  "+dimStyle.Render(strings.Join(parts, " · ")), width)
	}
	return ""
}

func (m *model) autocompleteMenu(width int) []string {
	_, items := m.menuItems()
	if len(items) == 0 {
		return nil
	}
	maxRows := min(len(items), 6)
	start := 0
	if m.autoIndex >= maxRows {
		start = m.autoIndex - maxRows + 1
	}
	end := min(len(items), start+maxRows)
	nameWidth := 0
	for i := start; i < end; i++ {
		nameWidth = max(nameWidth, lipgloss.Width(items[i].label))
	}
	nameWidth = min(nameWidth, max(10, width/2))
	out := make([]string, 0, maxRows+1)
	for i := start; i < end; i++ {
		item := items[i]
		marker := "  "
		if i == m.autoIndex {
			marker = "▸ "
		}
		name := truncateCells(item.label, nameWidth)
		row := marker + padCells(name, nameWidth)
		descRoom := width - lipgloss.Width(row) - 3
		if descRoom > 8 {
			row += "  " + truncateCells(item.desc, descRoom)
		}
		row = fitLine(row, width-1)
		if i == m.autoIndex {
			out = append(out, selectedRowStyle.Render(padCells(row, width)))
		} else {
			out = append(out, mutedStyle.Render(row))
		}
	}
	if len(items) > maxRows {
		hint := fmt.Sprintf("    (%d/%d — ↑/↓ select · Tab complete · Esc close)", m.autoIndex+1, len(items))
		out = append(out, dimStyle.Render(truncateCells(hint, width)))
	}
	return out
}

func commandLabel(item slashCommand) string {
	name := "/" + item.name
	if item.args != "" {
		name += " " + item.args
	}
	return name
}

func (m *model) inputLines(width int) ([]string, int, int) {
	if m.input.Placeholder == defaultInputPlaceholder || m.input.Placeholder == busyInputPlaceholder {
		if m.busy {
			m.input.Placeholder = busyInputPlaceholder
		} else {
			m.input.Placeholder = defaultInputPlaceholder
		}
	}
	height := max(1, m.input.Height())
	lines := strings.Split(m.input.View(), "\n")
	if len(lines) < height {
		lines = append(lines, make([]string, height-len(lines))...)
	}
	if len(lines) > height {
		lines = lines[:height]
	}
	const leftPad = 2
	inner := max(1, width-leftPad-1)
	// Agy-style dock: hairline rules above and below the input, with the
	// terminal background showing through instead of a filled slab.
	rule := borderStyle.Render(strings.Repeat("─", max(1, width)))
	out := make([]string, 0, height+2)
	out = append(out, rule)
	for _, line := range lines {
		line = fitLine(line, inner)
		out = append(out, spaces(leftPad)+line)
	}
	out = append(out, rule)
	cursorX, cursorY := leftPad, 1
	if c := m.input.Cursor(); c != nil {
		cursorX = leftPad + c.Position.X
		cursorY = 1 + c.Position.Y
	}
	cursorX = min(max(cursorX, 0), width-1)
	cursorY = min(max(cursorY, 1), height)
	return out, cursorX, cursorY
}

func (m *model) footerLine(width int) string {
	prov, modelName := m.rt.SessionModel(m.sessionID)
	prof, _ := m.rt.Profile(prov)
	model := modelName
	if level := profileThinking(prof); level != "" {
		model += ":" + level
	}
	var badges []statusBadge
	if st, ok := m.rt.GoalStatus(m.sessionID); ok && st.Status == runtime.GoalRunning {
		badges = append(badges, statusBadge{text: fmt.Sprintf("goal %d/%d", max(1, st.Cycle), st.MaxCycles)})
	}
	if m.rt.Shells != nil {
		runningJobs := 0
		for _, job := range m.rt.Shells.ListJobs(m.sessionID) {
			if job.Status == "running" {
				runningJobs++
			}
		}
		if runningJobs > 0 {
			badges = append(badges, statusBadge{text: fmt.Sprintf("%d bg", runningJobs)})
		}
	}
	badges = append(badges, m.refreshAgentBadges(false)...)
	return renderStatusLine(statusInfo{
		mode:          m.rt.Policy.SessionMode(m.sessionID),
		model:         model,
		cwd:           m.rt.Config.Workspace,
		branch:        m.refreshGitBranch(false),
		contextTokens: m.contextTokens,
		contextWindow: prof.ContextWindow,
		inputTokens:   m.usage.InputTokens,
		outputTokens:  m.usage.OutputTokens,
		badges:        badges,
	}, width)
}

func (m *model) refreshAgentBadges(force bool) []statusBadge {
	now := time.Now()
	if !force && m.agentBadgesSID == m.sessionID && !m.agentBadgesAt.IsZero() && now.Sub(m.agentBadgesAt) < 2*time.Second {
		return m.agentBadges
	}
	m.agentBadgesSID = m.sessionID
	m.agentBadgesAt = now
	var out []statusBadge
	if agents, err := m.rt.ListAgents(m.ctx, m.sessionID); err == nil && len(agents) > 0 {
		runningAgents, waitingAgents := 0, 0
		for _, sess := range agents {
			info := m.agentInfo(sess)
			if info.Status == "waiting" || info.Question != "" {
				waitingAgents++
			} else if info.Status == "running" {
				runningAgents++
			}
		}
		if waitingAgents > 0 {
			out = append(out, statusBadge{text: fmt.Sprintf("%d agent?", waitingAgents), warning: true})
		} else if runningAgents > 0 {
			out = append(out, statusBadge{text: fmt.Sprintf("%d sub", runningAgents)})
		}
	}
	m.agentBadges = out
	return out
}

func (m *model) approvalModal(width int) []string {
	req := m.pendingApproval.req
	detail := req.Diff
	isDiff := detail != ""
	if detail == "" {
		detail = protocol.MarshalJSONString(req.Args)
	}
	detail = sanitizeOutput(detail)
	panelWidth := min(max(40, width-4), 92)
	if m.approvalFullscreen {
		panelWidth = max(20, width-2)
	}
	if panelWidth+2 > width-1 {
		panelWidth = max(10, width-3)
	}
	inner := max(10, panelWidth-8)
	rawLines := strings.Split(detail, "\n")
	if len(rawLines) > 400 {
		rawLines = append(rawLines[:400], "… (truncated at 400 lines)")
	}
	visibleBudget := m.bodyHeight() - 10
	if m.approvalFullscreen {
		visibleBudget = m.bodyHeight() - 8
	}
	maxVisible := max(6, visibleBudget)
	maxScroll := max(0, len(rawLines)-maxVisible)
	offset := min(max(0, m.approvalScroll), maxScroll)
	m.approvalScroll = offset
	end := min(len(rawLines), offset+maxVisible)

	styled := make([]string, 0, end-offset+1)
	for _, l := range rawLines[offset:end] {
		trunc := truncateCells(l, inner)
		if isDiff || isUnifiedDiffText(detail) {
			styled = append(styled, styleDiffLine(trunc, textStyle))
		} else {
			styled = append(styled, mutedStyle.Render(trunc))
		}
	}
	if maxScroll > 0 {
		styled = append(styled, dimStyle.Render(fmt.Sprintf("lines %d-%d of %d (↑/↓/PgUp/PgDn to scroll)", offset+1, end, len(rawLines))))
	}
	detailBlock := strings.Join(styled, "\n")

	headerText := cmp.Or(req.Summary, "Approval required · "+req.ToolName+" ("+req.RiskLevel+")")
	if queued := m.queuedApprovalCount(); queued > 0 {
		headerText += fmt.Sprintf("  [1/%d · +%d queued]", queued+1, queued)
	}
	header := strings.Join(wrapCells(headerText, inner), "\n")
	var reasonParts []string
	if req.Reason != "" {
		reasonParts = append(reasonParts, "Reason: "+req.Reason)
	}
	if req.Provenance.Stage != "" {
		prov := "Policy stage: " + req.Provenance.Stage
		if req.Provenance.Rule != "" {
			prov += " · rule: " + req.Provenance.Rule
		}
		if req.Provenance.Detail != "" {
			prov += " · " + req.Provenance.Detail
		}
		reasonParts = append(reasonParts, prov)
	}
	var reasonLine string
	if len(reasonParts) > 0 {
		reasonLine = "\n" + mutedStyle.Render(strings.Join(wrapCells(strings.Join(reasonParts, "\n"), inner), "\n"))
	}
	fullKey := "[v] Fullscreen"
	if m.approvalFullscreen {
		fullKey = "[v] Exit fullscreen"
	}
	actionItems := []string{"[y] Allow once"}
	if canSessionGrantCoverApproval(req.Provenance.Stage) {
		actionItems = append(actionItems, approvalAlwaysActionLabel(req))
	}
	actionItems = append(actionItems, "[n] Deny", "[f] Deny with feedback", fullKey)
	actions := strings.Join(wrapCells(strings.Join(actionItems, "   "), inner), "\n")
	content := errorStyle.Render(header) + reasonLine + "\n\n" +
		detailBlock + "\n\n" +
		textStyle.Render(actions)
	panel := panelStyle.Width(panelWidth).Render(content)
	placed := lipgloss.Place(width, m.bodyHeight(), lipgloss.Center, lipgloss.Center, panel)
	return strings.Split(placed, "\n")
}

func (m *model) queuedApprovalCount() int {
	n := 0
	for _, item := range m.queue {
		if _, ok := item.(approvalPromptMsg); ok {
			n++
		}
	}
	return n
}

func canSessionGrantCoverApproval(stage string) bool {
	switch stage {
	case "ask_rule", "sensitive_path", "sensitive_command":
		return false
	default:
		return true
	}
}

func (m *model) grantAndDrainQueuedApprovals(req protocol.ApprovalRequest) int {
	if m.rt == nil || m.rt.Policy == nil || !canSessionGrantCoverApproval(req.Provenance.Stage) {
		return 0
	}
	sid := cmp.Or(req.SessionID, m.sessionID)
	m.rt.Policy.GrantSession(sid, req.ToolName, req.Args)
	if len(m.queue) == 0 {
		return 0
	}
	remaining := m.queue[:0]
	drained := 0
	for _, item := range m.queue {
		if q, ok := item.(approvalPromptMsg); ok &&
			canSessionGrantCoverApproval(q.req.Provenance.Stage) &&
			m.rt.Policy.HasSessionGrant(cmp.Or(q.req.SessionID, m.sessionID), q.req.ToolName, q.req.Args) {
			q.reply <- protocol.ApprovalDecision{Approved: true, AlwaysAllow: true}
			drained++
			continue
		}
		remaining = append(remaining, item)
	}
	m.queue = remaining
	return drained
}

func approvalAlwaysActionLabel(req protocol.ApprovalRequest) string {
	switch req.ToolName {
	case "web_fetch":
		if _, ok := security.WebFetchOrigins(req.Args); ok {
			return "[a] Always (this origin)"
		}
	case "browser":
		if _, ok := security.BrowserOrigin(req.Args); ok {
			return "[a] Always (this origin)"
		}
		if action, ok := req.Args["action"].(string); ok && strings.TrimSpace(action) != "" && strings.TrimSpace(action) != "open" {
			return "[a] Always (this action)"
		}
	}
	return "[a] Always (same args)"
}

func approvalAlwaysNotice(req protocol.ApprovalRequest) string {
	switch req.ToolName {
	case "web_fetch":
		if origins, ok := security.WebFetchOrigins(req.Args); ok {
			return "Approved origin for session: " + strings.Join(origins, ", ")
		}
	case "browser":
		if origin, ok := security.BrowserOrigin(req.Args); ok {
			return "Approved browser origin for session: " + origin
		}
		if action, ok := req.Args["action"].(string); ok && strings.TrimSpace(action) != "" && strings.TrimSpace(action) != "open" {
			return "Approved browser:" + strings.TrimSpace(action) + " for session"
		}
	}
	return "Approved (identical arguments this session)"
}
