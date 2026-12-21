package runtime

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type browserPublisher struct{ calls int }

func (*browserPublisher) Name() string { return "browser-publisher" }
func (p *browserPublisher) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls++
	switch p.calls {
	case 1:
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "search", Name: "tool_search", Arguments: map[string]any{"query": "browser"}}}}, nil
	case 2:
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "shot", Name: "browser", Arguments: map[string]any{"action": "screenshot", "value": "shot.png"}}}}, nil
	default:
		return llm.Response{Text: "done", StopReason: "end_turn"}, nil
	}
}

func TestBrowserScreenshotPublishesArtifactInWebSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	home := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", home)
	t.Setenv("MOTE_DATA_DIR", home)
	ws := t.TempDir()
	bin := filepath.Join(ws, "browser-stub")
	script := "#!/bin/sh\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = screenshot ]; then shift; printf '\\211PNG\\r\\n\\032\\nfixture' > \"$1\"; fi\n  shift\ndone\necho ok\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"web": map[string]any{"browser_persist_profile": false, "browser_enabled": true, "browser_egress_isolated": true, "browser_binary": bin}}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(t.Context(), Options{
		Workspace: ws, EnableFiles: true, DisableMCP: true, ApprovalMode: "yolo",
		SandboxMode: "off", InMemoryStore: true, CustomProvider: &browserPublisher{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	trace, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "web-browser", Prompt: "take screenshot"}, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(trace.Tools) != 2 || trace.Tools[1].Status != "ok" {
		t.Fatalf("trace tools = %+v", trace.Tools)
	}
	items, err := rt.Store.ListArtifacts(t.Context(), "web-browser")
	if err != nil || len(items) != 1 {
		t.Fatalf("artifacts = %+v err=%v", items, err)
	}
	a := items[0]
	if a.Name != "shot.png" || a.Kind != "output" || a.Path != "shot.png" {
		t.Fatalf("artifact = %+v", a)
	}
	_, data, err := rt.Store.GetArtifact(t.Context(), "web-browser", a.ID)
	if err != nil || !strings.HasPrefix(string(data), "\x89PNG") {
		t.Fatalf("artifact data = %q err=%v", data, err)
	}
	if !strings.Contains(fmt.Sprint(trace.Tools[1].Args), "screenshot") {
		t.Fatalf("trace args = %v", trace.Tools[1].Args)
	}
}
