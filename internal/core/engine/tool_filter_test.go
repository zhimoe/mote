package engine

import (
	"context"
	"slices"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
)

type recordingSchemaProvider struct {
	reqs []llm.Request
}

func (p *recordingSchemaProvider) Name() string { return "fake" }

func (p *recordingSchemaProvider) Stream(_ context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	p.reqs = append(p.reqs, req)
	if emit != nil {
		emit(llm.Delta{Text: "ok"})
	}
	return llm.Response{Text: "ok", StopReason: "end_turn"}, nil
}

func TestCustomToolFilterSchema(t *testing.T) {
	ws := t.TempDir()
	st := store.NewMemory()
	reg := tools.NewRegistry()
	reg.MustRegister(&tools.FuncTool{ToolName: "read", ToolDesc: "Read file"})
	reg.MustRegister(&tools.FuncTool{ToolName: "write", ToolDesc: "Write file"})
	reg.MustRegister(&tools.FuncTool{ToolName: "tool_search", ToolDesc: "Search deferred tools"})
	reg.MustRegister(&tools.FuncTool{ToolName: "update_plan", ToolDesc: "Update plan"})
	reg.MustRegister(&tools.FuncTool{ToolName: "ask_question", ToolDesc: "Ask user"})
	reg.MustRegister(&tools.FuncTool{ToolName: "mcp_lookup", ToolDesc: "Lookup docs"})
	reg.Defer("update_plan")
	reg.Defer("ask_question")
	reg.Defer("mcp_lookup")

	prov := &recordingSchemaProvider{}
	cfg := config.Default()
	cfg.Workspace = ws
	eng := New(Dependencies{
		Config:   cfg,
		Store:    st,
		Registry: reg,
		Policy:   security.NewPolicyEngine(ws, config.PermissionsConfig{Mode: "auto"}),
		Provider: prov,
		Model:    "fake-model",
	})

	specNames := func(specs []protocol.ToolSpec) []string {
		names := make([]string, 0, len(specs))
		for _, s := range specs {
			names = append(names, s.Name)
		}
		return names
	}

	// Custom filter allows only read and mcp_lookup; even in plan mode with AskHook
	// (which activates update_plan and ask_question for the turn), disallowed tools
	// and tool_search must not reach the model schema.
	_, err := eng.RunTurn(t.Context(), TurnInput{
		SessionID:    "s-filter",
		Prompt:       "inspect",
		ApprovalMode: "plan",
		AskHook: protocol.AskHookFunc(func(context.Context, protocol.AskRequest) (protocol.AskResponse, error) {
			return protocol.AskResponse{}, nil
		}),
		AllowedTools: []string{"read", "mcp_lookup"},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn (filtered): %v", err)
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(prov.reqs))
	}
	if got := specNames(prov.reqs[0].Tools); !slices.Equal(got, []string{"read"}) {
		t.Fatalf("filtered schema = %v, want [read]", got)
	}

	// Activate deferred mcp_lookup in session s-filter, then run two turns:
	// one allowing mcp_lookup and one excluding it.
	reg.Activate(tools.WithScope(t.Context(), "s-filter", nil), "mcp_lookup")

	_, err = eng.RunTurn(t.Context(), TurnInput{
		SessionID:    "s-filter",
		Prompt:       "with mcp",
		AllowedTools: []string{"read", "mcp_lookup"},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn (activated allowed): %v", err)
	}
	if got := specNames(prov.reqs[1].Tools); !slices.Equal(got, []string{"read", "mcp_lookup"}) {
		t.Fatalf("activated allowed schema = %v, want [read mcp_lookup]", got)
	}

	_, err = eng.RunTurn(t.Context(), TurnInput{
		SessionID:    "s-filter",
		Prompt:       "without mcp",
		AllowedTools: []string{"read"},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn (activated blocked): %v", err)
	}
	if got := specNames(prov.reqs[2].Tools); !slices.Equal(got, []string{"read"}) {
		t.Fatalf("activated blocked schema = %v, want [read]", got)
	}
}

func TestBashAliasRoutesThroughRunCommandGate(t *testing.T) {
	ws := t.TempDir()
	reg := tools.NewRegistry()
	var ranCmd string
	reg.MustRegister(&tools.FuncTool{
		ToolName: "run_command",
		Risk:     protocol.RiskExec,
		ExecuteFn: func(_ context.Context, args map[string]any) (string, error) {
			ranCmd, _ = args["command"].(string)
			return "ok:" + ranCmd, nil
		},
	})
	cfg := config.Default()
	cfg.Workspace = ws
	eng := New(Dependencies{
		Config:   cfg,
		Store:    store.NewMemory(),
		Registry: reg,
		Policy:   security.NewPolicyEngine(ws, config.PermissionsConfig{Mode: "yolo"}),
		Provider: &recordingSchemaProvider{},
		Model:    "fake-model",
	})

	res, trace := eng.ExecuteToolGate(t.Context(), "s1", "t1", protocol.ToolCall{
		ID:        "c1",
		Name:      "bash",
		Arguments: map[string]any{"command": "echo hi"},
	}, false, nil, nil)
	if res.IsError {
		t.Fatalf("expected bash alias to succeed, got error: %s", res.Content)
	}
	if ranCmd != "echo hi" || res.Content != "ok:echo hi" {
		t.Fatalf("unexpected execution: ranCmd=%q content=%q", ranCmd, res.Content)
	}
	if trace.ToolName != "run_command" {
		t.Fatalf("trace.ToolName = %q, want run_command", trace.ToolName)
	}
	if res.Name != "bash" {
		t.Fatalf("res.Name = %q, want original requested name bash", res.Name)
	}

	// Read-only turns must still enforce run_command policy on the bash alias.
	denied, _ := eng.ExecuteToolGate(t.Context(), "s1", "t2", protocol.ToolCall{
		ID:        "c2",
		Name:      "bash",
		Arguments: map[string]any{"command": "rm -rf /"},
	}, true, nil, nil)
	if !denied.IsError {
		t.Fatalf("expected bash alias to be denied in read-only mode")
	}
}
