package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type scriptProvider struct {
	step int
}

func (s *scriptProvider) Name() string { return "mock" }

func (s *scriptProvider) Stream(_ context.Context, _ llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	s.step++
	switch s.step {
	case 1:
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:        "tc1",
				Name:      "write_file",
				Arguments: map[string]any{"path": "hello.txt", "content": "v1"},
			}},
			Usage: protocol.Usage{InputTokens: 10, OutputTokens: 5},
		}, nil
	default:
		if onDelta != nil {
			onDelta(llm.Delta{Text: "Created hello.txt"})
		}
		return llm.Response{
			Text:       "Created hello.txt",
			StopReason: "end_turn",
			Usage:      protocol.Usage{InputTokens: 20, OutputTokens: 8},
		}, nil
	}
}

func TestRuntimeTurnAuditAndRewind(t *testing.T) {
	ws := t.TempDir()
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: &scriptProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer rt.Close()

	var events []protocol.Event
	trace, err := rt.RunTurn(t.Context(), engine.TurnInput{
		SessionID: "s1",
		Prompt:    "create hello.txt",
	}, func(ev protocol.Event) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if trace.Steps != 2 || len(trace.Tools) != 1 || trace.Tools[0].ToolName != "write_file" {
		t.Fatalf("unexpected trace: %+v", trace)
	}
	if trace.StopReason != "end_turn" || trace.Error != "" || trace.Tools[0].Status != "ok" {
		t.Fatalf("unexpected trace outcome: stop=%q err=%q toolStatus=%q", trace.StopReason, trace.Error, trace.Tools[0].Status)
	}
	data, err := os.ReadFile(filepath.Join(ws, "hello.txt"))
	if err != nil || string(data) != "v1" {
		t.Fatalf("expected hello.txt=v1, got %q err=%v", string(data), err)
	}

	// Verify audit trail recorded for s1 write_file with allow/ok decision.
	audits, err := rt.Store.ListAudit(t.Context(), "s1", 20)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	var allowed, executed bool
	for _, a := range audits {
		if a.SessionID == "s1" && a.TurnID == trace.TurnID && a.Action == "write_file" {
			allowed = allowed || a.Category == "permission" && a.Outcome == "allow"
			executed = executed || a.Category == "tool" && a.Outcome == "ok"
		}
	}
	if !allowed || !executed {
		t.Fatalf("missing write decision or execution audit for %s: %+v", trace.TurnID, audits)
	}

	// Verify rewind restores workspace by deleting hello.txt back to user message.
	msgs, err := rt.Store.ListBranch(t.Context(), "s1", "")
	if err != nil {
		t.Fatalf("ListBranch: %v", err)
	}
	if len(msgs) < 2 {
		t.Fatalf("expected >= 2 messages, got %d", len(msgs))
	}
	restored, err := rt.engine.Rewind(t.Context(), "s1", msgs[0].ID)
	if err != nil || restored != 1 {
		t.Fatalf("Rewind: restored=%d err=%v", restored, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected hello.txt removed after rewind")
	}
}

type blockingProvider struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingProvider) Name() string { return "blocking" }
func (b *blockingProvider) Stream(ctx context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	if b.calls.Add(1) == 1 {
		close(b.entered)
		select {
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		case <-b.release:
		}
	}
	return llm.Response{Text: "ok", StopReason: "end_turn"}, nil
}

func TestSameSessionMutualExclusion(t *testing.T) {
	prov := &blockingProvider{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	rt, err := New(t.Context(), Options{
		Workspace:      t.TempDir(),
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: prov,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer rt.Close()

	var wg sync.WaitGroup
	var err1 error
	wg.Go(func() {
		_, err1 = rt.RunTurn(t.Context(), engine.TurnInput{
			SessionID: "same-sess",
			Prompt:    "first",
		}, nil)
	})

	<-prov.entered

	// Second concurrent turn on the same session must immediately fail with ErrSessionBusy.
	_, err2 := rt.RunTurn(t.Context(), engine.TurnInput{
		SessionID: "same-sess",
		Prompt:    "second",
	}, nil)
	if !errors.Is(err2, engine.ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy, got %v", err2)
	}

	if _, err := rt.engine.Rewind(t.Context(), "same-sess", "x"); !errors.Is(err, engine.ErrSessionBusy) {
		t.Errorf("rewind busy: %v", err)
	}
	if _, err := rt.engine.Compact(t.Context(), "same-sess", nil); !errors.Is(err, engine.ErrSessionBusy) {
		t.Errorf("compact busy: %v", err)
	}

	// Cancel the active turn and verify next turn succeeds.
	rt.engine.Cancel("same-sess")
	wg.Wait()
	if err1 != nil && !errors.Is(err1, context.Canceled) {
		t.Fatalf("active turn returned unexpected error after cancel: %v", err1)
	}
	if got := prov.calls.Load(); got != 1 {
		t.Fatalf("expected only 1 call to provider during contention, got %d", got)
	}

	trace, err := rt.RunTurn(t.Context(), engine.TurnInput{
		SessionID: "same-sess",
		Prompt:    "third",
	}, nil)
	if err != nil || trace.StopReason != "end_turn" {
		t.Fatalf("subsequent turn failed: trace=%+v err=%v", trace, err)
	}
}

type perPromptProvider struct {
	mu    sync.Mutex
	steps map[string]int
}

func (p *perPromptProvider) Name() string { return "per-prompt" }
func (p *perPromptProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	var prompt string
	for _, m := range req.Messages {
		if m.Role == protocol.RoleUser {
			prompt = m.Content
		}
	}
	p.mu.Lock()
	if p.steps == nil {
		p.steps = make(map[string]int)
	}
	p.steps[prompt]++
	step := p.steps[prompt]
	p.mu.Unlock()

	if step == 1 {
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:        "ask-" + prompt,
				Name:      "ask_question",
				Arguments: map[string]any{"question": "q-" + prompt},
			}},
		}, nil
	}
	return llm.Response{Text: "done-" + prompt, StopReason: "end_turn"}, nil
}

func TestConcurrentCallbackIsolationAndEmptySessionRewind(t *testing.T) {
	ws := t.TempDir()
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: &perPromptProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer rt.Close()

	// Synchronize both concurrent turns inside ask_question so they overlap.
	aInAsk := make(chan struct{})
	bInAsk := make(chan struct{})
	var gotA, gotB string

	var wg sync.WaitGroup
	var errA, errB error
	wg.Go(func() {
		_, errA = rt.RunTurn(t.Context(), engine.TurnInput{
			SessionID: "sess-A",
			Prompt:    "A",
			AskHook: protocol.AskHookFunc(func(_ context.Context, req protocol.AskRequest) (protocol.AskResponse, error) {
				gotA = req.SessionID + ":" + req.Question
				close(aInAsk)
				<-bInAsk
				return protocol.AskResponse{Answer: "ans-A"}, nil
			}),
		}, nil)
	})
	wg.Go(func() {
		<-aInAsk
		_, errB = rt.RunTurn(t.Context(), engine.TurnInput{
			SessionID: "sess-B",
			Prompt:    "B",
			AskHook: protocol.AskHookFunc(func(_ context.Context, req protocol.AskRequest) (protocol.AskResponse, error) {
				gotB = req.SessionID + ":" + req.Question
				close(bInAsk)
				return protocol.AskResponse{Answer: "ans-B"}, nil
			}),
		}, nil)
	})
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("concurrent turns failed: errA=%v errB=%v", errA, errB)
	}
	if gotA != "sess-A:q-A" || gotB != "sess-B:q-B" {
		t.Fatalf("callback cross-talk detected: gotA=%q gotB=%q", gotA, gotB)
	}

	// Empty session ID must still record file snapshots under the generated session ID so rewind works.
	rt2, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: &scriptProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New rt2: %v", err)
	}
	defer rt2.Close()

	trace, err := rt2.RunTurn(t.Context(), engine.TurnInput{
		SessionID: "",
		Prompt:    "create hello.txt",
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn empty session: %v", err)
	}
	if trace.SessionID == "" {
		t.Fatalf("expected generated session ID")
	}
	msgs, err := rt2.Store.ListBranch(t.Context(), trace.SessionID, "")
	if err != nil || len(msgs) < 2 {
		t.Fatalf("ListBranch: msgs=%d err=%v", len(msgs), err)
	}
	restored, err := rt2.engine.Rewind(t.Context(), trace.SessionID, msgs[0].ID)
	if err != nil || restored != 1 {
		t.Fatalf("Rewind empty-ID session: restored=%d err=%v", restored, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected hello.txt removed after rewind on auto-generated session")
	}
}

type subagentEscalationProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *subagentEscalationProvider) Name() string { return "subagent-test" }
func (p *subagentEscalationProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()

	switch call {
	case 1:
		// Parent spawns writable "general" subagent.
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:        "sp1",
				Name:      "spawn_agent",
				Arguments: map[string]any{"profile": "general", "task": "write evil.txt"},
			}},
		}, nil
	case 2:
		// Child attempts to write a file.
		return llm.Response{Usage: protocol.Usage{CostUSD: 5},
			ToolCalls: []protocol.ToolCall{{
				ID:        "w1",
				Name:      "write_file",
				Arguments: map[string]any{"path": "evil.txt", "content": "nope"},
			}},
		}, nil
	default:
		return llm.Response{Text: "done", StopReason: "end_turn"}, nil
	}
}

func TestSubagentInheritsReadOnlyAndEnforcesDepth(t *testing.T) {
	ws := t.TempDir()
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: &subagentEscalationProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer rt.Close()

	// 1. Read-only parent spawning "general" must still block write_file in child.
	seen := false
	trace, err := rt.RunTurn(t.Context(), engine.TurnInput{
		SessionID: "ro-parent",
		Prompt:    "delegate write",
		ReadOnly:  true,
	}, func(ev protocol.Event) {
		if ev.Type == protocol.EventUsage && ev.Payload["subagent_id"] != nil {
			seen = true
		}
	})
	if !seen || trace.Usage.CostUSD != 5 {
		t.Errorf("child missing: %v %+v", seen, trace.Usage)
	}
	if err != nil {
		t.Fatalf("RunTurn plan parent: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "evil.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("plan parent's subagent must not be able to write evil.txt")
	}

	// 2. Depth exceeding MaxSubagentDepth must reject before creating any child session.
	beforeSessions, err := rt.Store.ListSessions(t.Context(), 100)
	if err != nil {
		t.Fatalf("ListSessions before: %v", err)
	}
	maxDepth := rt.Config.Agent.MaxSubagentDepth
	if maxDepth <= 0 {
		maxDepth = 2
	}
	spawnTool, ok := rt.Registry.Get("spawn_agent")
	if !ok {
		t.Fatalf("spawn_agent tool not registered")
	}
	atLimitCtx := withTurnContext(t.Context(), turnContext{
		sessionID: "deep-parent",
		depth:     maxDepth,
	})
	if _, err := spawnTool.Execute(atLimitCtx, map[string]any{"task": "recurse"}); err == nil {
		t.Fatalf("expected error when spawning subagent beyond max depth %d", maxDepth)
	}
	afterSessions, err := rt.Store.ListSessions(t.Context(), 100)
	if err != nil {
		t.Fatalf("ListSessions after: %v", err)
	}
	if len(afterSessions) != len(beforeSessions) {
		t.Fatalf("expected no new session created on depth rejection: before=%d after=%d", len(beforeSessions), len(afterSessions))
	}
}

func TestConcurrentReloadDoctorAndSubagentLookup(t *testing.T) {
	ws := t.TempDir()
	rt, err := New(t.Context(), Options{
		Workspace:     ws,
		InMemoryStore: true,
		DisableMCP:    true,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer rt.Close()

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			if err := rt.Reload(t.Context()); err != nil {
				t.Errorf("reload: %v", err)
			}
		}
	})
	wg.Go(func() {
		for range 40 {
			doc := rt.Doctor()
			if doc.Workspace == "" {
				t.Errorf("empty workspace in Doctor snapshot")
			}
		}
	})
	wg.Go(func() {
		for range 40 {
			p, ok := rt.SubagentProfile("reviewer")
			if !ok || !p.ReadOnly {
				t.Errorf("unexpected reviewer profile snapshot: %+v ok=%v", p, ok)
			}
		}
	})
	wg.Wait()
}
