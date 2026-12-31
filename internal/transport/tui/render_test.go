package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/version"
)

func newTestModel(t *testing.T, envKey string) (*model, *runtime.Runtime) {
	t.Helper()
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	if envKey == "" {
		t.Setenv("DEEPSEEK_API_KEY", "")
	} else {
		t.Setenv("DEEPSEEK_API_KEY", envKey)
	}
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:     t.TempDir(),
		InMemoryStore: true,
		DisableMCP:    true,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.EnsureSession(t.Context(), "test-session", "CLI Session", "", ""); err != nil {
		t.Fatal(err)
	}
	m := newModel(t.Context(), rt, "test-session")
	m.width, m.height = 100, 30
	m.layout()
	m.refreshViewport(true)
	return m, rt
}

func assertFrameWidth(t *testing.T, m *model) []string {
	t.Helper()
	v := m.View()
	lines := strings.Split(v.Content, "\n")
	if len(lines) != m.height {
		t.Fatalf("frame rows = %d, want %d", len(lines), m.height)
	}
	for i, line := range lines {
		if w := lipgloss.Width(line); w > m.contentWidth() {
			t.Fatalf("row %d width %d exceeds %d: %q", i, w, m.contentWidth(), xansi.Strip(line))
		}
	}
	if v.Cursor == nil {
		t.Fatal("View.Cursor is nil; Windows IME needs a positioned caret")
	}
	if v.Cursor.Y < 0 || v.Cursor.Y >= m.height || v.Cursor.X < 0 || v.Cursor.X >= m.contentWidth() {
		t.Fatalf("cursor out of bounds: %+v", v.Cursor.Position)
	}
	return lines
}

func TestModelViewFitsAndShowsBanner(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	lines := assertFrameWidth(t, m)
	plain := xansi.Strip(strings.Join(lines, "\n"))
	for _, want := range []string{
		"✦ Mote", "v" + version.Version, bannerSlogan, "Workspace", "Model", "deepseek/deepseek-flash", "Runtime", "Shortcuts",
		"/resume · /model", "Ask anything", "fixture-key",
	} {
		if want == "fixture-key" {
			if strings.Contains(plain, want) {
				t.Fatal("API key leaked into the frame")
			}
			continue
		}
		if !strings.Contains(plain, want) {
			t.Fatalf("frame missing %q:\n%s", want, plain)
		}
	}
}

func TestBannerShortcutsStayOnOneLine(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	for _, width := range []int{99, 79, 76, 60, 40} {
		lines := buildBanner(rt, m.sessionID, width)
		if got := lipgloss.Width(xansi.Strip(lines[0])); got != width {
			t.Fatalf("width %d: banner rule width = %d, want full width", width, got)
		}
		shortcutRows := 0
		for _, line := range lines {
			plain := xansi.Strip(line)
			if strings.HasPrefix(strings.TrimSpace(plain), "Shortcuts") {
				shortcutRows++
				continue
			}
			trimmed := strings.TrimSpace(plain)
			if strings.HasPrefix(trimmed, "Shift+Tab") || strings.HasPrefix(trimmed, "Ctrl+V") {
				t.Fatalf("width %d: shortcuts wrapped onto a second row: %q", width, trimmed)
			}
		}
		if shortcutRows != 1 {
			t.Fatalf("width %d: rendered %d Shortcuts rows, want 1", width, shortcutRows)
		}
	}
	plain := xansi.Strip(strings.Join(buildBanner(rt, m.sessionID, 79), "\n"))
	if !strings.Contains(plain, bannerShortcutsReady) {
		t.Fatalf("width 79 did not render the full shortcuts row:\n%s", plain)
	}
}

func TestModelViewNarrowTerminals(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.addUserMessage("a long prompt with 中文🙂 that wraps on small screens")
	for _, size := range []struct{ w, h int }{{40, 20}, {24, 12}} {
		m.width, m.height = size.w, size.h
		m.invalidateEntries()
		m.refreshBanner()
		m.layout()
		m.refreshViewport(true)
		assertFrameWidth(t, m)
	}
	m.login = newLoginWizard(m.contentWidth(), "deepseek")
	m.login.chooseProvider(3)
	m.login.input.SetValue("a")
	view := m.View()
	for i, line := range strings.Split(view.Content, "\n") {
		if lipgloss.Width(line) > m.contentWidth() {
			t.Fatalf("login row %d too wide: %q", i, xansi.Strip(line))
		}
	}
}

func TestModelViewWideGlyphsAndHistory(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.addUserMessage("中文🙂 输入框 history display with a very long prompt that must wrap instead of overflowing the terminal")
	m.appendEntry(entry{kind: entryAssistant, text: strings.Repeat("回答 with **markdown** and 中文🙂. ", 12)})
	m.appendEntry(entry{kind: entryTool, title: "run_command", detail: "printf 中文🙂", meta: "12ms"})
	m.refreshViewport(true)
	lines := assertFrameWidth(t, m)
	plain := xansi.Strip(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "❯ 中文🙂") {
		t.Fatalf("user prompt bar missing:\n%s", plain)
	}
}

func TestBannerNoKeyWarning(t *testing.T) {
	m, _ := newTestModel(t, "")
	lines := assertFrameWidth(t, m)
	plain := xansi.Strip(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "no key — run /login") {
		t.Fatalf("missing no-key warning:\n%s", plain)
	}
	if !strings.Contains(plain, "/login · /resume") {
		t.Fatalf("missing /login-first shortcuts when key is absent:\n%s", plain)
	}
}

func TestBannerHidesAfterUserMessageAndReturnsOnClear(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	before := xansi.Strip(m.View().Content)
	if !strings.Contains(before, "✦ Mote") || !strings.Contains(before, "Shortcuts") {
		t.Fatalf("expected startup banner before first message:\n%s", before)
	}

	// Notices before sending a prompt keep the banner visible.
	m.appendNotice("Switched theme")
	withNotice := xansi.Strip(m.View().Content)
	if !strings.Contains(withNotice, "✦ Mote") {
		t.Fatalf("expected banner to remain visible before user sends a message:\n%s", withNotice)
	}

	// Sending a user message automatically hides the startup banner.
	m.addUserMessage("hello mote")
	after := xansi.Strip(m.View().Content)
	if strings.Contains(after, "✦ Mote") || strings.Contains(after, "Shortcuts") {
		t.Fatalf("expected banner to disappear after user message:\n%s", after)
	}
	if !strings.Contains(after, "❯ hello mote") {
		t.Fatalf("user message missing after banner hide:\n%s", after)
	}

	// /clear resets the empty session view so the banner appears again.
	m.handleSlash("/clear")
	cleared := xansi.Strip(m.View().Content)
	if !strings.Contains(cleared, "✦ Mote") {
		t.Fatalf("expected banner to reappear after /clear:\n%s", cleared)
	}
}

func TestAutocompleteFiltersAndCompletes(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.input.SetValue("/lo")
	m.updateAutocomplete()
	_, items := m.menuItems()
	if len(items) == 0 || items[0].value != "login" {
		t.Fatalf("autocomplete items = %+v", items)
	}
	if got := m.autoRows(); got != len(items) {
		t.Fatalf("autoRows = %d, want %d", got, len(items))
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "/login " {
		t.Fatalf("completion = %q", got)
	}
	if _, got := m.menuItems(); len(got) != 0 {
		t.Fatalf("menu should close after a space: %q", m.input.Value())
	}
}

func TestToolEntryUpdatesInPlace(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.handleEvent(protocol.Event{
		Type: protocol.EventToolCallStart,
		Payload: map[string]any{
			"call_id": "c1", "tool_name": "run_command",
			"args": map[string]any{"command": "printf hi"},
		},
	})
	if len(m.entries) != 1 || !m.entries[0].running {
		t.Fatalf("entries after start = %+v", m.entries)
	}
	m.handleEvent(protocol.Event{
		Type: protocol.EventToolCallResult,
		Payload: map[string]any{
			"call_id": "c1", "tool_name": "run_command", "is_error": false,
			"content": "hi", "duration_ms": 12,
		},
	})
	if len(m.entries) != 1 {
		t.Fatalf("tool result appended a duplicate entry: %+v", m.entries)
	}
	lines := xansi.Strip(strings.Join(m.entries[0].render(m.contentWidth(), true), "\n"))
	if !strings.Contains(lines, "✓ run_command") || !strings.Contains(lines, "printf hi") {
		t.Fatalf("tool line = %q", lines)
	}
}

func TestToolEntryErrorShowsOutput(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.handleEvent(protocol.Event{
		Type:    protocol.EventToolCallStart,
		Payload: map[string]any{"call_id": "c2", "tool_name": "run_command", "args": map[string]any{"command": "false"}},
	})
	m.handleEvent(protocol.Event{
		Type: protocol.EventToolCallResult,
		Payload: map[string]any{
			"call_id": "c2", "tool_name": "run_command", "is_error": true,
			"content": "exit status 1", "duration_ms": 5,
		},
	})
	lines := xansi.Strip(strings.Join(m.entries[0].render(m.contentWidth(), true), "\n"))
	if !strings.Contains(lines, "✗ run_command") || !strings.Contains(lines, "exit status 1") {
		t.Fatalf("error tool line = %q", lines)
	}
}

func TestFileCompletion(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ws := rt.Config.Workspace
	if err := os.MkdirAll(filepath.Join(ws, "src", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "my file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	m.input.SetValue("read @")
	m.updateAutocomplete()
	kind, items := m.menuItems()
	if kind != menuFile || len(items) == 0 {
		t.Fatalf("root menu = %v %+v", kind, items)
	}
	src := findMenuItem(items, "src/")
	if src < 0 {
		t.Fatalf("missing src/ in %+v", items)
	}
	m.autoIndex = src
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "read @src/" {
		t.Fatalf("dir completion = %q", got)
	}
	kind, items = m.menuItems()
	if kind != menuFile || findMenuItem(items, "main.go") < 0 || findMenuItem(items, "pkg/") < 0 {
		t.Fatalf("nested menu = %v %+v", kind, items)
	}
	m.autoIndex = findMenuItem(items, "main.go")
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "read @src/main.go " {
		t.Fatalf("file completion = %q", got)
	}
	if _, items := m.menuItems(); len(items) != 0 {
		t.Fatalf("menu should close after file completion: %+v", items)
	}

	m.input.SetValue("open @my")
	m.updateAutocomplete()
	_, items = m.menuItems()
	quoted := findMenuItem(items, "my file.txt")
	if quoted < 0 {
		t.Fatalf("missing spaced file in %+v", items)
	}
	m.autoIndex = quoted
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "open @\"my file.txt\" " {
		t.Fatalf("quoted completion = %q", got)
	}

	m.input.SetValue("mail a@b")
	if _, _, ok := m.activeMention(); ok {
		t.Fatal("email @ should not start file completion")
	}
	m.input.SetValue("read @../secret")
	if _, items := m.menuItems(); len(items) != 0 {
		t.Fatalf("path traversal produced items: %+v", items)
	}
}

func findMenuItem(items []menuItem, label string) int {
	for i, item := range items {
		if item.label == label {
			return i
		}
	}
	return -1
}

func TestCollapseThinkingAndToolOutput(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.appendEntry(entry{kind: entryThinking, text: "first thought line\nsecond thought line", meta: "1.0s"})
	m.appendEntry(entry{kind: entryTool, title: "run_command", detail: "printf hi", text: "out-one\nout-two", meta: "5ms"})
	width := m.contentWidth()

	collapsedTool := xansi.Strip(strings.Join(m.entries[1].render(width, true), "\n"))
	if strings.Contains(collapsedTool, "out-one") || !strings.Contains(collapsedTool, "Ctrl+O to expand") {
		t.Fatalf("collapsed tool = %q", collapsedTool)
	}
	m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	expandedTool := xansi.Strip(strings.Join(m.entries[1].render(width, true), "\n"))
	if !strings.Contains(expandedTool, "out-one") || !strings.Contains(expandedTool, "Ctrl+O to collapse") {
		t.Fatalf("expanded tool = %q", expandedTool)
	}

	m.handleSlash("/expand all")
	if !m.entries[0].expanded || !m.entries[1].expanded {
		t.Fatalf("expand all did not expand: %+v", m.entries)
	}
	m.handleSlash("/expand collapse")
	if m.entries[0].expanded || m.entries[1].expanded {
		t.Fatalf("collapse did not collapse: %+v", m.entries)
	}
}

func TestHelpLinesAlignDescriptions(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.handleSlash("/help")
	last := m.entries[len(m.entries)-1]
	text := xansi.Strip(strings.Join(last.render(m.contentWidth(), true), "\n"))
	if !strings.Contains(text, "Clear the transcript") || !strings.Contains(text, "Complete a /command or @file") {
		t.Fatalf("help missing rows:\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "/clear") {
			if !strings.Contains(line, "/clear") || !strings.Contains(line, "  Clear the transcript") {
				t.Fatalf("help row lost its column gap: %q", line)
			}
		}
	}
}

func TestSlashThinkingUpdatesProfileAndNotice(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	m.handleSlash("/thinking")
	last := m.entries[len(m.entries)-1]
	if last.kind != entryNotice || !strings.Contains(last.text, "Thinking level: default") {
		t.Fatalf("thinking info = %+v", last)
	}
	before := len(m.entries)
	m.handleSlash("/thinking high")
	if got := rt.ThinkingLevel(m.sessionID); got != "high" {
		t.Fatalf("thinking level = %q", got)
	}
	if got := rt.Config.Profiles["deepseek"].ReasoningEffort; got == "high" {
		t.Fatalf("session thinking level mutated the global provider profile")
	}
	if len(m.entries) != before {
		t.Fatalf("thinking setter entered the transcript: %+v", m.entries[before:])
	}
	if !strings.Contains(m.toast, "Thinking level set to high") {
		t.Fatalf("thinking toast = %q", m.toast)
	}
	m.handleSlash("/thinking low")
	if got := rt.ThinkingLevel(m.sessionID); got != "low" {
		t.Fatalf("thinking level = %q", got)
	}
}

func TestLoginWizardAnthropicFlow(t *testing.T) {
	m, rt := newTestModel(t, "")
	m.login = newLoginWizard(m.contentWidth(), "deepseek")
	if len(m.login.options) != 5 || m.login.options[2].value != "gemini" || m.login.options[4].value != "other" {
		t.Fatalf("options = %+v, want 4 primary (deepseek/openai/gemini/anthropic) + other", m.login.options)
	}
	m.login.chooseProvider(3)
	if m.login.kind != config.ProviderAnthropic || m.login.step != loginAPIKey {
		t.Fatalf("kind=%v step=%v, want anthropic API key", m.login.kind, m.login.step)
	}
	m.login.input.SetValue("sk-test-anthropic")
	m.submitLogin()
	if m.login.step != loginPickModel {
		t.Fatalf("step = %v, want model picker", m.login.step)
	}
	if got := m.login.options[m.login.index].value; got != "claude-sonnet-4-20250514" {
		t.Fatalf("default model = %q", got)
	}
	m.submitLogin()
	if m.login != nil {
		t.Fatal("wizard did not close after save")
	}
	if prov, model := rt.SessionModel(m.sessionID); prov != "anthropic" || model != "claude-sonnet-4-20250514" {
		t.Fatalf("session model = %s/%s", prov, model)
	}
}

func TestLoginWizardCustomProtocolAndEditorPrompt(t *testing.T) {
	m, rt := newTestModel(t, "")
	m.login = newLoginWizard(m.contentWidth(), "deepseek")
	m.login.chooseProvider(4) // Other
	if m.login.step != loginCustomName {
		t.Fatalf("step = %v, want loginCustomName", m.login.step)
	}
	m.login.input.SetValue("my-proxy")
	m.submitLogin()
	if m.login.step != loginCustomProtocol {
		t.Fatalf("step = %v, want loginCustomProtocol", m.login.step)
	}
	m.login.index = 1 // openai-responses
	m.submitLogin()
	if m.login.step != loginCustomBase || m.login.kind != config.ProviderResponses {
		t.Fatalf("step=%v kind=%v, want loginCustomBase + responses", m.login.step, m.login.kind)
	}
	m.login.input.SetValue("https://proxy.example.com/v1")
	m.submitLogin()
	m.login.input.SetValue("sk-proxy-key")
	m.submitLogin()
	m.login.input.SetValue("custom-coder")
	m.submitLogin()
	if m.login == nil || m.login.step != loginEditConfirm {
		t.Fatalf("expected loginEditConfirm step after custom save, got %+v", m.login)
	}
	m.submitLogin() // default option: Done
	if m.login != nil {
		t.Fatal("wizard did not close after Done")
	}
	if prov, model := rt.SessionModel(m.sessionID); prov != "my-proxy" || model != "custom-coder" {
		t.Fatalf("session model = %s/%s", prov, model)
	}
	if got := rt.Config.Profiles["my-proxy"].Provider; got != config.ProviderResponses {
		t.Fatalf("wire protocol = %q, want responses", got)
	}
}

func TestLoginWizardDeepSeekFlow(t *testing.T) {
	m, rt := newTestModel(t, "")
	m.login = newLoginWizard(m.contentWidth(), "deepseek")
	m.login.chooseProvider(0)
	if m.login.step != loginAPIKey {
		t.Fatalf("step = %v, want API key", m.login.step)
	}
	m.login.input.SetValue("sk-test-deepseek")
	m.submitLogin()
	if m.login.step != loginPickModel {
		t.Fatalf("step = %v, want model picker", m.login.step)
	}
	if got := m.login.options[m.login.index].value; got != "deepseek-flash" {
		t.Fatalf("default model = %q", got)
	}
	m.submitLogin()
	if m.login.step != loginPickThinking {
		t.Fatalf("step = %v, want thinking picker", m.login.step)
	}
	if got := m.login.options[m.login.index].value; got != "high" {
		t.Fatalf("default level = %q", got)
	}
	m.submitLogin()
	if m.login != nil {
		t.Fatal("wizard did not close after save")
	}
	prov, model := rt.SessionModel(m.sessionID)
	if prov != "deepseek" || model != "deepseek-flash" {
		t.Fatalf("session model = %s/%s", prov, model)
	}
	if got := rt.Config.Profiles["deepseek"].ReasoningEffort; got != "high" {
		t.Fatalf("profile effort = %q", got)
	}
	data, err := os.ReadFile(config.CredentialsPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"deepseek"`, `"sk-test-deepseek"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("credentials missing %s: %s", want, data)
		}
	}
	cfgData, err := os.ReadFile(config.GlobalConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfgData), `"reasoning_effort": "high"`) {
		t.Fatalf("config.json missing reasoning_effort: %s", cfgData)
	}
	plain := xansi.Strip(m.View().Content)
	if !strings.Contains(plain, "Logged in deepseek/deepseek-flash · thinking high") {
		t.Fatalf("login notice missing:\n%s", plain)
	}
	if !strings.Contains(plain, "deepseek/deepseek-flash:high ✓") {
		t.Fatalf("banner did not refresh after login:\n%s", plain)
	}
}

func TestMultilineInputRendersAndGrowsDock(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	// Empty input renders as 3 rows: hairline top rule, input row, hairline bottom rule.
	lines, cursorX, cursorY := m.inputLines(m.contentWidth())
	if len(lines) != 3 || cursorX != 2 || cursorY != 1 {
		t.Fatalf("empty inputLines = %d rows, cursor=(%d,%d), want 3 rows cursor=(2,1)", len(lines), cursorX, cursorY)
	}
	rule := strings.Repeat("─", m.contentWidth())
	if xansi.Strip(lines[0]) != rule || xansi.Strip(lines[2]) != rule {
		t.Fatalf("top/bottom rows must be hairline rules: top=%q bottom=%q", xansi.Strip(lines[0]), xansi.Strip(lines[2]))
	}

	m.input.SetValue("first line\nsecond line")
	m.layout()
	if m.input.Height() != 2 {
		t.Fatalf("2-line input height = %d, want 2", m.input.Height())
	}
	view := m.View()
	plain := xansi.Strip(view.Content)
	if !strings.Contains(plain, "  first line") || !strings.Contains(plain, "  second line") {
		t.Fatalf("multiline input missing:\n%s", plain)
	}
	if strings.Contains(plain, "❯ first line") {
		t.Fatalf("input box should not render leading prompt indicator:\n%s", plain)
	}
	if view.Cursor == nil {
		t.Fatal("missing cursor")
	}
	// Layout at bottom: [top pad][line 0][line 1][bottom pad][footer].
	// Cursor on line 1 sits at m.height-3.
	if view.Cursor.Y != m.height-3 {
		t.Fatalf("cursor row = %d, want %d", view.Cursor.Y, m.height-3)
	}

	m.input.SetValue("")
	m.updateAutocomplete()
	if m.input.Value() != "" || m.input.Height() != 1 {
		t.Fatalf("input did not reset: value=%q height=%d", m.input.Value(), m.input.Height())
	}
	cleared := xansi.Strip(m.View().Content)
	if strings.Contains(cleared, "second line") {
		t.Fatalf("cleared input still rendered:\n%s", cleared)
	}
}

func TestApprovalModalNarrowTerminal(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width, m.height = 36, 20
	m.pendingApproval = &approvalPromptMsg{req: protocol.ApprovalRequest{
		ToolName: "run_command", RiskLevel: "exec",
		Args: map[string]any{"command": "printf a-very-long-command-name-that-needs-no-overflow"},
	}}
	m.layout()
	view := m.View()
	for i, line := range strings.Split(view.Content, "\n") {
		if lipgloss.Width(line) > m.contentWidth() {
			t.Fatalf("approval row %d too wide: %q", i, xansi.Strip(line))
		}
	}
}

func TestInputHistoryCJKCursor(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.rememberInput("你好🙂")
	m.input.SetValue("")
	m.historyIdx = len(m.history)
	m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "你好🙂" {
		t.Fatalf("history value = %q", got)
	}
	if got := m.input.Column(); got != 3 {
		t.Fatalf("cursor column = %d, want 3 runes", got)
	}
}

func TestLoginWizardCustomKeyless(t *testing.T) {
	m, rt := newTestModel(t, "")
	m.login = newLoginWizard(m.contentWidth(), "")
	m.login.chooseProvider(len(m.login.options) - 1)
	m.login.input.SetValue("local")
	m.submitLogin()
	m.submitLogin() // default wire API protocol: openai-completions
	m.login.input.SetValue("http://127.0.0.1:1234/v1")
	m.submitLogin()
	m.submitLogin() // blank API key allowed on loopback
	m.login.input.SetValue("qwen3")
	m.submitLogin()
	if m.login == nil || m.login.step != loginEditConfirm {
		t.Fatalf("expected edit confirmation step: %+v", m.login)
	}
	m.submitLogin() // Done
	if m.login != nil {
		t.Fatalf("wizard did not close: %v", m.login.err)
	}
	prof := rt.Config.Profiles["local"]
	if !prof.Keyless() || prof.BaseURL != "http://127.0.0.1:1234/v1" || prof.Model != "qwen3" {
		t.Fatalf("profile = %+v", prof)
	}
	prov, model := rt.SessionModel(m.sessionID)
	if prov != "local" || model != "qwen3" {
		t.Fatalf("session model = %s/%s", prov, model)
	}
}
