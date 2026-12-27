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

type patchProvider struct{}

func (patchProvider) Name() string { return "patch" }
func (patchProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	if len(req.Messages) > 1 {
		return llm.Response{Text: "done", StopReason: "stop"}, nil
	}
	patch := "--- a/example\n+++ b/example\n@@ -1 +1 @@\n-one\n+FIRST\n@@ -12 +12 @@\n-twelve\n+LAST\n--- /dev/null\n+++ b/new\n@@ -0,0 +1 @@\n+added\n"
	return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "edit", Name: "apply_patch", Arguments: map[string]any{"patch": patch}}}}, nil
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
	rt, err := New(ctx, Options{Workspace: ws, DisableMCP: true, ApprovalMode: "auto", CustomProvider: patchProvider{}})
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
