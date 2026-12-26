package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type shellWriter struct{ done bool }

func (*shellWriter) Name() string { return "test" }
func (p *shellWriter) Stream(context.Context, llm.Request, func(llm.Delta)) (llm.Response, error) {
	if p.done {
		return llm.Response{Text: "done", StopReason: "stop"}, nil
	}
	p.done = true
	return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "one", Name: "run_command", Arguments: map[string]any{"command": "echo after > f.txt"}}}}, nil
}
func TestShellSnapshotRewind(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", home)
	t.Setenv("MOTE_DATA_DIR", home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"agent":{"shell_snapshots":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	rt, err := New(ctx, Options{Workspace: dir, InMemoryStore: true, ApprovalMode: "yolo", SandboxMode: "off", DisableMCP: true, CustomProvider: &shellWriter{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	_, err = rt.RunTurn(ctx, engine.TurnInput{SessionID: "s", Prompt: "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := rt.Store.ListBranch(ctx, "s", "")
	if err != nil || len(msgs) == 0 {
		t.Fatal(err)
	}
	if n, err := rt.Engine.Rewind(ctx, "s", msgs[0].ID); err != nil || n != 1 {
		t.Fatalf("rewind %d %v %+v", n, err, msgs)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "before" {
		t.Fatal(string(got), err)
	}
}

func TestOpenAPIDiscovery(t *testing.T) {
	ws := t.TempDir()
	home := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", home)
	t.Setenv("MOTE_DATA_DIR", home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"agent":{"openapi_files":["api.yaml"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "api.yaml"), []byte(`openapi: 3.0.0
servers: [{url: https://example.org}]
paths:
  /items/{id}:
    get:
      operationId: item
      parameters: [{in: path, name: id, required: true}]
    delete:
      operationId: erase
`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, trust := range []bool{false, true} {
		rt, err := New(t.Context(), Options{Workspace: ws, InMemoryStore: true, TrustProject: trust, DisableMCP: true, CustomProvider: &shellWriter{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := rt.Registry.Get("api_item"); ok != trust {
			t.Errorf("trusted=%v get=%v", trust, ok)
		}
		if _, ok := rt.Registry.Get("api_erase"); ok {
			t.Fatal("unexpected mutation tool")
		}
		rt.Close()
	}
}
