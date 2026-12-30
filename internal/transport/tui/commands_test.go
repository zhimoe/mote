package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/zhimoe/mote/internal/protocol"
)

func TestApplySessionReconstructsTranscript(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	sess, err := rt.NewSession(ctx, "history")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	msgs := []protocol.Message{
		{ID: "m1", SessionID: sess.ID, Role: protocol.RoleUser, Content: "read the file", CreatedAt: now},
		{ID: "m2", ParentID: "m1", SessionID: sess.ID, Role: protocol.RoleAssistant, Thinking: "need to inspect", CreatedAt: now,
			ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.txt"}}}},
		{ID: "m3", ParentID: "m2", SessionID: sess.ID, Role: protocol.RoleTool, CreatedAt: now,
			ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "read_file", Content: "file body"}},
		{ID: "m4", ParentID: "m3", SessionID: sess.ID, Role: protocol.RoleAssistant, Content: "done", CreatedAt: now},
	}
	for _, msg := range msgs {
		if err := rt.Store.AppendMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	sess.HeadEventID = "m4"
	if err := rt.Store.UpdateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}

	m.applySession(sess, msgs)
	if len(m.entries) != 4 {
		t.Fatalf("entries = %d, want 4", len(m.entries))
	}
	kinds := make([]entryKind, len(m.entries))
	for i, e := range m.entries {
		kinds[i] = e.kind
	}
	want := []entryKind{entryUser, entryThinking, entryTool, entryAssistant}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("entry %d kind = %v, want %v", i, kinds[i], want[i])
		}
	}
	if got := m.entries[2].text; !strings.Contains(got, "file body") {
		t.Fatalf("tool result = %q", got)
	}
}

func TestCmdNameNewAndResume(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	sess, err := rt.NewSession(ctx, "original")
	if err != nil {
		t.Fatal(err)
	}
	m.sessionID = sess.ID
	m.cmdName("renamed")
	got, err := rt.Store.GetSession(ctx, sess.ID)
	if err != nil || got.Title != "renamed" {
		t.Fatalf("renamed session = %q, %v", got.Title, err)
	}

	m.cmdNew()
	if m.sessionID == sess.ID {
		t.Fatal("new session reused the old id")
	}
	newID := m.sessionID
	if len(m.entries) != 1 || m.entries[0].kind != entryNotice {
		t.Fatalf("new session entries = %+v", m.entries)
	}

	m.cmdResume(sess.ID)
	if m.sessionID != sess.ID {
		t.Fatalf("resume id = %q, want %q", m.sessionID, sess.ID)
	}
	m.cmdResume(newID)
	if m.sessionID != newID {
		t.Fatalf("second resume id = %q, want %q", m.sessionID, newID)
	}
}

func TestCmdCopyCodeAndTools(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.entries = append(m.entries, entry{kind: entryAssistant, text: "before\n```go\nfmt.Println(1)\n```\nafter"})
	m.cmdCopy("code")
	if m.nextCmd == nil {
		t.Fatal("copy did not schedule a clipboard command")
	}
	if got := lastCodeBlock(m.entries[0].text); got != "fmt.Println(1)" {
		t.Fatalf("code block = %q", got)
	}
	m.entries = nil
	m.cmdCopy("")
	if m.nextCmd == nil {
		t.Fatal("empty copy should schedule a toast expiry command")
	}
	if len(m.entries) != 0 {
		t.Fatalf("empty copy entered the transcript: %+v", m.entries)
	}
	if m.toast != "Nothing to copy" {
		t.Fatalf("empty copy toast = %q", m.toast)
	}

	m.cmdTools("")
	if len(m.entries) == 0 || m.entries[len(m.entries)-1].kind != entryRaw {
		t.Fatal("tools output missing")
	}
}

func TestToolsToggleSessionScope(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.cmdTools("-grep")
	if !m.disabledTools["grep"] {
		t.Fatal("grep not disabled")
	}
	allowed := m.allowedTools()
	if slices.Contains(allowed, "grep") || !slices.Contains(allowed, "read_file") {
		t.Fatalf("allowed tools = %v", allowed)
	}
	m.cmdTools("+grep")
	if m.disabledTools["grep"] {
		t.Fatal("grep not re-enabled")
	}
	m.cmdTools("-grep,-glob")
	if !m.disabledTools["grep"] || !m.disabledTools["glob"] {
		t.Fatal("multi-toggle failed")
	}
	m.cmdTools("reset")
	if len(m.disabledTools) != 0 {
		t.Fatalf("reset left %v", m.disabledTools)
	}
}

func TestTasksAndAgentsEmptyState(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.cmdTasks("")
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "No background jobs") {
		t.Fatalf("tasks notice missing: %+v", m.entries)
	}
	m.cmdAgents("")
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "No child agents") {
		t.Fatalf("agents notice missing: %+v", m.entries)
	}
}

func TestPickerFilterAndTrustStatus(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.openPicker("test", []pickerItem{
		{label: "one", desc: "first"},
		{label: "two", desc: "second"},
	}, nil)
	m.picker.filter = "two"
	items := m.filteredPickerItems()
	if len(items) != 1 || items[0].label != "two" {
		t.Fatalf("filtered items = %+v", items)
	}
	m.closePicker()
	m.cmdTrust("status")
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "Workspace") {
		t.Fatalf("trust status missing: %+v", m.entries)
	}
}

func TestAgentStatusRequiresTerminalTrace(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	child, err := rt.EnsureSession(t.Context(), "child", "child", m.sessionID, "general")
	if err != nil {
		t.Fatal(err)
	}
	if status := m.agentInfo(child).Status; status != "interrupted" {
		t.Fatal(status)
	}
	for _, tc := range []struct {
		reason protocol.StopReason
		want   string
	}{{"end_turn", "completed"}, {"error", "failed"}, {"cancelled", "cancelled"}, {"cost_limit", "cost_limit"}} {
		if err := rt.Store.SaveTrace(t.Context(), protocol.TurnTrace{TurnID: tc.want, SessionID: child.ID, StopReason: tc.reason}); err != nil {
			t.Fatal(err)
		}
		if got := m.agentInfo(child).Status; got != tc.want {
			t.Fatalf("status %q want %q", got, tc.want)
		}
	}
}

func TestResumePickerShowsPromptPreviewAndMetadata(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	generic, err := rt.NewSession(ctx, "CLI Session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := rt.Store.AppendMessage(ctx, protocol.Message{
		ID: "u1", SessionID: generic.ID, Role: protocol.RoleUser,
		Content: "修复 resume 候选列表没有用户输入的问题\n第二行", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Store.AppendMessage(ctx, protocol.Message{
		ID: "a1", ParentID: "u1", SessionID: generic.ID, Role: protocol.RoleAssistant,
		Content: "done", CreatedAt: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	named, err := rt.NewSession(ctx, "Custom titled session")
	if err != nil {
		t.Fatal(err)
	}

	m.cmdResume("")
	if m.picker == nil || len(m.picker.items) < 2 {
		t.Fatalf("resume picker = %+v", m.picker)
	}
	itemIndex := func(id string) int {
		for i, item := range m.picker.items {
			if item.value == id {
				return i
			}
		}
		return -1
	}
	idx := itemIndex(generic.ID)
	if idx < 0 {
		t.Fatalf("generic session missing from picker: %+v", m.picker.items)
	}
	item := m.picker.items[idx]
	if !strings.Contains(item.label, "修复 resume 候选列表") || strings.Contains(item.label, "CLI Session") {
		t.Fatalf("placeholder title was not replaced by prompt preview: %+v", item)
	}
	wantMeta := strings.Join([]string{
		now.Local().Format("2006-01-02 15:04"),
		"2 msgs",
		shortenPath(rt.Config.Workspace, 24),
		shortID(generic.ID),
	}, " · ")
	if item.meta != wantMeta {
		t.Fatalf("resume item metadata = %q, want %q", item.meta, wantMeta)
	}
	if namedIdx := itemIndex(named.ID); namedIdx < 0 || m.picker.items[namedIdx].label != "Custom titled session" {
		t.Fatalf("custom title not preserved: %+v", m.picker.items)
	}

	m.picker.filter = "候选列表"
	filtered := m.filteredPickerItems()
	if len(filtered) != 1 || filtered[0].value != generic.ID {
		t.Fatalf("filter on user prompt failed: %+v", filtered)
	}
	m.picker.filter = ""
	plain := xansi.Strip(m.pickerView(m.width, m.height))
	if !strings.Contains(plain, "修复 resume 候选列表没有用户输入的问题") || !strings.Contains(plain, shortID(generic.ID)) {
		t.Fatalf("picker view missing prompt preview or session id:\n%s", plain)
	}
}

func TestResumePickerSelectionReplaysHistory(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	sess, err := rt.NewSession(ctx, "CLI Session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, msg := range []protocol.Message{
		{ID: "h1", SessionID: sess.ID, Role: protocol.RoleUser, Content: "replay this history", CreatedAt: now},
		{ID: "h2", ParentID: "h1", SessionID: sess.ID, Role: protocol.RoleAssistant, Content: "history replayed", CreatedAt: now.Add(time.Second)},
	} {
		if err := rt.Store.AppendMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	m.cmdResume("")
	if m.picker == nil {
		t.Fatal("resume picker did not open")
	}
	var item pickerItem
	for _, candidate := range m.picker.items {
		if candidate.value == sess.ID {
			item = candidate
			break
		}
	}
	if item.value != sess.ID || m.picker.onSelect == nil {
		t.Fatalf("resume item missing: %+v", item)
	}
	selectItem := m.picker.onSelect
	m.closePicker()
	_ = selectItem(item)
	plain := xansi.Strip(strings.Join(renderEntries(m.entries, m.contentWidth(), true), "\n"))
	if !strings.Contains(plain, "replay this history") || !strings.Contains(plain, "history replayed") {
		t.Fatalf("resumed history not replayed into TUI:\n%s", plain)
	}
}

func TestResumeAllWorkspacesAndCtrlAToggle(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	now := time.Now().UTC()
	otherWS := t.TempDir()
	foreign := protocol.Session{
		ID:        "sess-foreign-1",
		Title:     "Foreign workspace session",
		Workspace: otherWS,
		Provider:  "deepseek",
		Model:     "deepseek-flash",
		CreatedAt: now,
		UpdatedAt: now.Add(time.Minute),
	}
	if err := rt.Store.CreateSession(ctx, foreign); err != nil {
		t.Fatal(err)
	}

	// Default /resume only lists current workspace.
	m.cmdResume("")
	if m.picker == nil {
		t.Fatal("expected resume picker")
	}
	for _, it := range m.picker.items {
		if it.value == foreign.ID {
			t.Fatal("default /resume must not include foreign workspace session")
		}
	}

	// Ctrl+A toggles to all workspaces and reveals foreign session.
	m.Update(tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl})
	if !strings.Contains(m.picker.title, "all workspaces") {
		t.Fatalf("picker title after Ctrl+A = %q", m.picker.title)
	}
	var foreignItem pickerItem
	for _, it := range m.picker.items {
		if it.value == foreign.ID {
			foreignItem = it
			break
		}
	}
	if foreignItem.value != foreign.ID {
		t.Fatalf("foreign session not shown after Ctrl+A: %+v", m.picker.items)
	}

	// Ctrl+A again toggles back to current workspace.
	m.Update(tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl})
	if strings.Contains(m.picker.title, "all workspaces") {
		t.Fatalf("picker title after second Ctrl+A = %q", m.picker.title)
	}

	// /resume --all opens directly in all-workspaces mode.
	m.closePicker()
	m.cmdResume("--all")
	if m.picker == nil || !strings.Contains(m.picker.title, "all workspaces") {
		t.Fatalf("expected /resume --all picker, got %+v", m.picker)
	}
	// Selecting a cross-workspace session emits a notice with cd + mote --session command.
	cmd := m.picker.onSelect(foreignItem)
	if cmd == nil {
		t.Fatal("expected clipboard copy command for cross-workspace resume")
	}
	last := m.entries[len(m.entries)-1].text
	if !strings.Contains(last, "mote --session "+foreign.ID) || !strings.Contains(last, otherWS) {
		t.Fatalf("unexpected cross-workspace resume notice: %q", last)
	}
}
