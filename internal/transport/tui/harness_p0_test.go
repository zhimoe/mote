package tui

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestPersistentInputHistoryAndSearch(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	if m.historyPath == "" {
		t.Fatal("history path not configured")
	}
	m.rememberInput("first prompt")
	m.rememberInput("second prompt with target")
	m.rememberInput("Bearer super-secret-token")
	data, err := os.ReadFile(m.historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "first prompt") || strings.Contains(string(data), "super-secret-token") {
		t.Fatalf("history file content unexpected: %s", data)
	}
	info, err := os.Stat(m.historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("history permissions = %v err=%v", info.Mode().Perm(), err)
	}
	// A new model over the same workspace data directory reloads history.
	m2 := newModel(t.Context(), rt, m.sessionID)
	if len(m2.history) != 2 || m2.history[0] != "first prompt" {
		t.Fatalf("reloaded history = %q", m2.history)
	}

	// Ctrl+R opens incremental reverse search preserving the current draft.
	m.input.SetValue("draft stays")
	m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	if m.historySearch == nil {
		t.Fatal("Ctrl+R did not open history search")
	}
	for _, r := range "target" {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if len(m.historySearch.matches) != 1 || m.historySearch.matches[0] != "second prompt with target" {
		t.Fatalf("search matches = %q", m.historySearch.matches)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.historySearch != nil || m.input.Value() != "draft stays" {
		t.Fatalf("Esc changed draft/search: search=%v input=%q", m.historySearch, m.input.Value())
	}
	m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	for _, r := range "target" {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.historySearch != nil || m.input.Value() != "second prompt with target" {
		t.Fatalf("Enter did not apply match: search=%v input=%q", m.historySearch, m.input.Value())
	}

	// Large histories stay responsive and searchable.
	m.history = make([]string, 10000)
	for i := range m.history {
		m.history[i] = "entry"
	}
	m.history[777] = "needle"
	m.openHistorySearch()
	m.historySearch.query = "needle"
	m.updateHistoryMatches()
	if len(m.historySearch.matches) != 1 || m.historySearch.matches[0] != "needle" {
		t.Fatalf("large history matches = %d", len(m.historySearch.matches))
	}
}

func TestExternalEditorHelpersAndResults(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"vim", []string{"vim"}},
		{"code --wait", []string{"code", "--wait"}},
		{`"/Applications/Visual Studio Code.app/bin/code" --wait`, []string{"/Applications/Visual Studio Code.app/bin/code", "--wait"}},
		{"'my editor' -w", []string{"my editor", "-w"}},
	}
	for _, tc := range cases {
		got, err := splitEditorCommand(tc.raw)
		if err != nil || strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Fatalf("splitEditorCommand(%q) = %q err=%v, want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := splitEditorCommand(`"unterminated`); err == nil {
		t.Fatal("expected unterminated quote error")
	}

	m, rt := newTestModel(t, "fixture-key")
	dir := filepath.Join(rt.Config.DataDir, "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "draft-test.md")
	if err := os.WriteFile(path, []byte("edited\ncontent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.input.SetValue("original")
	m.Update(editorFinishedMsg{path: path, original: "original"})
	if m.input.Value() != "edited\ncontent" {
		t.Fatalf("editor result not applied: %q", m.input.Value())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("editor temp file was not removed")
	}
	// Failure keeps the existing draft.
	path2 := filepath.Join(dir, "draft-fail.md")
	if err := os.WriteFile(path2, []byte("should not apply"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.input.SetValue("keep draft")
	m.Update(editorFinishedMsg{path: path2, original: "keep draft", err: os.ErrInvalid})
	if m.input.Value() != "keep draft" {
		t.Fatalf("draft lost on editor failure: %q", m.input.Value())
	}
	// Without VISUAL/EDITOR a clear prompt is shown.
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	m.openExternalEditor()
	if !strings.Contains(m.toast, "$VISUAL") {
		t.Fatalf("missing editor hint toast: %q", m.toast)
	}

	// /plan edit updates the persisted plan draft via external editor completion.
	planPath := filepath.Join(dir, "plan-test.md")
	if err := os.WriteFile(planPath, []byte("1. Inspect schema\n2. Run tests\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.enterPlanMode()
	m.plan.draft = "1. Old plan"
	m.Update(editorFinishedMsg{path: planPath, original: "1. Old plan", target: "plan"})
	if m.plan.draft != "1. Inspect schema\n2. Run tests" {
		t.Fatalf("plan draft not updated from editor: %q", m.plan.draft)
	}
	if _, err := os.Stat(planPath); !os.IsNotExist(err) {
		t.Fatal("plan editor temp file was not removed")
	}

	// Detached background subagent approvals survive foreground turnDoneMsg and deny cleanly on Ctrl+C while idle.
	replyCh := make(chan protocol.ApprovalDecision, 1)
	m.busy = true
	m.Update(approvalPromptMsg{
		req:             protocol.ApprovalRequest{ID: "bg-1", ToolName: "run_command", Reason: "[background general #sub1] outside workspace"},
		reply:           replyCh,
		detached:        true,
		parentSessionID: m.sessionID,
	})
	m.Update(turnDoneMsg{trace: protocol.TurnTrace{StopReason: "end_turn"}})
	if m.pendingApproval == nil || !m.pendingApproval.detached {
		t.Fatal("detached background approval should survive foreground turnDoneMsg")
	}
	m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	select {
	case dec := <-replyCh:
		if dec.Approved {
			t.Fatal("expected Ctrl+C on idle detached approval modal to deny")
		}
	default:
		t.Fatal("expected Ctrl+C to send denial reply to detached approval channel")
	}
}

func assertOverlayWidth(t *testing.T, m *model) {
	t.Helper()
	v := m.View()
	lines := strings.Split(v.Content, "\n")
	if len(lines) != m.height {
		t.Fatalf("overlay rows = %d, want %d", len(lines), m.height)
	}
	for i, line := range lines {
		if w := lipgloss.Width(line); w > m.contentWidth() {
			t.Fatalf("overlay row %d width %d exceeds %d: %q", i, w, m.contentWidth(), xansi.Strip(line))
		}
	}
}

func TestTranscriptFrozenNarrowAndSearch(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.addUserMessage("first user prompt")
	m.appendEntry(entry{kind: entryAssistant, text: "assistant answer with keyword"})
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "a.go", text: "tool output"})
	m.addUserMessage("second user prompt")
	m.handleSlash("/transcript")
	if m.transcript == nil {
		t.Fatal("/transcript did not open")
	}
	frozenEntries := len(m.transcript.entries)
	frozenLines := len(m.transcript.lines)
	// Streaming updates after opening must not change the frozen view.
	m.appendEntry(entry{kind: entryAssistant, text: "late streamed text"})
	if len(m.transcript.entries) != frozenEntries || len(m.transcript.lines) != frozenLines {
		t.Fatal("transcript view was not frozen")
	}
	plain := xansi.Strip(m.View().Content)
	if !strings.Contains(plain, "Transcript (frozen)") || !strings.Contains(plain, "first user prompt") {
		t.Fatalf("transcript view missing content:\n%s", plain)
	}
	assertOverlayWidth(t, m)
	for _, size := range []struct{ w, h int }{{40, 20}, {24, 12}} {
		m.width, m.height = size.w, size.h
		m.layout()
		assertOverlayWidth(t, m)
	}
	m.width, m.height = 100, 30
	m.layout()
	// Search inside transcript jumps to matching entries.
	m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	if !m.transcript.searching {
		t.Fatal("transcript search did not open")
	}
	for _, r := range "keyword" {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.transcript.matches) == 0 {
		t.Fatal("transcript search found no matches")
	}
	// User-message jump keys and closing.
	before := m.transcript.top
	m.Update(tea.KeyPressMsg{Code: ']', Text: "]"})
	_ = before
	m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl}) // ignored in transcript unless close
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.transcript != nil {
		t.Fatal("Esc did not close transcript")
	}
}

func TestSettingsCancelAndSave(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	origMode := rt.Policy.SessionMode(m.sessionID)
	m.handleSlash("/settings")
	if m.settings == nil {
		t.Fatal("/settings did not open")
	}
	if !strings.Contains(xansi.Strip(m.View().Content), "Settings") {
		t.Fatal("settings view missing")
	}
	// Change draft mode then cancel: nothing is written.
	m.settings.index = 2
	m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	if m.settings.draft.mode == origMode {
		t.Fatal("mode draft did not change")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.settings != nil {
		t.Fatal("Esc did not cancel settings")
	}
	if got := rt.Policy.SessionMode(m.sessionID); got != origMode {
		t.Fatalf("cancel changed mode: %q -> %q", origMode, got)
	}
	if _, err := os.Stat(uiPrefsPath(rt.Config.DataDir)); !os.IsNotExist(err) {
		t.Fatal("cancel wrote ui.json")
	}
	// Save mode, theme and history toggle.
	defer applyThemeName("dark")
	m.handleSlash("/settings")
	m.settings.index = 2
	m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	m.settings.index = 5
	m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	m.settings.index = 6
	m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	m.Update(tea.KeyPressMsg{Code: 's', Text: "s"})
	if m.settings != nil {
		t.Fatal("save did not close settings")
	}
	if got := rt.Policy.SessionMode(m.sessionID); got == origMode {
		t.Fatalf("save did not change mode: %q", got)
	}
	prefs := loadUIPrefs(rt.Config.DataDir)
	if prefs.Theme != "light" || !prefs.HistoryDisabled {
		t.Fatalf("saved prefs = %+v", prefs)
	}
	if theme.name != "light" {
		t.Fatalf("theme not applied live: %s", theme.name)
	}
	if os.Getenv("MOTE_THEME") == "" && m.historyPath != "" {
		before, _ := os.ReadFile(m.historyPath)
		m.rememberInput("after disabling history")
		after, _ := os.ReadFile(m.historyPath)
		if string(before) != string(after) {
			t.Fatal("history was written after disabling")
		}
	}
}

func TestQueuePickerEditRemoveAndClear(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	if _, err := rt.QueueSteer(ctx, m.sessionID, "steer one"); err != nil {
		t.Fatal(err)
	}
	follow, err := rt.QueueFollowUp(ctx, m.sessionID, "follow one", nil)
	if err != nil {
		t.Fatal(err)
	}
	m.handleSlash("/queue")
	if m.picker == nil || len(m.picker.items) != 3 {
		t.Fatalf("queue picker items = %d", len(m.picker.items))
	}
	if !strings.Contains(m.picker.title, "revision") {
		t.Fatalf("picker title missing revision: %q", m.picker.title)
	}
	// Select the first item, open actions, choose Edit.
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.picker == nil || m.picker.items[0].label != "Edit" {
		t.Fatalf("action picker missing: %+v", m.picker)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.editingQueueID == "" {
		t.Fatal("edit mode not started")
	}
	m.input.SetValue("steer edited")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.editingQueueID != "" {
		t.Fatal("edit did not finish")
	}
	steering, _, _ := rt.ListQueue(ctx, m.sessionID)
	if len(steering) != 1 || steering[0].Text != "steer edited" {
		t.Fatalf("steer edit not saved: %+v", steering)
	}
	// Remove the follow-up through picker actions.
	m.handleSlash("/queue")
	// Pick the second item (followup): down then enter.
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, followUp, _ := rt.ListQueue(ctx, m.sessionID)
	if len(followUp) != 0 {
		t.Fatalf("follow-up not removed: %+v", followUp)
	}
	_ = follow
	// Clear all remaining items via the clear action + confirmation.
	m.handleSlash("/queue")
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.picker == nil || !strings.Contains(m.picker.title, "Clear all") {
		t.Fatalf("clear confirmation missing: %+v", m.picker)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	steering, followUp, _ = rt.ListQueue(ctx, m.sessionID)
	if len(steering) != 0 || len(followUp) != 0 {
		t.Fatalf("queue not cleared: steering=%d followup=%d", len(steering), len(followUp))
	}
}

func TestApprovalModalShowsProvenanceAndFullscreen(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	replies := make(chan protocol.ApprovalDecision, 1)
	var longDiff strings.Builder
	for i := 0; i < 120; i++ {
		longDiff.WriteString("+line\n")
	}
	m.Update(approvalPromptMsg{
		reply: replies,
		req: protocol.ApprovalRequest{
			ID:        "a1",
			ToolName:  "write_file",
			RiskLevel: "write",
			Reason:    "sensitive file: .env",
			Provenance: protocol.PermissionProvenance{
				Stage:  "sensitive_path",
				Detail: ".env",
			},
			Diff: longDiff.String(),
		},
	})
	plain := xansi.Strip(m.View().Content)
	if !strings.Contains(plain, "Policy stage: sensitive_path") || !strings.Contains(plain, "sensitive file: .env") {
		t.Fatalf("approval modal missing provenance:\n%s", plain)
	}
	m.Update(tea.KeyPressMsg{Code: 'v', Text: "v"})
	if !m.approvalFullscreen {
		t.Fatal("v did not toggle fullscreen")
	}
	if lines := strings.Split(m.View().Content, "\n"); len(lines) != m.height {
		t.Fatalf("fullscreen approval rows = %d", len(lines))
	}
	m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	if m.pendingApproval != nil || m.approvalFullscreen {
		t.Fatal("approval did not resolve cleanly")
	}
	if len(replies) != 1 || (<-replies).Approved {
		t.Fatal("expected denial")
	}
}
