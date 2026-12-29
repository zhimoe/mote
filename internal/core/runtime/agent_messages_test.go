package runtime

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
)

type messageProvider struct {
	auto    bool
	childID string
}

func (*messageProvider) Name() string { return "messages" }
func (p *messageProvider) Stream(ctx context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	call := func(name string, args map[string]any) (llm.Response, error) {
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: fmt.Sprintf("c%d", len(req.Messages)), Name: name, Arguments: args}}}, nil
	}
	if last.Role == protocol.RoleUser {
		switch last.Content {
		case "parent":
			return call("spawn_agent", map[string]any{"task": "child", "profile": "explore", "background": true})
		case "child":
			return call("ask_parent", map[string]any{"question": "Which directory?"})
		case "narrow":
			if len(req.Tools) != 1 || req.Tools[0].Name != "read_file" || !strings.Contains(req.System, "Permission mode: plan") {
				return llm.Response{}, errors.New("follow-up lost tool or mode ceiling")
			}
			return llm.Response{Text: "result fixture-secret", Thinking: "hidden"}, nil
		case "follow-up":
			if !strings.Contains(req.System, "Read-only turn: yes") {
				return llm.Response{}, errors.New("lost read-only scope")
			}
			return llm.Response{Text: "second result"}, nil
		}
	}
	res := last.ToolRes
	if res == nil {
		return llm.Response{}, errors.New("missing tool result")
	}
	if res.Name == "ask_parent" {
		if res.IsError || !strings.Contains(res.Content, "src") {
			return llm.Response{}, fmt.Errorf("invalid answer %s", res.Content)
		}
		return llm.Response{Text: "first result", Thinking: "hidden"}, nil
	}
	if !p.auto {
		return llm.Response{Text: "parent finished"}, nil
	}
	if res.IsError {
		return llm.Response{}, fmt.Errorf("%s: %s", res.Name, res.Content)
	}
	raw := []byte(security.StripUntrustedFrame(res.Content))
	switch res.Name {
	case "spawn_agent":
		return call("list_agents", map[string]any{})
	case "list_agents":
		var agents []AgentSnapshot
		if err := json.Unmarshal(raw, &agents); err != nil || len(agents) != 1 {
			return llm.Response{}, fmt.Errorf("list: %s", raw)
		}
		p.childID = agents[0].ID
	case "wait_agent":
		var s AgentSnapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			return llm.Response{}, err
		}
		if s.ID != p.childID {
			return llm.Response{}, errors.New("wrong child")
		}
		switch {
		case s.Question == "Which directory?":
			return call("answer_agent", map[string]any{"agent_id": s.ID, "question_id": s.QuestionID, "answer": "src"})
		case s.Report == "first result":
			return call("send_agent", map[string]any{"agent_id": s.ID, "message": "follow-up"})
		case s.Report == "second result":
			return llm.Response{Text: "parent finished"}, nil
		default:
			return llm.Response{}, fmt.Errorf("unexpected status %s", raw)
		}
	case "answer_agent", "send_agent":
	default:
		return llm.Response{}, errors.New("unexpected tool")
	}
	return call("wait_agent", map[string]any{"agent_id": p.childID, "timeout_ms": 3000})
}

func messageOptions(t *testing.T, p llm.Provider) Options {
	t.Helper()
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	return Options{Workspace: t.TempDir(), DisableMCP: true, ApprovalMode: "yolo", CustomProvider: p}
}

func TestAgentConversationAndRestart(t *testing.T) {
	p := &messageProvider{auto: true}
	opts := messageOptions(t, p)
	rt, err := New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "root", Prompt: "parent"}, nil)
	closeErr := rt.Close()
	if err != nil || closeErr != nil || len(tr.Tools) != 7 || tr.StopReason != "end_turn" {
		t.Fatal(tr, err, closeErr)
	}
	reopened, err := New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.WaitAgent(t.Context(), "root", p.childID, 0)
	if err != nil || got.Status != "completed" || got.Report != "second result" {
		t.Fatal(got, err)
	}
	if err := reopened.SendAgent(t.Context(), "root", p.childID, "follow-up", nil); err != nil {
		t.Fatalf("persisted scope should allow follow-up after restart: %v", err)
	}
	got, err = reopened.WaitAgent(t.Context(), "root", p.childID, 3*time.Second)
	if err != nil || got.Status != "completed" || got.Report != "second result" {
		t.Fatalf("restarted follow-up = %+v, %v", got, err)
	}
}

func TestAgentQuestionOwnership(t *testing.T) {
	rt, err := New(t.Context(), messageOptions(t, &messageProvider{}))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := rt.RunTurn(ctx, engine.TurnInput{SessionID: "root", Prompt: "parent"}, nil); err != nil {
		t.Fatal(err)
	}
	agents, err := rt.ListAgents(ctx, "root")
	if err != nil || len(agents) != 1 {
		t.Fatal(agents, err)
	}
	id := agents[0].ID
	q, err := rt.WaitAgent(ctx, "root", id, 3*time.Second)
	if err != nil || q.Status != "waiting" || q.QuestionID == "" || q.Report != "" {
		t.Fatal(q, err)
	}
	if _, err := rt.WaitAgent(ctx, "wrong", id, 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if err := rt.AnswerAgent(ctx, "wrong", id, q.QuestionID, "src"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if err := rt.AnswerAgent(ctx, "root", id, "stale", "src"); err == nil {
		t.Fatal("accepted stale answer")
	}
	if err := rt.SendAgent(ctx, "wrong", id, "follow-up", nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if err := rt.SendAgent(ctx, "root", id, "follow-up", nil); !errors.Is(err, engine.ErrSessionBusy) {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if rt.AnswerAgent(ctx, "root", id, q.QuestionID, "src") == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("answers accepted: %d", wins.Load())
	}
	got, err := rt.WaitAgent(ctx, "root", id, 3*time.Second)
	if err != nil || got.Report != "first result" || got.QuestionID != "" {
		t.Fatal(got, err)
	}
	if _, err := rt.SetSessionMode(ctx, "root", "plan"); err != nil {
		t.Fatal(err)
	}
	rt.Redactor.AddSecrets("fixture-secret")
	if err := rt.SendAgent(ctx, "root", id, "narrow", []string{"read_file"}); err != nil {
		t.Fatal(err)
	}
	got, err = rt.WaitAgent(ctx, "root", id, 3*time.Second)
	if err != nil || got.Status != "completed" || got.Report != "result [REDACTED]" {
		t.Fatal(got, err)
	}
}

func TestAgentWaitTimeoutAndStop(t *testing.T) {
	p := &blockingChild{started: make(chan struct{}), finished: make(chan struct{})}
	rt, err := New(t.Context(), messageOptions(t, p))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := rt.RunTurn(ctx, engine.TurnInput{SessionID: "root", Prompt: "parent task", ApprovalMode: "plan"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	agents, err := rt.ListAgents(ctx, "root")
	if err != nil || len(agents) != 1 {
		t.Fatal(agents, err)
	}
	id := agents[0].ID
	got, err := rt.WaitAgent(ctx, "root", id, time.Millisecond)
	if err != nil || !got.TimedOut || got.Status != "running" {
		t.Fatal(got, err)
	}
	if ok, err := rt.StopAgent(ctx, "root", id); !ok || err != nil {
		t.Fatal(ok, err)
	}
	got, err = rt.WaitAgent(ctx, "root", id, 3*time.Second)
	if err != nil || got.Status != "cancelled" || got.Report != "" {
		t.Fatal(got, err)
	}
}

func TestOneShotDeniesBackground(t *testing.T) {
	rt, err := New(t.Context(), messageOptions(t, &messageProvider{}))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	// In one-shot mode (NoBackground=true), background=true gracefully degrades
	// to synchronous execution rather than spawning a detached background agent
	// (so background-only ask_parent inside the child is rejected).
	tr, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "root", Prompt: "parent", NoBackground: true}, nil)
	if err != nil || len(tr.Tools) != 1 || !strings.Contains(tr.Tools[0].Error, "ask_parent requires a background subagent") {
		t.Fatal(tr, err)
	}
	agents, err := rt.ListAgents(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agents {
		if rt.AgentRunning(a.ID) {
			t.Fatalf("expected no running background agent in one-shot mode: %+v", a)
		}
	}
}

func TestStopAgentWaitingForAnswer(t *testing.T) {
	rt, err := New(t.Context(), messageOptions(t, &messageProvider{}))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx := t.Context()
	if _, err := rt.RunTurn(ctx, engine.TurnInput{SessionID: "root", Prompt: "parent"}, nil); err != nil {
		t.Fatal(err)
	}
	agents, err := rt.ListAgents(ctx, "root")
	if err != nil || len(agents) != 1 {
		t.Fatal(agents, err)
	}
	id := agents[0].ID
	q, err := rt.WaitAgent(ctx, "root", id, 3*time.Second)
	if err != nil || q.Status != "waiting" {
		t.Fatal(q, err)
	}
	if ok, err := rt.StopAgent(ctx, "root", id); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := rt.AnswerAgent(ctx, "root", id, q.QuestionID, "late"); err == nil {
		t.Fatal("delivered answer after cancellation")
	}
	rt.agentWG.Wait()
	s, err := rt.WaitAgent(ctx, "root", id, 0)
	if err != nil || s.Status != "cancelled" || s.QuestionID != "" {
		t.Fatal(s, err)
	}
}

type subagentWrapUpProvider struct {
	mu           sync.Mutex
	childSteps   int
	sawTools     []string
	sawFinalNoTl bool
	sawFinalNote bool
	parentRes    []protocol.ToolResult
}

func (*subagentWrapUpProvider) Name() string { return "wrapup" }
func (p *subagentWrapUpProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	// Parent flow: spawn background explore -> list_agents -> wait_agent -> finish.
	if last.Role == protocol.RoleUser && last.Content == "audit parent" {
		return llm.Response{ToolCalls: []protocol.ToolCall{{
			ID: "sp1", Name: "spawn_agent",
			Arguments: map[string]any{"profile": "explore3", "task": "explore repo", "background": true},
		}}}, nil
	}
	if last.Role == protocol.RoleTool && last.ToolRes != nil {
		switch last.ToolRes.Name {
		case "spawn_agent":
			return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "la1", Name: "list_agents", Arguments: map[string]any{}}}}, nil
		case "list_agents":
			p.mu.Lock()
			p.parentRes = append(p.parentRes, *last.ToolRes)
			p.mu.Unlock()
			var agents []AgentSnapshot
			if err := json.Unmarshal([]byte(security.StripUntrustedFrame(last.ToolRes.Content)), &agents); err != nil || len(agents) != 1 {
				return llm.Response{}, fmt.Errorf("bad list_agents: %s", last.ToolRes.Content)
			}
			return llm.Response{ToolCalls: []protocol.ToolCall{{
				ID: "wa1", Name: "wait_agent", Arguments: map[string]any{"agent_id": agents[0].ID, "timeout_ms": 5000},
			}}}, nil
		case "wait_agent":
			p.mu.Lock()
			p.parentRes = append(p.parentRes, *last.ToolRes)
			p.mu.Unlock()
			return llm.Response{Text: "parent complete", StopReason: "end_turn"}, nil
		}
	}

	// Child flow (max_turns = 3): steps 1 & 2 call read_file; step 3 must disable tools and force wrap-up.
	p.mu.Lock()
	p.childSteps++
	step := p.childSteps
	if step == 1 {
		for _, spec := range req.Tools {
			p.sawTools = append(p.sawTools, spec.Name)
		}
	}
	if step == 3 {
		p.sawFinalNoTl = len(req.Tools) == 0
		p.sawFinalNote = strings.Contains(last.Content, "final step limit")
	}
	p.mu.Unlock()

	if step < 3 {
		return llm.Response{ToolCalls: []protocol.ToolCall{{
			ID: fmt.Sprintf("rf%d", step), Name: "read_file", Arguments: map[string]any{"path": "sample.txt"},
		}}}, nil
	}
	return llm.Response{Text: "final synthesized audit report (sample.txt:1)", StopReason: "end_turn"}, nil
}

func TestSubagentReadOnlySchemaWrapUpAndCleanTaint(t *testing.T) {
	if defaultSubagentMaxTurns != 100 {
		t.Fatalf("defaultSubagentMaxTurns = %d, want 100", defaultSubagentMaxTurns)
	}
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "sample.txt"), []byte("line1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfgDir, "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "agents", "explore3.md"), []byte("---\nread_only: true\nmax_turns: 3\n---\nExplore cleanly."), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOTE_CONFIG_DIR", cfgDir)
	t.Setenv("MOTE_DATA_DIR", t.TempDir())

	p := &subagentWrapUpProvider{}
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		DisableMCP:     true,
		ApprovalMode:   "auto",
		CustomProvider: p,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	tr, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "root-clean", Prompt: "audit parent"}, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if tr.Tainted {
		t.Fatal("pure local read-only subagent must NOT taint parent turn")
	}
	if !p.sawFinalNoTl || !p.sawFinalNote {
		t.Fatalf("expected tool-free wrap-up on final subagent step: noTools=%v note=%v steps=%d", p.sawFinalNoTl, p.sawFinalNote, p.childSteps)
	}
	for _, forbidden := range []string{"run_command", "write_file", "edit_file", "delete_file", "move_file", "apply_patch", "git_commit"} {
		if slices.Contains(p.sawTools, forbidden) {
			t.Fatalf("read-only subagent schema must not include %q; got %v", forbidden, p.sawTools)
		}
	}
	if !slices.Contains(p.sawTools, "read_file") || !slices.Contains(p.sawTools, "grep") {
		t.Fatalf("read-only subagent missing core read tools: %v", p.sawTools)
	}
	if len(p.parentRes) != 2 {
		t.Fatalf("expected list_agents and wait_agent results, got %d", len(p.parentRes))
	}
	for _, r := range p.parentRes {
		if r.Tainted || strings.Contains(r.Content, "<untrusted-data") {
			t.Fatalf("clean subagent %s result must not be tainted/framed: %+v", r.Name, r)
		}
	}
	if !strings.Contains(p.parentRes[1].Content, "final synthesized audit report") {
		t.Fatalf("wait_agent missing wrapped-up report: %s", p.parentRes[1].Content)
	}
}

type taintedSubagentProvider struct {
	mu        sync.Mutex
	waitRes   protocol.ToolResult
	syncSpawn bool
}

func (*taintedSubagentProvider) Name() string { return "tainted-sub" }
func (p *taintedSubagentProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	if last.Role == protocol.RoleUser {
		switch last.Content {
		case "spawn tainted":
			return llm.Response{ToolCalls: []protocol.ToolCall{{
				ID: "sp1", Name: "spawn_agent",
				Arguments: map[string]any{"profile": "explore", "task": "fetch external", "background": !p.syncSpawn},
			}}}, nil
		case "fetch external":
			return llm.Response{ToolCalls: []protocol.ToolCall{{
				ID: "ext1", Name: "mock_external", Arguments: map[string]any{},
			}}}, nil
		}
	}
	if last.Role == protocol.RoleTool && last.ToolRes != nil {
		switch last.ToolRes.Name {
		case "mock_external":
			return llm.Response{Text: "external summary", StopReason: "end_turn"}, nil
		case "spawn_agent":
			if p.syncSpawn {
				p.mu.Lock()
				p.waitRes = *last.ToolRes
				p.mu.Unlock()
				return llm.Response{Text: "parent done", StopReason: "end_turn"}, nil
			}
			// Extract child ID from "Started background subagent sub-... (explore) (read-only)"
			fields := strings.Fields(last.ToolRes.Content)
			return llm.Response{ToolCalls: []protocol.ToolCall{{
				ID: "wa1", Name: "wait_agent", Arguments: map[string]any{"agent_id": fields[3], "timeout_ms": 5000},
			}}}, nil
		case "wait_agent":
			p.mu.Lock()
			p.waitRes = *last.ToolRes
			p.mu.Unlock()
			return llm.Response{Text: "parent done", StopReason: "end_turn"}, nil
		}
	}
	return llm.Response{Text: "done", StopReason: "end_turn"}, nil
}

func TestSubagentTaintPropagatesWhenChildConsumesUntrustedData(t *testing.T) {
	for _, syncMode := range []bool{false, true} {
		name := "background_wait_agent"
		if syncMode {
			name = "sync_spawn_agent"
		}
		t.Run(name, func(t *testing.T) {
			p := &taintedSubagentProvider{syncSpawn: syncMode}
			rt, err := New(t.Context(), messageOptions(t, p))
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			rt.Registry.MustRegister(&tools.FuncTool{
				ToolName:  "mock_external",
				Risk:      protocol.RiskRead,
				IsTainted: true,
				ExecuteFn: func(context.Context, map[string]any) (string, error) {
					return "untrusted payload", nil
				},
			})

			tr, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: "root-taint", Prompt: "spawn tainted"}, nil)
			if err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if !tr.Tainted {
				t.Fatalf("expected parent turn to be tainted when child consumed untrusted data")
			}
			if !p.waitRes.Tainted || !strings.Contains(p.waitRes.Content, "<untrusted-data") {
				t.Fatalf("expected tainted & framed child result, got %+v", p.waitRes)
			}
		})
	}
}
