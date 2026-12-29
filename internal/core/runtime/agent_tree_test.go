package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

type nestedProvider struct{ started, stopped chan struct{} }

func (*nestedProvider) Name() string { return "nested" }
func (p *nestedProvider) Stream(ctx context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	first := req.Messages[0].Content
	if first == "leaf" {
		close(p.started)
		<-ctx.Done()
		close(p.stopped)
		return llm.Response{}, ctx.Err()
	}
	if len(req.Messages) > 1 {
		return llm.Response{Text: "delegated"}, nil
	}
	next := "middle"
	if first == "middle" {
		next = "leaf"
	}
	return llm.Response{ToolCalls: []protocol.ToolCall{{ID: first, Name: "spawn_agent", Arguments: map[string]any{"task": next, "background": true}}}}, nil
}

func TestDeleteSessionDrainsAgentTree(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	p := &nestedProvider{started: make(chan struct{}), stopped: make(chan struct{})}
	workspace := t.TempDir()
	if runtime.GOOS != "windows" {
		bin := filepath.Join(workspace, "browser-stub")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nif [ \"$4\" = close ]; then echo closed >> closed; fi\n"), 0700); err != nil {
			t.Fatal(err)
		}
		cfg := fmt.Sprintf(`{"agent":{"max_subagent_depth":2},"web":{"browser_persist_profile":false,"browser_enabled":true,"browser_egress_isolated":true,"browser_binary":%q}}`, bin)
		if err := os.WriteFile(filepath.Join(os.Getenv("MOTE_CONFIG_DIR"), "config.json"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.WriteFile(filepath.Join(os.Getenv("MOTE_CONFIG_DIR"), "config.json"), []byte(`{"agent":{"max_subagent_depth":2}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	opts := Options{Workspace: workspace, SandboxMode: "off", DisableMCP: true, CustomProvider: p, ApprovalMode: "yolo"}
	rt, err := New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := rt.RunTurn(ctx, engine.TurnInput{SessionID: "parent", Prompt: "root"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.started:
	case <-ctx.Done():
		t.Fatal("leaf did not start")
	}
	onlyChild := func(id string) string {
		t.Helper()
		children, err := rt.ListAgents(ctx, id)
		if err != nil || len(children) != 1 {
			t.Fatal(children, err)
		}
		return children[0].ID
	}
	middle := onlyChild("parent")
	leaf := onlyChild(middle)
	fork, err := rt.engine.Fork(ctx, "parent", "", "unrelated")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RunBackgroundCommand(ctx, leaf, "echo hello", true); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RunBackgroundCommand(ctx, fork.ID, "echo hello", true); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		tool, ok := rt.Registry.Get("browser")
		if !ok {
			t.Fatal("missing browser")
		}
		if _, err := tool.Execute(withTurnContext(ctx, turnContext{sessionID: leaf}), map[string]any{"action": "snapshot"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rt.DeleteSession(ctx, "parent"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.stopped:
		if runtime.GOOS != "windows" {
			if b, err := os.ReadFile(filepath.Join(workspace, "closed")); err != nil || string(b) != "closed\n" {
				t.Fatal(string(b), err)
			}
		}
	default:
		t.Fatal("deleted while descendant was active")
	}
	if rt.AgentRunning(leaf) || rt.AgentRunning(middle) {
		t.Fatal("live descendants after deletion")
	}
	if len(rt.Shells.ListJobs(leaf)) != 0 || len(rt.Shells.ListJobs(fork.ID)) != 1 {
		t.Fatal("incorrect job cleanup")
	}
	if _, err := rt.Store.GetSession(ctx, "parent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	traces, err := rt.Store.ListTraces(ctx, leaf, 1)
	if err != nil || len(traces) != 1 || traces[0].StopReason != "cancelled" {
		t.Fatal(traces, err)
	}
}
