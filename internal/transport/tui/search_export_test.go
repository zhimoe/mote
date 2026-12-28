package tui

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

func TestSearchAndExport(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	sess, err := rt.NewSession(ctx, "searchable")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	secret := "sk-" + strings.Repeat("z", 32)
	msgs := []protocol.Message{
		{ID: "m1", SessionID: sess.ID, Role: protocol.RoleUser, Content: "hello world " + secret, CreatedAt: now},
		{ID: "m2", ParentID: "m1", SessionID: sess.ID, Role: protocol.RoleAssistant, Content: "the answer is 42 " + secret, CreatedAt: now},
	}
	for _, msg := range msgs {
		if err := rt.Store.AppendMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	sess.HeadEventID = "m2"
	if err := rt.Store.UpdateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	m.sessionID = sess.ID

	m.cmdSearch("hello")
	if m.picker == nil || len(m.picker.items) != 1 {
		t.Fatalf("search picker = %+v", m.picker)
	}
	item := m.picker.items[0]
	if m.picker.onSelect != nil {
		_ = m.picker.onSelect(item)
	}
	if len(m.entries) == 0 || !strings.Contains(strings.Join(m.entries[len(m.entries)-1].lines, "\n"), "hello") {
		t.Fatalf("search result missing: %+v", m.entries)
	}

	m.cmdExport("out.md")
	data, err := os.ReadFile(filepath.Join(rt.Config.Workspace, "out.md"))
	if err != nil || !strings.Contains(string(data), "hello world") || !strings.Contains(string(data), "the answer is 42") || strings.Contains(string(data), secret) {
		t.Fatalf("markdown export = %q, %v", data, err)
	}
	info, err := os.Stat(filepath.Join(rt.Config.Workspace, "out.md"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected regular export file: %v, %v", info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("export mode = %o, want 0600", info.Mode().Perm())
	}
	m.cmdExport("out.jsonl")
	if data, err := os.ReadFile(filepath.Join(rt.Config.Workspace, "out.jsonl")); err != nil || !strings.Contains(string(data), `"type":"session"`) || strings.Contains(string(data), secret) {
		t.Fatalf("jsonl export = %q, %v", data, err)
	}
	m.cmdExport("out.html")
	if data, err := os.ReadFile(filepath.Join(rt.Config.Workspace, "out.html")); err != nil || !strings.Contains(string(data), "<html>") || strings.Contains(string(data), secret) {
		t.Fatalf("html export = %q, %v", data, err)
	}
	m.cmdExport("../escape.md")
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "inside the workspace") {
		t.Fatalf("traversal guard missing: %+v", m.entries[len(m.entries)-1])
	}
}

func TestSearchMatchesToolOutputAndAllTerms(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	ctx := t.Context()
	sess, err := rt.NewSession(ctx, "search-tool")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	msgs := []protocol.Message{
		{ID: "t1", SessionID: sess.ID, Role: protocol.RoleUser, Content: "alpha beta", CreatedAt: now},
		{ID: "t2", ParentID: "t1", SessionID: sess.ID, Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "run", Content: "needle in tool output"}, CreatedAt: now.Add(time.Second)},
	}
	for _, msg := range msgs {
		if err := rt.Store.AppendMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	m.sessionID = sess.ID

	m.cmdSearch("needle output")
	if m.picker == nil || len(m.picker.items) != 1 || !strings.Contains(m.picker.items[0].label, "[tool]") {
		t.Fatalf("tool output search picker = %+v", m.picker)
	}
	m.closePicker()
	m.cmdSearch("alpha needle")
	if m.picker != nil {
		t.Fatal("search across messages returned hits")
	}
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].text, "No matches") {
		t.Fatalf("missing no-match notice: %+v", m.entries)
	}
}
