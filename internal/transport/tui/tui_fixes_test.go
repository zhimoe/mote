package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestPickerDoesNotStarveEvents(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.busy = true
	m.openPicker("Subagents", []pickerItem{{label: "a1", value: "a1"}}, nil)

	// Window resize while picker is open must still update dimensions.
	m.Update(tea.WindowSizeMsg{Width: 110, Height: 36})
	if m.width != 110 || m.height != 36 {
		t.Fatalf("resize dropped while picker open: %dx%d", m.width, m.height)
	}

	// Stream events and turnDoneMsg must still be processed and re-arm waitEvent.
	_, cmd := m.Update(eventMsg{Type: protocol.EventTextDelta, Payload: protocol.TextPayload("hello")})
	if cmd == nil || m.streamBuf.String() != "hello" {
		t.Fatalf("event dropped while picker open: cmd=%v buf=%q", cmd, m.streamBuf.String())
	}
	_, doneCmd := m.Update(turnDoneMsg{trace: protocol.TurnTrace{StopReason: "end_turn"}})
	if doneCmd == nil || m.busy {
		t.Fatalf("turnDone dropped while picker open: cmd=%v busy=%v", doneCmd, m.busy)
	}
	if m.picker == nil {
		t.Fatal("picker should remain open until user closes it")
	}
}

func TestStructuredAskQuestionFlow(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	replies := make(chan protocol.AskResponse, 2)
	req := protocol.AskRequest{
		ID:       "ask1",
		Question: "Pick format",
		Options:  []string{"JSON", "YAML"},
	}
	m.Update(askPromptMsg{req: req, reply: replies})
	if m.askUI == nil {
		t.Fatal("expected askUI to be initialized")
	}
	plain := xansi.Strip(m.View().Content)
	if !strings.Contains(plain, "JSON") || !strings.Contains(plain, "YAML") {
		t.Fatalf("ask modal missing options:\n%s", plain)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(replies) != 1 {
		t.Fatalf("expected 1 reply, got %d", len(replies))
	}
	if got := (<-replies).Answer; got != "YAML" {
		t.Fatalf("selected answer = %q, want YAML", got)
	}

	// Esc cancels the question cleanly with Cancelled=true instead of killing turn.
	m.Update(askPromptMsg{req: req, reply: replies})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if len(replies) != 1 || !(<-replies).Cancelled || m.askUI != nil {
		t.Fatal("Esc did not send Cancelled ask response")
	}
}

func TestEnterAcceptsAutocompleteAndSubdirSpaceQuoting(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ws := rt.Config.Workspace
	if err := os.MkdirAll(filepath.Join(ws, "src", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "my file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "pkg", "deep.go"), []byte("package pkg"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Enter on partial slash command completes instead of submitting Unknown command.
	m.input.SetValue("/mod")
	m.updateAutocomplete()
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.input.Value(); got != "/model " {
		t.Fatalf("Enter on /mod = %q, want %q", got, "/model ")
	}

	// Exact slash command /mode must beat prefix match /model on Tab and Enter.
	m.input.SetValue("/mode")
	m.updateAutocomplete()
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "/mode " {
		t.Fatalf("Tab on /mode = %q, want %q", got, "/mode ")
	}
	_, origModel := rt.Engine.SessionModel(m.sessionID)
	m.input.SetValue("/mode yolo")
	m.updateAutocomplete()
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := rt.Policy.SessionMode(m.sessionID); got != "yolo" {
		t.Fatalf("after /mode yolo, mode = %q, want yolo", got)
	}
	if _, gotModel := rt.Engine.SessionModel(m.sessionID); gotModel != origModel {
		t.Fatalf("model changed unexpectedly from %q to %q", origModel, gotModel)
	}

	// Enter on bare /mode executes /mode rather than completing to /model.
	m.input.SetValue("/mode")
	m.updateAutocomplete()
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.input.Value(); got != "" {
		t.Fatalf("Enter on /mode left input = %q, want empty (executed)", got)
	}
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "Current mode: yolo") {
		t.Fatalf("Enter on /mode did not display current mode: %+v", m.entries)
	}

	// /mode works while busy instead of being sent as a steer prompt.
	m.busy = true
	m.input.SetValue("/mode auto")
	m.updateAutocomplete()
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := rt.Policy.SessionMode(m.sessionID); got != "auto" {
		t.Fatalf("busy /mode auto set mode = %q, want auto", got)
	}
	if cmd == nil {
		t.Fatal("busy /mode auto should return toast cmd")
	}
	m.busy = false

	// Subdirectory file with spaces must quote the entire path (@"src/my file.txt" ).
	m.input.SetValue("open @src/my")
	m.updateAutocomplete()
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.input.Value(); got != `open @"src/my file.txt" ` {
		t.Fatalf("subdir spaced completion = %q", got)
	}

	// Recursive root search finds nested files like @deep -> @src/pkg/deep.go.
	m.input.SetValue("read @deep")
	m.updateAutocomplete()
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "read @src/pkg/deep.go " {
		t.Fatalf("recursive completion = %q", got)
	}

	// Backslash path prefix (Windows style) must not drop directory prefix.
	m.input.SetValue(`read @src\pkg\de`)
	m.updateAutocomplete()
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "read @src/pkg/deep.go " {
		t.Fatalf("backslash completion = %q", got)
	}
}

func TestCtrlCClearsDraftAndApprovalFeedback(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.input.SetValue("draft text")
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.input.Value() != "" {
		t.Fatalf("first Ctrl+C should clear the draft: %q", m.input.Value())
	}
	if cmd == nil || m.toast == "" || m.quitArmedAt.IsZero() {
		t.Fatalf("first Ctrl+C should arm quit with a toast: cmd=%v toast=%q", cmd, m.toast)
	}
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("second Ctrl+C on empty input should quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("second Ctrl+C did not schedule tea.Quit")
	}

	// Even with an empty input the first Ctrl+C must only arm quitting.
	empty, _ := newTestModel(t, "fixture-key")
	_, cmd = empty.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil || empty.quitArmedAt.IsZero() {
		t.Fatalf("first Ctrl+C on empty input quit immediately: cmd=%v", cmd)
	}
	_, cmd = empty.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("second Ctrl+C on empty input did not schedule a command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("second Ctrl+C on empty input did not quit")
	}

	// Approval modal renders reason and supports [f] deny with feedback.
	replies := make(chan protocol.ApprovalDecision, 1)
	m.Update(approvalPromptMsg{
		reply: replies,
		req: protocol.ApprovalRequest{
			ToolName:  "edit_file",
			RiskLevel: "write",
			Reason:    "explicit ask rule",
			Diff:      "--- a.txt\n+++ a.txt\n@@ -1 +1 @@\n-old\n+new\n",
		},
	})
	plain := xansi.Strip(m.View().Content)
	if !strings.Contains(plain, "explicit ask rule") || !strings.Contains(plain, "+new") {
		t.Fatalf("approval modal missing reason/diff:\n%s", plain)
	}
	m.Update(tea.KeyPressMsg{Code: 'f', Text: "f"})
	m.input.SetValue("use a different name")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(replies) != 1 {
		t.Fatal("missing feedback denial reply")
	}
	dec := <-replies
	if dec.Approved || dec.Reason != "use a different name" {
		t.Fatalf("unexpected feedback decision: %+v", dec)
	}
}

func TestCtrlTTogglesThoughtsAndModeCycleAndModelPicker(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	rt.Config.ShowThoughts = false
	m.thinkBuf.WriteString("hidden thought")
	m.flushThinking()
	if len(m.entries) != 1 || m.entries[0].kind != entryThinking {
		t.Fatalf("thinking entry should be retained even when ShowThoughts=false: %+v", m.entries)
	}
	if lines := m.entries[0].render(m.contentWidth(), false); len(lines) != 0 {
		t.Fatalf("expected hidden thought when ShowThoughts=false, got %v", lines)
	}
	m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	if !rt.Config.ShowThoughts {
		t.Fatal("Ctrl+T did not toggle ShowThoughts on")
	}
	if lines := m.entries[0].render(m.contentWidth(), true); len(lines) == 0 {
		t.Fatal("thought entry did not re-render after Ctrl+T")
	}

	// Shift+Tab cycles mode.
	before := rt.Policy.SessionMode(m.sessionID)
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if after := rt.Policy.SessionMode(m.sessionID); after == before {
		t.Fatalf("Shift+Tab did not change mode (stayed %q)", after)
	}

	// /model opens interactive model picker.
	m.handleSlash("/model")
	if m.picker == nil || len(m.picker.items) == 0 {
		t.Fatalf("expected /model to open model picker, got %+v", m.picker)
	}
}

func TestBackslashEnterInsertsNewline(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.input.SetValue(`first\`)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.busy {
		t.Fatal("trailing backslash + Enter should insert newline, not submit")
	}
	if got := m.input.Value(); got != "first\n" {
		t.Fatalf("backslash continuation value = %q, want %q", got, "first\n")
	}
}

func TestEnterBlockedDuringAsyncOp(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.asyncOp = "Compacting conversation"
	m.input.SetValue("hello")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected a wait toast while an async operation is active")
	}
	if m.busy {
		t.Fatal("turn started while an async operation was active")
	}
	if got := m.input.Value(); got != "hello" {
		t.Fatalf("input was cleared while the async operation was active: %q", got)
	}
	if !strings.Contains(m.toast, "Wait for") {
		t.Fatalf("wait toast = %q", m.toast)
	}
}

func TestEscCancelsAsyncOp(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.asyncOp = "Reloading extensions"
	m.asyncCancel = cancel
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	select {
	case <-ctx.Done():
	default:
		t.Fatal("Esc did not cancel the async operation")
	}
	if !m.asyncCancelled {
		t.Fatal("async cancellation was not recorded")
	}
	if !strings.Contains(m.toast, "Cancelling") {
		t.Fatalf("cancel toast = %q", m.toast)
	}
}
