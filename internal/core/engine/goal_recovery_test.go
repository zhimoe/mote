package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

type overflowPruneProvider struct {
	calls        int
	summaryCalls int
	overflowed   bool
}

func (*overflowPruneProvider) Name() string { return "overflow-prune" }
func (p *overflowPruneProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls++
	if len(req.Tools) == 0 {
		p.summaryCalls++
		return llm.Response{Text: "## Goal\nsummary"}, nil
	}
	// Emit 3 tool calls so the first tool output becomes older than keepRecentTurns=2.
	if p.calls <= 3 {
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:        fmt.Sprintf("call_%d", p.calls),
				Name:      "big_read",
				Arguments: map[string]any{"n": p.calls},
			}},
		}, nil
	}
	// On call 4, simulate 413 context overflow once.
	if !p.overflowed {
		p.overflowed = true
		return llm.Response{}, &llm.APIError{
			Provider:   "mock",
			StatusCode: 413,
			Kind:       llm.ErrKindContextOverflow,
			Message:    "context length exceeded",
		}
	}
	// On retry after L1 pruning, verify older tool output was omitted without calling LLM summarizer.
	foundOmitted := false
	for _, m := range req.Messages {
		if m.ToolRes != nil && strings.Contains(m.ToolRes.Content, "[old tool output omitted:") {
			foundOmitted = true
			break
		}
	}
	if !foundOmitted {
		return llm.Response{}, errors.New("expected aggressively pruned tool output on retry")
	}
	return llm.Response{Text: "recovered via L1 prune", StopReason: "end_turn"}, nil
}

func TestOverflowLadderPrunesBeforeCompacting(t *testing.T) {
	e, _ := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.CompactThreshold = 0
	e.cfg.Agent.ToolResultBudgetTokens = 0
	prov := &overflowPruneProvider{}
	e.SetProvider("mock", "model", prov)
	e.registry.MustRegister(&tools.FuncTool{
		ToolName:    "big_read",
		Risk:        protocol.RiskRead,
		SkipConfirm: true,
		ExecuteFn: func(_ context.Context, _ map[string]any) (string, error) {
			return strings.Repeat("line of output\n", 100), nil
		},
	})

	trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-l1-prune", Prompt: "inspect"}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if trace.StopReason != "end_turn" {
		t.Fatalf("stop reason = %s, want end_turn", trace.StopReason)
	}
	if prov.summaryCalls != 0 {
		t.Fatalf("L1 prune should avoid LLM compaction call, got summaryCalls=%d", prov.summaryCalls)
	}
	found := false
	for _, tr := range trace.Transitions {
		if tr.Reason == "overflow_prune_retry" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing overflow_prune_retry transition: %+v", trace.Transitions)
	}
}

type halvedCompactProvider struct {
	calls        int
	summaryCalls int
	overflowed   bool
	summarySizes []int
}

func (*halvedCompactProvider) Name() string { return "halved-compact" }
func (p *halvedCompactProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls++
	if len(req.Tools) == 0 {
		p.summaryCalls++
		size := 0
		if len(req.Messages) > 0 {
			size = len(req.Messages[0].Content)
		}
		p.summarySizes = append(p.summarySizes, size)
		// First summarizer call overflows; halved second call succeeds.
		if p.summaryCalls == 1 {
			return llm.Response{}, &llm.APIError{
				Provider:   "mock",
				StatusCode: 413,
				Kind:       llm.ErrKindContextOverflow,
				Message:    "prompt too long for summarizer",
			}
		}
		return llm.Response{Text: "## Goal\ncompacted with halved limit"}, nil
	}
	if p.calls <= 2 {
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:        fmt.Sprintf("short_%d", p.calls),
				Name:      "tiny",
				Arguments: map[string]any{"n": p.calls},
			}},
		}, nil
	}
	if !p.overflowed {
		p.overflowed = true
		return llm.Response{}, &llm.APIError{
			Provider:   "mock",
			StatusCode: 413,
			Kind:       llm.ErrKindContextOverflow,
			Message:    "context length exceeded",
		}
	}
	return llm.Response{Text: "done after halved compact", StopReason: "end_turn"}, nil
}

func TestOverflowLadderHalvedCompactionFallback(t *testing.T) {
	e, _ := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.CompactThreshold = 0
	e.cfg.Agent.CompactInputChars = 20000
	e.cfg.Agent.CompactMaxFailures = 3
	prov := &halvedCompactProvider{}
	e.SetProvider("mock", "model", prov)
	e.registry.MustRegister(&tools.FuncTool{
		ToolName:    "tiny",
		Risk:        protocol.RiskRead,
		SkipConfirm: true,
		ExecuteFn: func(_ context.Context, _ map[string]any) (string, error) {
			return "ok", nil
		},
	})

	trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-l3-halved", Prompt: "work"}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if trace.StopReason != "end_turn" {
		t.Fatalf("stop reason = %s", trace.StopReason)
	}
	if prov.summaryCalls != 2 {
		t.Fatalf("expected 2 summarizer calls (L2 fail + L3 halved), got %d", prov.summaryCalls)
	}
	found := false
	for _, tr := range trace.Transitions {
		if tr.Reason == "overflow_compact_halved_retry" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing overflow_compact_halved_retry transition: %+v", trace.Transitions)
	}
}

type truncatedArgsProvider struct {
	calls int
	reqs  []llm.Request
}

func (*truncatedArgsProvider) Name() string { return "truncated-args" }
func (p *truncatedArgsProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls++
	p.reqs = append(p.reqs, req)
	if p.calls == 1 {
		return llm.Response{}, &llm.InvalidToolArgsError{
			ToolName: "write_file",
			Err:      errors.New("unexpected EOF"),
		}
	}
	return llm.Response{Text: "split write completed", StopReason: "end_turn"}, nil
}

func TestTruncatedToolArgsRetryGuidesSplitWrite(t *testing.T) {
	e, _ := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.MaxOutputTokensBoost = 4096
	e.cfg.Profiles["mock"] = config.ProviderProfile{Provider: config.ProviderOpenAI, Model: "model", MaxTokens: 2048}
	prov := &truncatedArgsProvider{}
	e.SetProvider("mock", "model", prov)

	trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-trunc-args", Prompt: "write big file"}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if trace.StopReason != "end_turn" || prov.calls != 2 {
		t.Fatalf("stop=%s calls=%d", trace.StopReason, prov.calls)
	}
	if prov.reqs[1].MaxTokens != 2048+4096 {
		t.Fatalf("expected boosted MaxTokens 6144 on retry, got %d", prov.reqs[1].MaxTokens)
	}
	lastMsg := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Content
	if !strings.Contains(lastMsg, "smaller chunks") {
		t.Fatalf("expected split-write guidance in retry message, got %q", lastMsg)
	}
	found := false
	for _, tr := range trace.Transitions {
		if tr.Reason == "truncated_tool_args_retry" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing truncated_tool_args_retry transition: %+v", trace.Transitions)
	}
}

type oscillatingErrorProvider struct {
	calls    int
	sawNudge bool
}

func (*oscillatingErrorProvider) Name() string { return "oscillating" }
func (p *oscillatingErrorProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls++
	for _, m := range req.Messages {
		if strings.Contains(m.Content, "same error pattern multiple times") {
			p.sawNudge = true
		}
	}
	// Vary the argument each time so exact-signature loop detection does not fire,
	// while the tool keeps returning the same error fingerprint.
	return llm.Response{
		ToolCalls: []protocol.ToolCall{{
			ID:        fmt.Sprintf("osc_%d", p.calls),
			Name:      "flaky_check",
			Arguments: map[string]any{"attempt": p.calls},
		}},
	}, nil
}

func TestSemanticLoopNudgeAndStop(t *testing.T) {
	e, _ := newTestEngineWithSQLite(t, t.TempDir())
	prov := &oscillatingErrorProvider{}
	e.SetProvider("mock", "model", prov)
	e.registry.MustRegister(&tools.FuncTool{
		ToolName:    "flaky_check",
		Risk:        protocol.RiskRead,
		SkipConfirm: true,
		ExecuteFn: func(_ context.Context, args map[string]any) (string, error) {
			return "", fmt.Errorf("compile failed: undefined symbol foo\nattempt=%v", args["attempt"])
		},
	})

	trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-semantic-loop", Prompt: "fix build", MaxTurns: 10}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if trace.StopReason != "loop_detected" {
		t.Fatalf("stop reason = %s, want loop_detected", trace.StopReason)
	}
	if !prov.sawNudge {
		t.Fatal("expected semantic loop nudge message before stopping")
	}
	found := false
	for _, tr := range trace.Transitions {
		if tr.Reason == "semantic_loop_nudge" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing semantic_loop_nudge transition: %+v", trace.Transitions)
	}
}
