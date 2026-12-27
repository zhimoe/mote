package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestLocalInitReview(t *testing.T) {
	m, rt := newTestModel(t, "")
	path := filepath.Join(rt.Config.Workspace, "AGENTS.md")
	if err := os.WriteFile(filepath.Join(rt.Config.Workspace, "go.mod"), []byte("module demo"), 0644); err != nil {
		t.Fatal(err)
	}
	m.handleSlash("/init")
	if m.initDraft == nil || !strings.Contains(m.initDraft.Preview, "go test ./...") {
		t.Fatalf("preview: %+v", m.entries[len(m.entries)-1])
	}
	m.handleSlash("/init cancel")
	m.handleSlash("/init apply")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created without approval")
	}
	m.handleSlash("/init")
	m.handleSlash("/init apply")
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), "go build ./...") {
		t.Fatalf("apply: %v %+v", err, m.entries[len(m.entries)-1])
	}
	changes, err := rt.ReviewChanges(m.ctx, m.sessionID)
	if err != nil || len(changes) != 1 {
		t.Fatalf("changes: %v %v", changes, err)
	}
	m.handleSlash("/init")
	if m.initDraft != nil {
		t.Fatal("unchanged instructions prompted twice")
	}
	c, err := rt.EstimateContext(m.ctx, m.sessionID, nil)
	if err != nil || c.Conversation != 0 {
		t.Fatalf("local command leaked: %+v %v", c, err)
	}
}

func TestLocalInitProtectExisting(t *testing.T) {
	m, rt := newTestModel(t, "")
	path := filepath.Join(rt.Config.Workspace, "AGENTS.md")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(rt.Config.Workspace, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	write("AGENTS.md", "Keep this")
	write("package.json", `{"scripts":{"test":"secret command"}}`)
	write("pnpm-lock.yaml", "")
	m.handleSlash("/init")
	write("AGENTS.md", "Other edit")
	m.handleSlash("/init apply")
	if read() != "Other edit" || m.entries[len(m.entries)-1].kind != entryError {
		t.Fatal("stale draft accepted")
	}
	m.handleSlash("/init")
	if _, err := rt.SetSessionMode(m.ctx, m.sessionID, "plan"); err != nil {
		t.Fatal(err)
	}
	m.handleSlash("/init apply")
	if read() != "Other edit" || m.entries[len(m.entries)-1].kind != entryError {
		t.Fatal("plan allowed write")
	}
	if _, err := rt.SetSessionMode(m.ctx, m.sessionID, "auto"); err != nil {
		t.Fatal(err)
	}
	m.handleSlash("/init")
	m.handleSlash("/init apply")
	if s := read(); !strings.HasPrefix(s, "Other edit") || !strings.Contains(s, "pnpm run test") || strings.Contains(s, "secret command") {
		t.Fatal(s)
	}
	write("go.mod", "module demo")
	m.handleSlash("/init")
	m.handleSlash("/init apply")
	if s := read(); strings.Count(s, "<!-- mote:init -->") != 1 || !strings.Contains(s, "go test") || !strings.HasPrefix(s, "Other edit") {
		t.Fatal(s)
	}
}

func TestContextSourcesAndCompaction(t *testing.T) {
	m, rt := newTestModel(t, "")
	parent := ""
	for _, msg := range []protocol.Message{
		{ID: "old", Role: protocol.RoleUser, Content: strings.Repeat("x", 40000)},
		{ID: "task", Role: protocol.RoleUser, Content: "task"},
		{ID: "summary", Kind: "compaction", Role: protocol.RoleAssistant, Content: "summary"},
		{ID: "call", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "a", Name: "read_file"}}},
		{ID: "result", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "a", Content: strings.Repeat("z", 400)}},
	} {
		msg.ParentID = parent
		msg.SessionID = m.sessionID
		if err := rt.Store.AppendMessage(m.ctx, msg); err != nil {
			t.Fatal(err)
		}
		parent = msg.ID
	}
	c, err := rt.EstimateContext(m.ctx, m.sessionID, nil)
	if err != nil || c.Conversation <= 0 || c.Conversation >= 10000 || c.Results != 100 || c.Instructions == 0 || c.Definitions == 0 || c.Window == 0 {
		t.Fatalf("%+v %v", c, err)
	}
	m.handleSlash("/context")
	if got := strings.Join(m.entries[len(m.entries)-1].lines, " "); !strings.Contains(got, "/compact") || !strings.Contains(got, "%") {
		t.Fatal(got)
	}
	limited, err := rt.EstimateContext(m.ctx, m.sessionID, []string{"read_file"})
	if err != nil || limited.Definitions >= c.Definitions {
		t.Fatalf("scope ignored: %+v %v", limited, err)
	}
	c.Window = 0
	if got := strings.Join(contextLines(c), " "); strings.Contains(got, "%") || !strings.Contains(got, "unknown") {
		t.Fatal(got)
	}
}

func TestGroupedHelp(t *testing.T) {
	help := func(q string) string { return xansi.Strip(strings.Join(helpLines(88, q, slashCommands), "\n")) }
	all := help("")
	for _, c := range slashCommands {
		if !strings.Contains(all, "/"+c.name+" ") || !strings.Contains(help(c.name), commandLabel(c)) {
			t.Errorf("missing %s", c.name)
		}
	}
	if s := help("coding"); !strings.Contains(s, "/init [apply|cancel]") || strings.Contains(s, "/resume") {
		t.Fatal(s)
	}
	if !strings.Contains(help("/resume"), "/resume [id]") || !strings.Contains(help("unknown"), "Unknown topic") {
		t.Fatal("topic lookup failed")
	}
}

func TestInitPrefersProjectCheck(t *testing.T) {
	m, rt := newTestModel(t, "")
	root := rt.Config.Workspace
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"go.mod": "module demo", "scripts/check-fast.sh": "#!/bin/sh\ntouch ran\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0755); err != nil {
			t.Fatal(err)
		}
	}
	m.handleSlash("/init")
	if m.initDraft == nil || strings.Count(m.initDraft.Preview, "scripts/check-fast.sh") != 1 || strings.Contains(m.initDraft.Preview, "go test ./...") {
		t.Fatalf("unexpected draft: %+v", m.initDraft)
	}
	if _, err := os.Stat(filepath.Join(root, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected script output: %v", err)
	}
}
