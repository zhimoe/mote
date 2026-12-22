package runtime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type isolatedProvider struct{}

func (isolatedProvider) Name() string { return "isolated" }
func (isolatedProvider) Stream(ctx context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	first := req.Messages[0].Content
	if len(req.Messages) > 1 {
		return llm.Response{Text: "done", StopReason: "stop"}, nil
	}
	if first == "parent" {
		var calls []protocol.ToolCall
		for _, id := range []string{"left", "right"} {
			calls = append(calls, protocol.ToolCall{ID: id, Name: "spawn_agent", Arguments: map[string]any{"task": id, "background": true}})
		}
		return llm.Response{ToolCalls: calls}, nil
	}
	return llm.Response{ToolCalls: []protocol.ToolCall{
		{ID: "read", Name: "read_file", Arguments: map[string]any{"path": "example"}},
		{ID: "change", Name: "write_file", Arguments: map[string]any{"path": "example", "content": first}},
	}}, nil
}
func TestIsolatedAgentReview(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	ws := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err, string(b))
		}
		return string(b)
	}
	path := filepath.Join(ws, "example")
	write := func(v string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(v), 0644); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	git("init")
	write("base")
	git("add", "example")
	git("commit", "-m", "initial")
	write("user work")
	ctx := t.Context()
	rt, err := New(ctx, Options{Workspace: ws, DisableMCP: true, ApprovalMode: "auto", CustomProvider: isolatedProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	tr, err := rt.RunTurn(ctx, engine.TurnInput{SessionID: "parent", Prompt: "parent"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt.agentWG.Wait()
	children, err := rt.ListAgents(ctx, "parent")
	if err != nil || len(children) != 2 {
		t.Fatalf("children=%v %v trace=%+v", children, err, tr)
	}
	if read() != "user work" {
		t.Fatal("overwrote dirty parent")
	}
	a, b := children[0].ID, children[1].ID
	preview, key, err := rt.AgentChanges(ctx, "parent", a)
	if err != nil || !strings.Contains(preview, "example") {
		t.Fatal(preview, err)
	}
	if _, _, err := rt.AgentChanges(ctx, "wrong", a); err == nil {
		t.Fatal("wrong owner")
	}
	if err := rt.ResolveAgent(ctx, "parent", a, key, true); err == nil {
		t.Fatal("merged over user edit")
	}
	write("base")
	if err := rt.ResolveAgent(ctx, "parent", a, "wrong", true); err == nil {
		t.Fatal("merged stale preview")
	}
	if err := rt.ResolveAgent(ctx, "parent", a, key, true); err != nil {
		t.Fatal(err)
	}
	first := read()
	if first != "left" && first != "right" {
		t.Fatal(first)
	}
	_, key, err = rt.AgentChanges(ctx, "parent", b)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.ResolveAgent(ctx, "parent", b, key, true); err == nil {
		t.Fatal("second merge should conflict")
	}
	if err := rt.ResolveAgent(ctx, "parent", b, key, false); err != nil {
		t.Fatal(err)
	}
	if read() != first || strings.Count(git("worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatal("unexpected worktree state")
	}
	snaps, err := rt.ReviewChanges(ctx, "parent")
	if err != nil || len(snaps) != 1 {
		t.Fatal(snaps, err)
	}
	if _, err := rt.ReviewChange(ctx, "parent", snaps[0].ID, true, nil); err != nil || read() != "base" {
		t.Fatal(err, read())
	}
}

func TestCleanupProtectsExternalWork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	for _, args := range [][]string{{"init"}, {"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull, "commit", "--allow-empty", "-m", "base"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	rt, err := New(t.Context(), Options{Workspace: dir, DisableMCP: true, CustomProvider: isolatedProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	tree, err := rt.newAgentTree(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := tree.registry.Get("write_file")
	if _, err := tool.Execute(t.Context(), map[string]any{"path": "code", "content": "agent"}); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(tree.dir, "extra")
	if err := os.WriteFile(foreign, []byte("external"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tree.remove(); err == nil {
		t.Fatal("removed unreviewed work")
	}
	for path, want := range map[string]string{foreign: "external", filepath.Join(tree.dir, "code"): "agent"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatal(string(b), err)
		}
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if err := tree.remove(); err != nil {
		t.Fatal(err)
	}
}
