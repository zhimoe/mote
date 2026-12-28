package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type patchProvider struct{ step int }

func (p *patchProvider) Name() string { return "patch" }
func (p *patchProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.step++
	switch p.step {
	case 1:
		patch := "--- a/example\n+++ b/example\n@@ -1 +1 @@\n-one\n+FIRST\n@@ -12 +12 @@\n-twelve\n+LAST\n--- /dev/null\n+++ b/new\n@@ -0,0 +1 @@\n+added\n"
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "edit", Name: "apply_patch", Arguments: map[string]any{"patch": patch}}}}, nil
	case 3:
		return llm.Response{ToolCalls: []protocol.ToolCall{
			{ID: "e2", Name: "edit_file", Arguments: map[string]any{"path": "example", "target": "FIRST", "replacement": "UPDATED"}},
		}}, nil
	default:
		return llm.Response{Text: "done", StopReason: "stop"}, nil
	}
}

func TestReviewHunksAndRewind(t *testing.T) {
	home, ws := t.TempDir(), t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", home)
	t.Setenv("MOTE_DATA_DIR", home)
	ctx := t.Context()
	path := filepath.Join(ws, "example")
	base := "one\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\ntwelve\n"
	if err := os.WriteFile(path, []byte(base), 0644); err != nil {
		t.Fatal(err)
	}
	rt, err := New(ctx, Options{Workspace: ws, DisableMCP: true, ApprovalMode: "auto", CustomProvider: &patchProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	tr, err := rt.RunTurn(ctx, engine.TurnInput{SessionID: "s", Prompt: "patch"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := rt.ReviewChanges(ctx, "s")
	if err != nil || len(snaps) != 2 {
		t.Fatalf("snaps %v err %v tools %+v", snaps, err, tr.Tools)
	}
	var id string
	for _, sn := range snaps {
		if filepath.Base(sn.Path) == "example" {
			id = sn.ID
		}
	}
	preview, err := rt.ReviewChange(ctx, "s", id, false, nil)
	if err != nil || !strings.Contains(preview, "hunk 2") {
		t.Fatal(preview, err)
	}
	if _, err := rt.ReviewChange(ctx, "s", id, true, []int{2}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != strings.Replace(base, "one", "FIRST", 1) {
		t.Fatal(string(b), err)
	}
	if _, err := rt.ReviewChange(ctx, "s", id, true, nil); err == nil {
		t.Fatal("accepted stale snapshot")
	}
	// Follow-up edit_file after ReviewChange must succeed without false FileStateCache external-modification conflict.
	tr2, err := rt.RunTurn(ctx, engine.TurnInput{SessionID: "s", Prompt: "edit after review"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tr2.Tools {
		if tool.Status != "ok" {
			t.Fatalf("follow-up tool after ReviewChange failed: %+v", tool)
		}
	}
	branch, err := rt.Store.ListBranch(ctx, "s", "")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rt.engine.Rewind(ctx, "s", branch[0].ID); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != base {
		t.Fatal(string(b), err)
	}
	if _, err := os.Stat(filepath.Join(ws, "new")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

type grepSecretProvider struct{ step int }

func (p *grepSecretProvider) Name() string { return "grep-secret" }
func (p *grepSecretProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.step++
	if p.step == 1 {
		return llm.Response{ToolCalls: []protocol.ToolCall{
			{ID: "g1", Name: "grep", Arguments: map[string]any{"pattern": "SUPER_SECRET_TOKEN"}},
			{ID: "g2", Name: "glob", Arguments: map[string]any{"pattern": "*"}},
		}}, nil
	}
	return llm.Response{Text: "done", StopReason: "stop"}, nil
}

func TestGrepAndGlobRespectSensitiveFilePolicy(t *testing.T) {
	home, ws := t.TempDir(), t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", home)
	t.Setenv("MOTE_DATA_DIR", home)
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("API_KEY=SUPER_SECRET_TOKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "public.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := New(t.Context(), Options{Workspace: ws, InMemoryStore: true, DisableMCP: true, ApprovalMode: "auto", CustomProvider: &grepSecretProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s", Prompt: "search"}, nil); err != nil {
		t.Fatal(err)
	}
	msgs, err := rt.Store.ListBranch(t.Context(), "s", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.ToolRes != nil && (strings.Contains(m.ToolRes.Content, "SUPER_SECRET_TOKEN") || strings.Contains(m.ToolRes.Content, ".env")) {
			t.Fatalf("sensitive .env leaked via %s: %q", m.ToolRes.Name, m.ToolRes.Content)
		}
	}
}
