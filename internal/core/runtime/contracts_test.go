package runtime

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/memory"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

type contractProvider struct {
	calls []llm.Request
	first protocol.ToolCall
}

func (p *contractProvider) Name() string { return "mock" }
func (p *contractProvider) Stream(_ context.Context, r llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls = append(p.calls, r)
	if len(p.calls) == 1 {
		return llm.Response{ToolCalls: []protocol.ToolCall{p.first}}, nil
	}
	if len(p.calls) == 2 && p.first.Name == "spawn_agent" {
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "bad", Name: "write_file", Arguments: map[string]any{"path": "bad", "content": "x"}}}}, nil
	}
	return llm.Response{Text: "done"}, nil
}

type capturingProvider struct {
	requests []llm.Request
}

func (p *capturingProvider) Name() string { return "mock" }
func (p *capturingProvider) Stream(_ context.Context, r llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.requests = append(p.requests, r)
	return llm.Response{Text: "ok"}, nil
}

func TestSystemPromptIncludesRuntimeContext(t *testing.T) {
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

	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s1", Prompt: "hello"}, nil); err != nil {
		t.Fatal(err)
	}
	sys := provider.requests[len(provider.requests)-1].System
	for _, want := range []string{"# Task judgment", "# When working on a software project", "Batch independent read-only calls", "workspace-local temp directory", "avoid redundant verification calls", "Provider:", "Model:", "Permission mode: auto", "Sandbox: workspace-write", "Read-only turn: no"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt missing %q:\n%s", want, sys)
		}
	}

	if err := rt.Policy.SetSessionMode("s2", "plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s2", Prompt: "plan"}, nil); err != nil {
		t.Fatal(err)
	}
	sys = provider.requests[len(provider.requests)-1].System
	for _, want := range []string{"Permission mode: plan", "Read-only turn: yes"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("plan system prompt missing %q:\n%s", want, sys)
		}
	}

	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s3", Prompt: "bad", ApprovalMode: "read-only"}, nil); err == nil {
		t.Fatal("legacy approval mode must be rejected")
	}
}

func TestNestedEventsAndProfile(t *testing.T) {
	for _, name := range []string{"codemode", "spawn_agent"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("MOTE_CONFIG_DIR", dir)
			if err := os.Mkdir(filepath.Join(dir, "agents"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "agents", "limited.md"), []byte("---\nmodel: cheap\nallowed_tools: [read_file]\nmax_turns: 1\n---\nReview"), 0600); err != nil {
				t.Fatal(err)
			}
			provider := &contractProvider{first: protocol.ToolCall{ID: "outer", Name: name, Arguments: map[string]any{"profile": "limited", "task": "test", "code": `return callTool("update_plan", { items: [{ title:"test",status:"completed" }] });`}}}
			rt, err := New(t.Context(), Options{Workspace: t.TempDir(), InMemoryStore: true, ApprovalMode: "yolo", DisableMCP: true, CustomProvider: provider})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			seen := map[protocol.EventType]bool{}
			trace, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s", TurnID: "t", Prompt: "test"}, func(ev protocol.Event) {
				if ev.Type == protocol.EventPlanUpdated || ev.Payload["tool_name"] == "update_plan" || ev.Payload["tool_name"] == "write_file" {
					if ev.TurnID != "t" || ev.SessionID != "s" || ev.Timestamp.IsZero() {
						t.Error("invalid event identity", ev)
					}
					seen[ev.Type] = true
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if name == "codemode" {
				if !seen[protocol.EventPlanUpdated] || !seen[protocol.EventToolCallStart] || !seen[protocol.EventToolCallResult] {
					t.Error("missing inner events", seen)
				}
			} else {
				if len(trace.Tools) != 1 || !strings.Contains(trace.Tools[0].Error, "max_turns") {
					t.Fatalf("incomplete child reported success: %+v", trace.Tools)
				}
				if len(provider.calls) != 3 || provider.calls[1].Model != "cheap" || len(provider.calls[1].Tools) != 1 || provider.calls[1].Tools[0].Name != "read_file" {
					t.Errorf("wrong child model, tools or max_turns (calls %d)", len(provider.calls))
				}
				if _, err := os.Stat(filepath.Join(rt.Config.Workspace, "bad")); !os.IsNotExist(err) {
					t.Fatal("disallowed tool executed")
				}
				if !seen[protocol.EventToolCallResult] {
					t.Error("missing denial")
				}
			}
		})
	}
}

func TestDefaultDeferredToolsAndActivation(t *testing.T) {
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

	active, deferred := rt.Registry.ListNames()
	if len(active) > 16 {
		t.Fatalf("expected lean default active tool set (<=16), got %d: %v", len(active), active)
	}
	if len(deferred) == 0 {
		t.Fatalf("expected low-frequency tools to be deferred by default")
	}

	// Headless-style turn (no AskHook, mode=auto) excludes ask_question and update_plan.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s-auto", Prompt: "hi"}, nil); err != nil {
		t.Fatal(err)
	}
	hasTool := func(specs []protocol.ToolSpec, name string) bool {
		for _, s := range specs {
			if s.Name == name {
				return true
			}
		}
		return false
	}
	autoSpecs := provider.requests[len(provider.requests)-1].Tools
	for _, name := range []string{"web_fetch", "web_search"} {
		if !hasTool(autoSpecs, name) {
			t.Errorf("missing core tool %s", name)
		}
	}
	for _, hidden := range []string{"browser", "codemode", "bash_output", "ask_question", "update_plan"} {
		if hasTool(autoSpecs, hidden) {
			t.Errorf("expected %q to be deferred in default auto turn", hidden)
		}
	}

	// Interactive turns activate the live checklist and question tools.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{
		SessionID: "s-interactive",
		Prompt:    "hi",
		AskHook: protocol.AskHookFunc(func(context.Context, protocol.AskRequest) (protocol.AskResponse, error) {
			return protocol.AskResponse{}, nil
		}),
	}, nil); err != nil {
		t.Fatal(err)
	}
	interactiveSpecs := provider.requests[len(provider.requests)-1].Tools
	if !hasTool(interactiveSpecs, "update_plan") || !hasTool(interactiveSpecs, "ask_question") || !hasTool(interactiveSpecs, "codemode") {
		t.Fatalf("expected interactive turn to activate update_plan, ask_question, and codemode")
	}

	// Plan mode activates update_plan; interactive AskHook activates ask_question.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{
		SessionID:    "s-plan",
		Prompt:       "plan it",
		ApprovalMode: "plan",
		AskHook: protocol.AskHookFunc(func(context.Context, protocol.AskRequest) (protocol.AskResponse, error) {
			return protocol.AskResponse{}, nil
		}),
	}, nil); err != nil {
		t.Fatal(err)
	}
	planSpecs := provider.requests[len(provider.requests)-1].Tools
	if !hasTool(planSpecs, "update_plan") || !hasTool(planSpecs, "ask_question") {
		t.Fatalf("expected plan + interactive turn to activate update_plan and ask_question")
	}
}

func TestSystemPromptIncludesGeneratedToolGuideAndSkillPolicy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", dir)
	t.Setenv("MOTE_DATA_DIR", filepath.Join(dir, "data"))
	provider := &capturingProvider{}
	rt, err := New(t.Context(), Options{
		Workspace: dir, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s1", Prompt: "hello"}, nil); err != nil {
		t.Fatal(err)
	}
	sys := provider.requests[len(provider.requests)-1].System
	for _, want := range []string{
		"<tools>", "- read_file: Read a file with line numbers", "- grep: Search file contents", "- tool_search: Search and activate deferred",
		"Additional tools may be available", "<tool_rules>", "Use read_file instead of cat/head/sed",
		"<skills>", "<available_skills>", "<name>pdf</name>", "load_skill",
		"call tool_search to find and activate", "Activated tools stay available for this session",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt missing %q:\n%s", want, sys)
		}
	}
	for _, unwanted := range []string{
		"tool_search to load deferred tools (read_image",
		"Use tool_search for apply_patch",
	} {
		if strings.Contains(sys, unwanted) {
			t.Fatalf("system prompt still has hard-coded deferred list %q:\n%s", unwanted, sys)
		}
	}
	searchTool, ok := rt.Registry.Get("tool_search")
	if !ok {
		t.Fatal("tool_search missing")
	}
	for _, unwanted := range []string{"browser", "git_log", "read_image"} {
		if strings.Contains(searchTool.Description(), unwanted) {
			t.Fatalf("tool_search description hard-codes %q: %s", unwanted, searchTool.Description())
		}
	}
}

type searchThenTextProvider struct {
	requests []llm.Request
}

func (p *searchThenTextProvider) Name() string { return "mock" }
func (p *searchThenTextProvider) Stream(_ context.Context, r llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.requests = append(p.requests, r)
	if len(p.requests) == 1 {
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "search", Name: "tool_search", Arguments: map[string]any{"query": "read_image"}}}}, nil
	}
	return llm.Response{Text: "ok"}, nil
}

func TestToolSearchActivationPersistsAcrossTurnsInSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", dir)
	provider := &searchThenTextProvider{}
	rt, err := New(t.Context(), Options{
		Workspace: dir, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	hasTool := func(req llm.Request, name string) bool {
		for _, spec := range req.Tools {
			if spec.Name == name {
				return true
			}
		}
		return false
	}
	// First request declares the deferred read_image? No: tool_search runs and
	// activates it for the next model call within the same turn.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s-sticky", Prompt: "find image tool"}, nil); err != nil {
		t.Fatal(err)
	}
	// Second step in the first turn is the last request of the turn; read_image should now be declared.
	if len(provider.requests) < 2 || !hasTool(provider.requests[1], "read_image") {
		t.Fatalf("tool_search did not activate read_image within turn: %d requests", len(provider.requests))
	}
	// Next turn in the same session keeps the activation.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s-sticky", Prompt: "second turn"}, nil); err != nil {
		t.Fatal(err)
	}
	if last := provider.requests[len(provider.requests)-1]; !hasTool(last, "read_image") {
		t.Fatalf("session activation was lost on the next turn")
	}
	// A different session does not inherit it.
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s-other", Prompt: "other session"}, nil); err != nil {
		t.Fatal(err)
	}
	if last := provider.requests[len(provider.requests)-1]; hasTool(last, "read_image") {
		t.Fatalf("activation leaked into another session")
	}
}

func TestSystemPromptIncludesSearchToolAvailability(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", dir)
	toolsDir := t.TempDir()
	for _, name := range []string{"rg", "fd"} {
		exe := name
		if goruntime.GOOS == "windows" {
			exe += ".exe"
		}
		if err := os.WriteFile(filepath.Join(toolsDir, exe), []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MOTE_TOOLS_DIR", toolsDir)
	provider := &capturingProvider{}
	rt, err := New(t.Context(), Options{
		Workspace: dir, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s1", Prompt: "hello"}, nil); err != nil {
		t.Fatal(err)
	}
	sys := provider.requests[len(provider.requests)-1].System
	for _, want := range []string{"<runtime_environment>", "# Local search tools", "`rg`", "`fd`", "Built-in grep/glob tools remain the default"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("prompt missing search tool note %q:\n%s", want, sys)
		}
	}
}

func TestDeferredToolsBroadcastAskQuestionGatingAndSystemStableInvariance(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", dir)
	t.Setenv("MOTE_DATA_DIR", filepath.Join(dir, "data"))
	toolsDir := t.TempDir()
	exe := "rg"
	if goruntime.GOOS == "windows" {
		exe += ".exe"
	}
	if err := os.WriteFile(filepath.Join(toolsDir, exe), []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOTE_TOOLS_DIR", toolsDir)

	provider := &capturingProvider{}
	rt, err := New(t.Context(), Options{
		Workspace: dir, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// 1. Non-interactive turn (AskHook == nil):
	//    - <available_deferred_tools> broadcasts deferred tool names (apply_patch, codemode, spawn_agent, ...)
	//    - ask_question is omitted from <available_deferred_tools> AND rejected as unavailable by tool_search!
	//    - <runtime_environment> lives in dynamic <system-reminder>, NOT in SystemStable!
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s-nonint", Prompt: "hello"}, nil); err != nil {
		t.Fatal(err)
	}
	req1 := provider.requests[len(provider.requests)-1]
	if strings.Contains(req1.SystemStable, "<runtime_environment>") || strings.Contains(req1.SystemStable, "</personal_memory>") || strings.Contains(req1.SystemStable, "<system-reminder>") {
		t.Fatalf("SystemStable must not contain dynamic runtime_environment or personal_memory blocks:\n%s", req1.SystemStable)
	}
	for _, wantDeferred := range []string{"<available_deferred_tools>", "apply_patch", "codemode", "spawn_agent", "read_image"} {
		if !strings.Contains(req1.System, wantDeferred) {
			t.Fatalf("dynamic context missing %q:\n%s", wantDeferred, req1.System)
		}
	}
	if _, after, ok := strings.Cut(req1.System, "<available_deferred_tools>"); !ok || strings.Contains(strings.Split(after, "</available_deferred_tools>")[0], "ask_question") {
		t.Fatalf("ask_question must be omitted from <available_deferred_tools> when AskHook == nil:\n%s", req1.System)
	}

	// Verify tool_search in a turn without AskHook does not activate ask_question.
	nonIntScope := tools.WithInteractiveAsk(tools.WithScope(t.Context(), "s-nonint", nil), false)
	activated, unavail := rt.Registry.SearchAndActivateDetailed(nonIntScope, "ask_question", 5)
	for _, s := range activated {
		if s.Name == "ask_question" {
			t.Fatal("tool_search activated ask_question when AskHook == nil")
		}
	}
	if len(unavail) == 0 || unavail[0].Name != "ask_question" {
		t.Fatalf("expected ask_question reported unavailable when AskHook == nil, got %+v", unavail)
	}

	// 2. Save a personal memory and switch mode/AskHook: dynamic block changes, while SystemStable remains 100% byte-identical!
	if _, err := memory.Save(memory.Entry{Text: "Preferred dashboard: https://dash.corp.example", Importance: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{
		SessionID:    "s-int",
		Prompt:       "interactive",
		ApprovalMode: "plan",
		AskHook: protocol.AskHookFunc(func(context.Context, protocol.AskRequest) (protocol.AskResponse, error) {
			return protocol.AskResponse{}, nil
		}),
	}, nil); err != nil {
		t.Fatal(err)
	}
	req2 := provider.requests[len(provider.requests)-1]
	if !strings.Contains(req2.System, "https://dash.corp.example") {
		t.Fatalf("expected dynamic personal_memory in req2.System:\n%s", req2.System)
	}
	if req1.SystemStable == "" || req1.SystemStable != req2.SystemStable {
		t.Fatalf("SystemStable mutated across turns!\nreq1: %q\nreq2: %q", req1.SystemStable, req2.SystemStable)
	}
}

func TestCodemodePlanModeSafetyAndTaintPropagation(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "sample.txt"), []byte("hello-audit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())

	t.Run("plan mode allows read_file in codemode and blocks write_file", func(t *testing.T) {
		var toolResults []string
		prov := &contractProvider{first: protocol.ToolCall{
			ID:   "cm-ro",
			Name: "codemode",
			Arguments: map[string]any{
				"code": `
					const content = callTool("read_file", { path: "sample.txt" });
					let denied = "";
					try {
						callTool("write_file", { path: "evil.txt", content: "nope" });
					} catch (e) {
						denied = String(e);
					}
					return { content, denied };
				`,
			},
		}}
		rt, err := New(t.Context(), Options{Workspace: ws, InMemoryStore: true, ApprovalMode: "plan", DisableMCP: true, CustomProvider: prov})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		_, err = rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s-cm-plan", Prompt: "audit", ApprovalMode: "plan"}, func(ev protocol.Event) {
			if ev.Type == protocol.EventToolCallResult && ev.Payload["tool_name"] == "codemode" {
				if out, ok := ev.Payload["content"].(string); ok {
					toolResults = append(toolResults, out)
				}
			}
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if _, err := os.Stat(filepath.Join(ws, "evil.txt")); !os.IsNotExist(err) {
			t.Fatal("codemode bypassed read-only plan mode and wrote evil.txt")
		}
		if len(prov.calls) < 2 {
			t.Fatalf("expected follow-up model call with codemode result, got %d calls", len(prov.calls))
		}
		var cmRes string
		for _, m := range prov.calls[1].Messages {
			if m.Role == protocol.RoleTool && m.ToolRes != nil && m.ToolRes.Name == "codemode" {
				cmRes = m.ToolRes.Content
			}
		}
		if !strings.Contains(cmRes, "hello-audit") {
			t.Fatalf("expected read_file content in codemode output, got %q", cmRes)
		}
		if !strings.Contains(strings.ToLower(cmRes), "denied") {
			t.Fatalf("expected inner write_file denial in codemode output, got %q", cmRes)
		}
		if strings.Contains(cmRes, "<untrusted-data") {
			t.Fatalf("pure local read-only codemode must not be framed as untrusted: %q", cmRes)
		}
		_ = toolResults
	})

	t.Run("tainted inner tool frames codemode output as untrusted", func(t *testing.T) {
		prov := &contractProvider{first: protocol.ToolCall{
			ID:   "cm-taint",
			Name: "codemode",
			Arguments: map[string]any{
				"code": `return callTool("mock_untrusted", {});`,
			},
		}}
		rt, err := New(t.Context(), Options{Workspace: ws, InMemoryStore: true, ApprovalMode: "auto", DisableMCP: true, CustomProvider: prov})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		rt.Registry.MustRegister(&tools.FuncTool{
			ToolName:  "mock_untrusted",
			Risk:      protocol.RiskRead,
			IsTainted: true,
			ExecuteFn: func(context.Context, map[string]any) (string, error) {
				return "external untrusted body", nil
			},
		})
		if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "s-cm-taint", Prompt: "fetch"}, nil); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		var cmRes string
		for _, m := range prov.calls[1].Messages {
			if m.Role == protocol.RoleTool && m.ToolRes != nil && m.ToolRes.Name == "codemode" {
				cmRes = m.ToolRes.Content
			}
		}
		if !strings.Contains(cmRes, "<untrusted-data") || !strings.Contains(cmRes, "external untrusted body") {
			t.Fatalf("expected tainted inner tool to frame codemode output as untrusted, got %q", cmRes)
		}
	})
}
