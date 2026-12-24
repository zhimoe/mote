package tui

import (
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestConsecutiveToolsRenderAsGroup(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width, m.height = 120, 30
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "a.go", text: "package a", meta: "12ms", durationMS: 12})
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "b.go", text: "package b", meta: "8ms", durationMS: 8})
	m.appendEntry(entry{kind: entryTool, title: "grep", detail: "foo", text: "a.go:1:foo", meta: "5ms", durationMS: 5})
	m.refreshViewport(true)

	collapsed := xansi.Strip(m.vp.GetContent())
	for _, want := range []string{"Explored 2 files, 1 search", "(a.go, b.go +1)", "25ms", "Ctrl+O to expand"} {
		if !strings.Contains(collapsed, want) {
			t.Fatalf("collapsed group missing %q:\n%s", want, collapsed)
		}
	}
	for _, hidden := range []string{"package a", "a.go:1:foo", "read_file"} {
		if strings.Contains(collapsed, hidden) {
			t.Fatalf("collapsed group leaked %q:\n%s", hidden, collapsed)
		}
	}

	m.toggleLatestCollapse()
	expanded := xansi.Strip(m.vp.GetContent())
	for _, want := range []string{"read_file", "a.go", "grep", "package a", "package b", "a.go:1:foo", "Ctrl+O to collapse"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded group missing %q:\n%s", want, expanded)
		}
	}

	m.toggleLatestCollapse()
	if again := xansi.Strip(m.vp.GetContent()); strings.Contains(again, "package a") {
		t.Fatalf("group did not collapse:\n%s", again)
	}
}

func TestHistoryRestoresThoughtsAndGroupedTools(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width, m.height = 160, 30
	msgs := []protocol.Message{
		{ID: "u1", Role: protocol.RoleUser, Content: "inspect the code"},
		{ID: "a1", Role: protocol.RoleAssistant, Thinking: "Let me inspect main.go before editing.\nThe entry point is small.", ToolCalls: []protocol.ToolCall{
			{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "main.go"}},
			{ID: "c2", Name: "grep", Arguments: map[string]any{"pattern": "main", "path": "."}},
			{ID: "c3", Name: "run_command", Arguments: map[string]any{"command": "go test ./..."}},
		}},
		{ID: "t1", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "read_file", Content: "package main", DurationMS: 10}},
		{ID: "t2", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c2", Name: "grep", Content: "main.go:1: package main", DurationMS: 20}},
		{ID: "t3", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c3", Name: "run_command", Content: "ok example", DurationMS: 30}},
		{ID: "a2", Role: protocol.RoleAssistant, Content: "Looks good."},
	}
	sess := protocol.Session{ID: m.sessionID, Workspace: m.rt.Config.Workspace}
	m.applySession(sess, msgs)

	content := xansi.Strip(m.vp.GetContent())
	for _, want := range []string{
		"Thought, searched for 1 pattern, read 1 file, ran 1 shell command",
		"Let me inspect main.go",
		"Explored 1 file, 1 search (main.go, main in .)",
		"Ran 1 command (go test ./...)",
		"30ms",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("history view missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "package main") {
		t.Fatalf("history tool output should start collapsed:\n%s", content)
	}

	m.setCollapseAll(true)
	expanded := xansi.Strip(m.vp.GetContent())
	for _, want := range []string{"package main", "main.go:1: package main", "ok example"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded history missing %q:\n%s", want, expanded)
		}
	}
}

func TestCyclePermissionModeOnlyAutoAndYolo(t *testing.T) {
	m, rt := newTestModel(t, "fixture-key")
	if got := rt.Policy.SessionMode(m.sessionID); got != "auto" {
		t.Fatalf("default session mode = %q, want auto", got)
	}
	m.cyclePermissionMode()
	if got := rt.Policy.SessionMode(m.sessionID); got != "yolo" {
		t.Fatalf("cycle 1 = %q, want yolo", got)
	}
	m.cyclePermissionMode()
	if got := rt.Policy.SessionMode(m.sessionID); got != "auto" {
		t.Fatalf("cycle 2 = %q, want auto", got)
	}
	m.handleSlash("/mode turbo")
	if got := rt.Policy.SessionMode(m.sessionID); got != "auto" {
		t.Fatalf("invalid mode changed policy to %q", got)
	}
	last := m.entries[len(m.entries)-1]
	if last.kind != entryError || !strings.Contains(last.text, "invalid permissions.mode") {
		t.Fatalf("expected invalid mode error, got %+v", last)
	}
	m.cyclePermissionMode()
	if got := rt.Policy.SessionMode(m.sessionID); got != "yolo" {
		t.Fatalf("mode after rejected invalid mode = %q, want yolo", got)
	}
}

func TestWebGitMcpAndSilentMetaGrouping(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width, m.height = 140, 40

	// SilentMeta (tool_search) bridges consecutive Explore calls without splitting.
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "a.go", text: "package a", durationMS: 10})
	m.appendEntry(entry{kind: entryTool, title: "tool_search", detail: "web_fetch", text: "found web_fetch", durationMS: 5})
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "b.go", text: "package b", durationMS: 12})

	// Web fetch group with one failure inline (group stays intact).
	m.appendEntry(entry{kind: entryTool, title: "web_fetch", detail: "https://go.dev/doc/effective_go", text: "ok", batchID: "b1", durationMS: 120})
	m.appendEntry(entry{kind: entryTool, title: "web_fetch", detail: "https://pkg.go.dev/net/http", text: "ok", batchID: "b1", durationMS: 300})
	m.appendEntry(entry{kind: entryTool, title: "web_fetch", detail: "https://private.local/secret", text: "blocked by egress policy", isError: true, batchID: "b1", durationMS: 40})

	// Git read-only group followed by outcome-first standalone commit.
	m.appendEntry(entry{kind: entryTool, title: "git_status", detail: "", text: "M a.go", durationMS: 8})
	m.appendEntry(entry{kind: entryTool, title: "git_diff", detail: "", text: "+line", durationMS: 12})
	m.appendEntry(entry{kind: entryTool, title: "git_commit", detail: "feat: polish tui", text: "[main abc1234]", durationMS: 30})

	// MCP grouped by server name.
	m.appendEntry(entry{kind: entryTool, title: "mcp__github__list_prs", detail: "", text: "[]", durationMS: 80})
	m.appendEntry(entry{kind: entryTool, title: "mcp__github__get_issue", detail: "", text: "{}", durationMS: 70})

	// Standalone skill tool (single icon, no stacked double glyph).
	m.appendEntry(entry{kind: entryTool, title: "load_skill", detail: "use-modern-go", text: "loaded", durationMS: 5})

	m.refreshViewport(true)
	content := xansi.Strip(m.vp.GetContent())

	for _, want := range []string{
		"Explored 2 files (a.go, b.go) · 22ms",
		"✗ Fetched 3 pages (go.dev/…/effective_go, pkg.go.dev/…/http +1) · 1 failed · 300ms",
		"⎿ ✗ web_fetch (private.local/secret): blocked by egress policy",
		"✓ Checked git (status, diff) · 20ms",
		"✓ Committed · feat: polish tui",
		"✓ Queried github 2 times (list_prs, get_issue) · 150ms",
		"✓ Loaded skill · use-modern-go",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("transcript missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "tool_search") {
		t.Fatalf("SilentMeta tool_search should be hidden when collapsed:\n%s", content)
	}
	if strings.Contains(content, "◈") || strings.Contains(content, "✓ ✦") {
		t.Fatalf("should not render double icons or ambiguous width glyphs:\n%s", content)
	}
}

func TestParallelRunningProgressAndSubagentTree(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width, m.height = 140, 40

	// Parallel running web fetches (1/3 done).
	m.appendEntry(entry{kind: entryTool, title: "web_fetch", detail: "https://a.example.com", running: false, durationMS: 100})
	m.appendEntry(entry{kind: entryTool, title: "web_fetch", detail: "https://b.example.com", running: true})
	m.appendEntry(entry{kind: entryTool, title: "web_fetch", detail: "https://c.example.com", running: true})

	// Parallel subagent tree (1 done, 1 running).
	m.appendEntry(entry{kind: entryTool, title: "spawn_agent", detail: "Explorer (Inspect router)", text: "found 3 routes", meta: "400ms", durationMS: 400, batchID: "ag1"})
	m.appendEntry(entry{kind: entryTool, title: "spawn_agent", detail: "Reviewer (Audit egress)", text: "Reading 2 files…", running: true, batchID: "ag1"})

	m.refreshViewport(true)
	content := xansi.Strip(m.vp.GetContent())

	for _, want := range []string{
		"Fetching 3 pages (1/3 done) (b.example.com, c.example.com)",
		"Running 2 subagents (1/2 done)",
		"├─ ✓ Explorer (Inspect router) · 400ms · Done",
		"└─ ◌ Reviewer (Audit egress)",
		"⎿ Reading 2 files…",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("parallel/subagent view missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "◈") {
		t.Fatalf("subagent tree must not use ambiguous glyph ◈:\n%s", content)
	}
}

func TestThoughtActivityIncludesWebGitMcpAgents(t *testing.T) {
	var counts activityCounts
	counts.addTool("tool_search")
	counts.addTool("update_plan")
	counts.addTool("web_fetch")
	counts.addTool("web_search")
	counts.addTool("git_status")
	counts.addTool("mcp__github__list_prs")
	counts.addTool("spawn_agent")
	got := counts.summary()
	want := "checked 2 web sources, checked git, queried 1 MCP tool, ran 1 subagent"
	if got != want {
		t.Fatalf("activity summary = %q, want %q", got, want)
	}
}

func TestHeavyTurnAutoRollupAndTwoLevelClickExpand(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width, m.height = 140, 45

	// Build a completed turn with >= 8 collapsed process lines:
	// 2 rounds of thinking + explore + edit + run_command = 8 process lines.
	m.appendEntry(entry{kind: entryUser, text: "fix concurrent token refresh", messageID: "u-heavy"})
	m.appendEntry(entry{kind: entryThinking, text: "round 1 reasoning", meta: "2s"})
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "auth.go", text: "package auth", durationMS: 100})
	m.appendEntry(entry{kind: entryTool, title: "edit_file", detail: "auth.go", text: "+mu.Lock()", durationMS: 150})
	m.appendEntry(entry{kind: entryTool, title: "run_command", detail: "go test ./...", text: "FAIL TestRefresh", isError: true, durationMS: 500})
	m.appendEntry(entry{kind: entryThinking, text: "round 2 reasoning", meta: "3s"})
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "lock.go", text: "package lock", durationMS: 80})
	m.appendEntry(entry{kind: entryTool, title: "edit_file", detail: "auth.go", text: "+defer mu.Unlock()", durationMS: 120})
	m.appendEntry(entry{kind: entryTool, title: "run_command", detail: "go test ./...", text: "ok auth", durationMS: 450})
	m.appendEntry(entry{kind: entryAssistant, text: "Fixed token refresh race and verified tests."})

	m.refreshViewport(true)
	collapsed := xansi.Strip(m.vp.GetContent())
	if !strings.Contains(collapsed, "✧ Worked for 1.4s · read 2 files, ran 2 shell commands, edited 2 files · 1 failed") {
		t.Fatalf("expected rolled-up heavy turn header:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "Explored 1 file (auth.go)") {
		t.Fatalf("inner groups should be hidden inside collapsed turn:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "Fixed token refresh race") {
		t.Fatalf("final assistant message must remain visible:\n%s", collapsed)
	}

	// Level-1 click: find the Worked header line and click it.
	workedLine := -1
	for line, tgt := range m.lineTargets {
		if tgt.kind == clickTurn {
			workedLine = line
			break
		}
	}
	if workedLine < 0 {
		t.Fatalf("missing clickTurn target in lineTargets: %+v", m.lineTargets)
	}
	if !m.handleTranscriptClick(workedLine) {
		t.Fatal("clicking turn header should toggle expansion")
	}
	level1 := xansi.Strip(m.vp.GetContent())
	for _, want := range []string{
		"✦ Worked for 1.4s",
		"Explored 1 file (auth.go)",
		"Edited 1 file (auth.go)",
		"Ran 1 command (go test ./...)",
	} {
		if !strings.Contains(level1, want) {
			t.Fatalf("level-1 expanded turn missing %q:\n%s", want, level1)
		}
	}
	if strings.Contains(level1, "+mu.Lock()") {
		t.Fatalf("inner group details should still be collapsed at level 1:\n%s", level1)
	}

	// Level-2 click: click the first inner Edit group (150ms) to inspect diff output.
	editGroupLine := -1
	lines := strings.Split(level1, "\n")
	for line, tgt := range m.lineTargets {
		if tgt.kind == clickGroup && line < len(lines) && strings.Contains(lines[line], "Edited 1 file (auth.go) · 150ms") {
			editGroupLine = line
			break
		}
	}
	if editGroupLine < 0 {
		t.Fatalf("missing clickGroup target for inner edit group:\n%s", level1)
	}
	if !m.handleTranscriptClick(editGroupLine) {
		t.Fatal("clicking inner group should expand details")
	}
	level2 := xansi.Strip(m.vp.GetContent())
	if !strings.Contains(level2, "+mu.Lock()") {
		t.Fatalf("level-2 click should reveal inner tool diff:\n%s", level2)
	}

	// Click turn header again to roll it all back up cleanly.
	if !m.handleTranscriptClick(workedLine) {
		t.Fatal("second click on turn header should collapse turn")
	}
	again := xansi.Strip(m.vp.GetContent())
	if !strings.Contains(again, "✧ Worked for 1.4s") || strings.Contains(again, "Explored 1 file (auth.go)") {
		t.Fatalf("turn did not collapse cleanly:\n%s", again)
	}
}

func TestLightTurnStaysUnrolledAndSupportsDirectClick(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.width, m.height = 140, 35

	// Only 2 process lines (< 8 threshold) -> must NOT roll up into Worked for...
	m.appendEntry(entry{kind: entryUser, text: "what is default timeout?", messageID: "u-light"})
	m.appendEntry(entry{kind: entryThinking, text: "check build.go", meta: "1s"})
	m.appendEntry(entry{kind: entryTool, title: "read_file", detail: "build.go", text: "const timeout = 30", durationMS: 8})
	m.appendEntry(entry{kind: entryAssistant, text: "Default timeout is 30s."})

	m.refreshViewport(true)
	plain := xansi.Strip(m.vp.GetContent())
	if strings.Contains(plain, "Worked") {
		t.Fatalf("light turn (< 8 lines) must not roll up:\n%s", plain)
	}
	if !strings.Contains(plain, "Explored 1 file (build.go)") {
		t.Fatalf("expected direct group row:\n%s", plain)
	}

	// Clicking the Explored row directly expands it.
	groupLine := -1
	for line, tgt := range m.lineTargets {
		if tgt.kind == clickGroup {
			groupLine = line
			break
		}
	}
	if groupLine < 0 {
		t.Fatalf("missing clickGroup target for light turn: %+v", m.lineTargets)
	}
	m.handleTranscriptClick(groupLine)
	expanded := xansi.Strip(m.vp.GetContent())
	if !strings.Contains(expanded, "const timeout = 30") {
		t.Fatalf("clicking light-turn group did not expand output:\n%s", expanded)
	}
}
