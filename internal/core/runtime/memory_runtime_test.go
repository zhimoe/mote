package runtime

import (
	"context"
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
