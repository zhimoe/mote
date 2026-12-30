package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/memory"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestPersonalMemoryAppliesAcrossSessionsWithoutRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", dir)
	provider := &capturingProvider{}
	rt, err := New(t.Context(), Options{
		Workspace: dir, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	askHook := protocol.AskHookFunc(func(_ context.Context, _ protocol.AskRequest) (protocol.AskResponse, error) {
		return protocol.AskResponse{Cancelled: true}, nil
	})

	// Session 1: no personal memory yet, and memory tool is active in interactive turns.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "sess-1", Prompt: "hi", AskHook: askHook}, nil); err != nil {
		t.Fatal(err)
	}
	req1 := provider.requests[len(provider.requests)-1]
	hasMemoryTool := false
	for _, spec := range req1.Tools {
		if spec.Name == "memory" {
			hasMemoryTool = true
			break
		}
	}
	if !hasMemoryTool {
		t.Fatal("expected memory tool to be active in interactive turn")
	}
	if strings.Contains(req1.System, "mail.corp.example") {
		t.Fatalf("unexpected email memory before save: %q", req1.System)
	}

	// Simulate saving a high-importance URL memory during session 1.
	if _, err := memory.Save(memory.Entry{Text: "常用工作邮箱：https://mail.corp.example", Importance: 3}); err != nil {
		t.Fatal(err)
	}

	// Session 2 on the SAME Runtime (no restart): must immediately see the saved memory.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "sess-2", Prompt: "查看今天未读邮件", AskHook: askHook}, nil); err != nil {
		t.Fatal(err)
	}
	req2 := provider.requests[len(provider.requests)-1]
	if !strings.Contains(req2.System, "<personal_memory>") || !strings.Contains(req2.System, "https://mail.corp.example") {
		t.Fatalf("expected session 2 prompt to contain saved personal memory, got:\n%s", req2.System)
	}

	// Verify search_sessions finds session 1 from session 2 and can read its transcript.
	tool, ok := rt.Registry.Get("search_sessions")
	if !ok {
		t.Fatal("search_sessions tool not registered")
	}
	turnCtx := withTurnContext(t.Context(), turnContext{sessionID: "sess-2"})
	recent, err := tool.Execute(turnCtx, map[string]any{})
	if err != nil || !strings.Contains(recent, "sess-1") {
		t.Fatalf("search_sessions recent: out=%q err=%v", recent, err)
	}
	hit, err := tool.Execute(turnCtx, map[string]any{"query": "hi"})
	if err != nil || !strings.Contains(hit, "sess-1") {
		t.Fatalf("search_sessions query: out=%q err=%v", hit, err)
	}
	detail, err := tool.Execute(turnCtx, map[string]any{"session_id": "sess-1"})
	if err != nil || !strings.Contains(detail, "hi") {
		t.Fatalf("search_sessions detail: out=%q err=%v", detail, err)
	}
}

func TestProjectMemoryIsolatedAcrossRepositoriesAndSharedAcrossWorktrees(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	wsA := filepath.Join(root, "service-alpha")
	wsAWorktree := filepath.Join(root, "service-alpha-wt")
	wsB := filepath.Join(root, "service-beta")

	if err := os.MkdirAll(filepath.Join(wsA, ".git", "worktrees", "wt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, ".git", "worktrees", "wt", "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsAWorktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsAWorktree, ".git"), []byte("gitdir: "+filepath.Join(wsA, ".git", "worktrees", "wt")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsB, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	provA := &capturingProvider{}
	rtA, err := New(t.Context(), Options{
		Workspace: wsA, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provA,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtA.Close()

	// Initial turn on repo A captures baseline SystemStable.
	if _, err := rtA.RunTurn(t.Context(), engine.TurnInput{SessionID: "a-1", Prompt: "hello"}, nil); err != nil {
		t.Fatal(err)
	}
	stableBefore := provA.requests[len(provA.requests)-1].SystemStable

	// Save one project memory (default scope in workspace) and one user memory via rtA's memory tool.
	memTool, ok := rtA.Registry.Get("memory")
	if !ok {
		t.Fatal("memory tool not registered")
	}
	turnCtx := withTurnContext(t.Context(), turnContext{sessionID: "a-1"})
	if _, err := memTool.Execute(turnCtx, map[string]any{
		"action": "save",
		"text":   "Alpha 数据库迁移脚本位于 db/migrations/alpha.sql",
	}); err != nil {
		t.Fatalf("save project memory: %v", err)
	}
	if _, err := memTool.Execute(turnCtx, map[string]any{
		"action": "save",
		"scope":  "user",
		"text":   "全局内部面板：https://portal.corp.example",
	}); err != nil {
		t.Fatalf("save user memory: %v", err)
	}

	// Next turn on repo A sees both <project_memory> and <personal_memory> while keeping SystemStable byte-identical.
	if _, err := rtA.RunTurn(t.Context(), engine.TurnInput{SessionID: "a-2", Prompt: "next"}, nil); err != nil {
		t.Fatal(err)
	}
	reqA2 := provA.requests[len(provA.requests)-1]
	if !strings.Contains(reqA2.System, "\n<project_memory>\n") || !strings.Contains(reqA2.System, "db/migrations/alpha.sql") {
		t.Fatalf("repo A missing <project_memory>:\n%s", reqA2.System)
	}
	if !strings.Contains(reqA2.System, "\n<personal_memory>\n") || !strings.Contains(reqA2.System, "https://portal.corp.example") {
		t.Fatalf("repo A missing <personal_memory>:\n%s", reqA2.System)
	}
	if reqA2.SystemStable != stableBefore {
		t.Fatalf("SystemStable changed after saving project memory")
	}

	// Linked Git worktree of repo A automatically shares repo A's <project_memory>.
	provWT := &capturingProvider{}
	rtWT, err := New(t.Context(), Options{
		Workspace: wsAWorktree, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provWT,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtWT.Close()
	if _, err := rtWT.RunTurn(t.Context(), engine.TurnInput{SessionID: "wt-1", Prompt: "worktree"}, nil); err != nil {
		t.Fatal(err)
	}
	reqWT := provWT.requests[len(provWT.requests)-1]
	if !strings.Contains(reqWT.System, "db/migrations/alpha.sql") {
		t.Fatalf("linked worktree should share repo A <project_memory>:\n%s", reqWT.System)
	}

	// Unrelated repo B sees <personal_memory> but NEVER sees repo A's <project_memory>.
	provB := &capturingProvider{}
	rtB, err := New(t.Context(), Options{
		Workspace: wsB, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provB,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtB.Close()
	if _, err := rtB.RunTurn(t.Context(), engine.TurnInput{SessionID: "b-1", Prompt: "beta"}, nil); err != nil {
		t.Fatal(err)
	}
	reqB := provB.requests[len(provB.requests)-1]
	if strings.Contains(reqB.System, "db/migrations/alpha.sql") || strings.Contains(reqB.System, "\n<project_memory>\n") {
		t.Fatalf("repo B leaked repo A's project memory:\n%s", reqB.System)
	}
	if !strings.Contains(reqB.System, "https://portal.corp.example") {
		t.Fatalf("repo B missing global <personal_memory>:\n%s", reqB.System)
	}
}
