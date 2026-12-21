package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/protocol"
)

func TestToolSearchSkipsUnavailableDeferredTools(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(&FuncTool{
		ToolName:    "broken_browser",
		ToolDesc:    "Automate browser via missing binary",
		Risk:        protocol.RiskExec,
		AvailableFn: func() (bool, string) { return false, `binary "agent-browser" not found on PATH` },
		ExecuteFn:   func(_ context.Context, _ map[string]any) (string, error) { return "", nil },
	})
	reg.MustRegister(&FuncTool{
		ToolName:  "ready_browser",
		ToolDesc:  "Browser helper that is available",
		Risk:      protocol.RiskRead,
		ExecuteFn: func(_ context.Context, _ map[string]any) (string, error) { return "ok", nil },
	})
	reg.Defer("broken_browser", "ready_browser")
	search := NewToolSearchTool(reg)

	ctx := WithScope(t.Context(), "s1", nil)
	out, err := search.Execute(ctx, map[string]any{"query": "browser"})
	if err != nil {
		t.Fatalf("tool_search failed: %v", err)
	}
	if !strings.Contains(out, "ready_browser") {
		t.Fatalf("expected ready_browser to be activated, got: %s", out)
	}
	if !strings.Contains(out, "Unavailable matching tool(s)") || !strings.Contains(out, "broken_browser") {
		t.Fatalf("expected broken_browser to be reported unavailable, got: %s", out)
	}
	specs := reg.SpecsFor(ctx)
	for _, s := range specs {
		if s.Name == "broken_browser" {
			t.Fatalf("unavailable tool broken_browser should not be activated in SpecsFor")
		}
	}
}
