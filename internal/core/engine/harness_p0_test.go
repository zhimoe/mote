package engine

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
)

func TestTokenEstimationUnicodeAndImages(t *testing.T) {
	ascii := estimateTextTokens(strings.Repeat("a", 400))
	if ascii != 100 {
		t.Fatalf("ascii estimate = %d, want 100", ascii)
	}
	cjk := estimateTextTokens(strings.Repeat("中", 100))
	if cjk != 100 {
		t.Fatalf("cjk estimate = %d, want 100", cjk)
	}
	if cjk <= estimateTextTokens(strings.Repeat("中", 30)) {
		t.Fatal("cjk estimate did not scale")
	}
	img := protocol.Message{Images: []protocol.ImageAttachment{{MIMEType: "image/png", Data: strings.Repeat("A", 1<<20)}}}
	if got := messageTokens(img); got != imageTokenBudget {
		t.Fatalf("image message tokens = %d, want %d (base64 must not count)", got, imageTokenBudget)
	}
}

type truncatingProvider struct {
	calls        int
	reqs         []llm.Request
	firstText    string
	secondText   string
	secondStop   string
	expectHeader string
}

func (p *truncatingProvider) Name() string { return "truncate-mock" }
func (p *truncatingProvider) Stream(_ context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	p.calls++
	p.reqs = append(p.reqs, req)
	if p.calls == 1 {
		if emit != nil && p.firstText != "" {
			emit(llm.Delta{Text: p.firstText})
		}
		return llm.Response{Text: p.firstText, StopReason: "length"}, nil
	}
	if p.expectHeader != "" {
		last := req.Messages[len(req.Messages)-1]
		if !strings.Contains(last.Content, p.expectHeader) {
			return llm.Response{}, fmt.Errorf("continuation prompt missing: %q", last.Content)
		}
	}
	if emit != nil && p.secondText != "" {
		emit(llm.Delta{Text: p.secondText})
	}
	return llm.Response{Text: p.secondText, StopReason: p.secondStop}, nil
}

type boostFallbackProvider struct {
	calls     int
	maxTokens []int
}

func (*boostFallbackProvider) Name() string { return "boost-fallback" }
func (p *boostFallbackProvider) Stream(_ context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	p.calls++
	p.maxTokens = append(p.maxTokens, req.MaxTokens)
	switch p.calls {
	case 1:
		if emit != nil {
			emit(llm.Delta{Text: "partial"})
		}
		return llm.Response{Text: "partial", StopReason: "length"}, nil
	case 2:
		return llm.Response{}, &llm.APIError{Provider: "mock", StatusCode: 400, Kind: llm.ErrKindBadRequest, Message: "max_tokens too large"}
	default:
		if emit != nil {
			emit(llm.Delta{Text: "complete"})
		}
		return llm.Response{Text: "complete", StopReason: "end_turn"}, nil
	}
}

func TestMaxOutputContinuationAndUpgrade(t *testing.T) {
	t.Run("continuation", func(t *testing.T) {
		e, st := newTestEngineWithSQLite(t, t.TempDir())
		prov := &truncatingProvider{firstText: "first part ", secondText: "second part", secondStop: "end_turn", expectHeader: "cut off by the output token limit"}
		e.SetProvider("mock", "model", prov)
		trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-cont", Prompt: "write"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if prov.calls != 2 || trace.StopReason != "end_turn" {
			t.Fatalf("calls=%d stop=%s", prov.calls, trace.StopReason)
		}
		found := false
		for _, tr := range trace.Transitions {
			if tr.Reason == "max_output_continuation" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing max_output_continuation transition: %+v", trace.Transitions)
		}
		msgs, err := st.ListBranch(t.Context(), "s-cont", "")
		if err != nil || len(msgs) != 3 || msgs[1].Content != "first part " || msgs[2].Content != "second part" {
			t.Fatalf("branch messages: %+v %v", msgs, err)
		}
	})

	t.Run("reasoning-only truncation skips empty assistant turn", func(t *testing.T) {
		e, st := newTestEngineWithSQLite(t, t.TempDir())
		prov := &truncatingProvider{firstText: "", secondText: "finished", secondStop: "end_turn", expectHeader: "before producing a final answer"}
		e.SetProvider("mock", "model", prov)
		trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-empty-trunc", Prompt: "work"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if prov.calls != 2 || trace.StopReason != "end_turn" {
			t.Fatalf("calls=%d stop=%s", prov.calls, trace.StopReason)
		}
		msgs, err := st.ListBranch(t.Context(), "s-empty-trunc", "")
		if err != nil || len(msgs) != 2 || msgs[1].Role != protocol.RoleAssistant || msgs[1].Content != "finished" {
			t.Fatalf("empty assistant turn persisted: %+v %v", msgs, err)
		}
	})

	t.Run("boost rejected falls back", func(t *testing.T) {
		e, _ := newTestEngineWithSQLite(t, t.TempDir())
		e.cfg.Agent.MaxOutputTokensBoost = 500
		e.cfg.Profiles["mock"] = config.ProviderProfile{Provider: config.ProviderOpenAI, Model: "model", MaxTokens: 1000}
		prov := &boostFallbackProvider{}
		e.SetProvider("mock", "model", prov)
		trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-boost-fallback", Prompt: "write"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if prov.calls != 3 || prov.maxTokens[0] != 1000 || prov.maxTokens[1] != 1500 || prov.maxTokens[2] != 1000 {
			t.Fatalf("calls=%d maxTokens=%v", prov.calls, prov.maxTokens)
		}
		if trace.StopReason != "end_turn" {
			t.Fatalf("stop=%s", trace.StopReason)
		}
		found := false
		for _, tr := range trace.Transitions {
			if tr.Reason == "max_output_limit_fallback" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing fallback transition: %+v", trace.Transitions)
		}
	})

	t.Run("bounded", func(t *testing.T) {
		e, _ := newTestEngineWithSQLite(t, t.TempDir())
		e.cfg.Agent.MaxOutputContinuations = 0
		prov := &truncatingProvider{firstText: "only", secondStop: "end_turn"}
		e.SetProvider("mock", "model", prov)
		trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-bound", Prompt: "write"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if prov.calls != 1 || trace.StopReason != "length" {
			t.Fatalf("calls=%d stop=%s", prov.calls, trace.StopReason)
		}
	})

	t.Run("upgrade", func(t *testing.T) {
		e, _ := newTestEngineWithSQLite(t, t.TempDir())
		e.cfg.Agent.MaxOutputTokensBoost = 500
		e.cfg.Profiles["mock"] = config.ProviderProfile{Provider: config.ProviderOpenAI, Model: "model", MaxTokens: 1000}
		prov := &truncatingProvider{firstText: "first", secondText: "second", secondStop: "end_turn", expectHeader: "cut off by the output token limit"}
		e.SetProvider("mock", "model", prov)
		trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-boost", Prompt: "write"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if prov.calls != 2 || prov.reqs[0].MaxTokens != 1000 || prov.reqs[1].MaxTokens != 1500 {
			t.Fatalf("max tokens: %+v", []int{prov.reqs[0].MaxTokens, prov.reqs[1].MaxTokens})
		}
		found := false
		for _, tr := range trace.Transitions {
			if tr.Reason == "max_output_limit_upgrade" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing upgrade transition: %+v", trace.Transitions)
		}
	})
}

type failingCompactProvider struct{ calls int }

func (*failingCompactProvider) Name() string { return "failing-compact" }
func (p *failingCompactProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls++
	if len(req.Tools) == 0 {
		return llm.Response{}, errors.New("summarizer unavailable")
	}
	return llm.Response{ToolCalls: []protocol.ToolCall{{ID: fmt.Sprintf("c%d", p.calls), Name: "noop"}}}, nil
}

func TestCompactionFailureCircuitBreaker(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.CompactThreshold = 1
	e.cfg.Agent.CompactMaxFailures = 2
	prov := &failingCompactProvider{}
	e.SetProvider("mock", "model", prov)
	e.registry.Register(&tools.FuncTool{ToolName: "noop", Risk: protocol.RiskRead, ExecuteFn: func(context.Context, map[string]any) (string, error) {
		return strings.Repeat("x", 50), nil
	}})
	trace, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-compact-fail", Prompt: "work", MaxTurns: 10}, nil)
	if err == nil || !strings.Contains(err.Error(), "context compaction failed 2 times") {
		t.Fatalf("expected compaction circuit breaker error, got %v trace=%+v", err, trace)
	}
	if trace.StopReason != "error" {
		t.Fatalf("stop reason = %s", trace.StopReason)
	}
	reasons := map[string]bool{}
	for _, tr := range trace.Transitions {
		reasons[tr.Reason] = true
	}
	if !reasons["compact_failed"] || !reasons["compact_limit_reached"] {
		t.Fatalf("transitions missing breaker reasons: %+v", trace.Transitions)
	}
	msgs, err := st.ListBranch(t.Context(), "s-compact-fail", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Kind == "compaction" {
			t.Fatalf("failed compaction wrote a node: %+v", m)
		}
	}
}

type summaryCaptureProvider struct {
	reqs []llm.Request
}

func (*summaryCaptureProvider) Name() string { return "summary-capture" }
func (p *summaryCaptureProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.reqs = append(p.reqs, req)
	return llm.Response{Text: "## Goal\ndurable summary", StopReason: "end_turn"}, nil
}

func TestCompactStructuredTemplateBudgetAndCheckpoint(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.CompactMaxTokens = 2048
	e.cfg.Agent.CompactInputChars = 4000
	prov := &summaryCaptureProvider{}
	e.SetProvider("mock", "model", prov)
	e.SetCheckpointSource(func(context.Context, string) string {
		return "Recent files: a.go, b.go\nBackground jobs: job-1 (go test)"
	})
	e.ensureSessionForTest(t, "s-sum")
	now := time.Now().UTC()
	for _, msg := range []protocol.Message{
		{ID: "m1", SessionID: "s-sum", Role: protocol.RoleUser, Content: "original task", CreatedAt: now},
		{ID: "m2", ParentID: "m1", SessionID: "s-sum", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.go"}}}, CreatedAt: now},
		{ID: "m3", ParentID: "m2", SessionID: "s-sum", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "read_file", Content: "checkpoint-data"}, CreatedAt: now},
		{ID: "m4", ParentID: "m3", SessionID: "s-sum", Role: protocol.RoleAssistant, Content: "done", CreatedAt: now},
	} {
		if err := st.AppendMessage(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	head, err := e.Compact(t.Context(), "s-sum", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("summary requests = %d", len(prov.reqs))
	}
	req := prov.reqs[0]
	for _, section := range []string{"## Goal", "## Completed", "## Files Modified or Read", "## Pending / Blocked"} {
		if !strings.Contains(req.System, section) {
			t.Fatalf("summary prompt missing %q", section)
		}
	}
	if req.MaxTokens != 2048 {
		t.Fatalf("summary MaxTokens = %d", req.MaxTokens)
	}
	if !strings.Contains(req.Messages[0].Content, "checkpoint-data") {
		t.Fatalf("summary input lost transcript: %s", req.Messages[0].Content)
	}
	msgs, err := st.ListBranch(t.Context(), "s-sum", head)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 || msgs[len(msgs)-1].Kind != "compaction" {
		t.Fatalf("missing compaction node: %+v", msgs)
	}
	content := msgs[len(msgs)-1].Content
	if !strings.Contains(content, "durable summary") || !strings.Contains(content, "Runtime Checkpoint") || !strings.Contains(content, "Recent files: a.go, b.go") {
		t.Fatalf("compaction content missing checkpoint: %s", content)
	}
}

func (e *Engine) ensureSessionForTest(t *testing.T, sid string) {
	t.Helper()
	if _, err := e.store.GetSession(t.Context(), sid); err == nil {
		return
	}
	if _, err := e.EnsureSession(t.Context(), sid, "test", "", ""); err != nil {
		t.Fatal(err)
	}
}

type partialCancelProvider struct{}

func (*partialCancelProvider) Name() string { return "partial" }
func (*partialCancelProvider) Stream(ctx context.Context, _ llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	if emit != nil {
		emit(llm.Delta{Text: "partial answer"})
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func TestCancellationPreservesPartialAssistantText(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	e.SetProvider("mock", "model", &partialCancelProvider{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	trace, err := e.RunTurn(ctx, TurnInput{SessionID: "s-cancel-text", Prompt: "stream"}, func(ev protocol.Event) {
		if ev.Type == protocol.EventTextDelta {
			cancel()
		}
	})
	if err == nil || trace.StopReason != "cancelled" {
		t.Fatalf("cancel result: stop=%s err=%v", trace.StopReason, err)
	}
	msgs, err := st.ListBranch(t.Context(), "s-cancel-text", "")
	if err != nil || len(msgs) < 2 {
		t.Fatalf("branch: %+v %v", msgs, err)
	}
	last := msgs[len(msgs)-1]
	if last.Role != protocol.RoleAssistant || !strings.Contains(last.Content, "partial answer") {
		t.Fatalf("partial text not preserved: %+v", last)
	}
	history, err := e.buildContextMessages(t.Context(), "s-cancel-text", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != len(msgs) {
		t.Fatalf("paired history changed: %d vs %d", len(history), len(msgs))
	}
}

func TestPrefixDigestStableAcrossModeAndDynamicPrompt(t *testing.T) {
	e, _ := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.CompactThreshold = 0
	prov := &okProvider{}
	e.SetProvider("mock", "model", prov)
	tr1, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-prefix1", Prompt: "one"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr2, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s-prefix2", Prompt: "two", ApprovalMode: "plan", SystemExtra: "dynamic extra"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr1.PrefixDigest == "" || tr1.PrefixDigest != tr2.PrefixDigest {
		t.Fatalf("prefix digest changed across dynamic prompt: %q vs %q", tr1.PrefixDigest, tr2.PrefixDigest)
	}
}

func TestToolResultPruningPersistsAndForks(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.ToolResultBudgetTokens = 80
	e.ensureSessionForTest(t, "s-prune")
	now := time.Now().UTC()
	msgs := []protocol.Message{
		{ID: "u1", SessionID: "s-prune", Role: protocol.RoleUser, Content: "task", CreatedAt: now},
		{ID: "a1", ParentID: "u1", SessionID: "s-prune", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "grep", Arguments: map[string]any{"pattern": "x"}}}, CreatedAt: now},
		{ID: "t1", ParentID: "a1", SessionID: "s-prune", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "grep", Content: strings.Repeat("old output ", 100)}, CreatedAt: now},
		{ID: "a2", ParentID: "t1", SessionID: "s-prune", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c2", Name: "grep", Arguments: map[string]any{"pattern": "y"}}}, CreatedAt: now},
		{ID: "t2", ParentID: "a2", SessionID: "s-prune", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c2", Name: "grep", Content: "fresh output"}, CreatedAt: now},
	}
	for _, m := range msgs {
		if err := st.AppendMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	history, err := e.buildContextMessages(t.Context(), "s-prune", "")
	if err != nil {
		t.Fatal(err)
	}
	pruned := e.pruneToolResults(t.Context(), "s-prune", history)
	replaced := false
	for _, m := range pruned {
		if m.ID == "t1" && m.ToolRes != nil {
			replaced = strings.Contains(m.ToolRes.Content, "[old tool output omitted:") &&
				strings.Contains(m.ToolRes.Content, `tool=grep("x")`)
		}
		if m.ID == "t2" && (m.ToolRes == nil || m.ToolRes.Content != "fresh output") {
			t.Fatal("recent tool result was pruned")
		}
	}
	if !replaced {
		t.Fatal("old tool result was not replaced with tool-labeled placeholder")
	}
	items, err := st.(store.ContextReplacementStore).ListContextReplacements(t.Context(), "s-prune")
	if err != nil || len(items) != 1 || items[0].MessageID != "t1" || items[0].Reason != "tool_budget" {
		t.Fatalf("replacement records: %+v %v", items, err)
	}
	// Rebuilding context applies the persisted replacement.
	rebuilt, err := e.buildContextMessages(t.Context(), "s-prune", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rebuilt {
		if m.ID == "t1" && (m.ToolRes == nil || !strings.Contains(m.ToolRes.Content, "[old tool output omitted:")) {
			t.Fatalf("replacement not applied on rebuild: %+v", m.ToolRes)
		}
	}
	// Fork copies replacement records with remapped message IDs.
	fork, err := e.Fork(t.Context(), "s-prune", "", "")
	if err != nil {
		t.Fatal(err)
	}
	forkItems, err := st.(store.ContextReplacementStore).ListContextReplacements(t.Context(), fork.ID)
	if err != nil || len(forkItems) != 1 || forkItems[0].MessageID == "t1" {
		t.Fatalf("fork replacement records: %+v %v", forkItems, err)
	}
	forkMsgs, err := e.buildContextMessages(t.Context(), fork.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range forkMsgs {
		if m.ToolRes != nil && strings.Contains(m.ToolRes.Content, "[old tool output omitted:") {
			found = true
		}
	}
	if !found {
		t.Fatal("fork did not apply copied replacement")
	}
}

func TestEffectiveCompactThresholdAndReadFilePlaceholder(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Profiles["deepseek"] = config.ProviderProfile{Provider: config.ProviderDeepSeek, Model: "deepseek-flash", ContextWindow: 1000000}
	e.SetProvider("deepseek", "deepseek-flash", &deadlineProbeProvider{})
	if got := e.effectiveCompactThreshold("s-scale"); got != maxAutoCompactThreshold {
		t.Fatalf("1M context window effectiveCompactThreshold = %d, want %d", got, maxAutoCompactThreshold)
	}

	e.cfg.Agent.CompactThreshold = 60000
	if got := e.effectiveCompactThreshold("s-scale"); got != 60000 {
		t.Fatalf("explicit non-default CompactThreshold = %d, want 60000", got)
	}

	e.cfg.Agent.ToolResultBudgetTokens = 80
	e.ensureSessionForTest(t, "s-label")
	now := time.Now().UTC()
	msgs := []protocol.Message{
		{ID: "u1", SessionID: "s-label", Role: protocol.RoleUser, Content: "audit", CreatedAt: now},
		{ID: "a1", ParentID: "u1", SessionID: "s-label", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{
			ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "crates/ris-core/src/runtime.rs", "start_line": float64(100), "end_line": float64(300)},
		}}, CreatedAt: now},
		{ID: "t1", ParentID: "a1", SessionID: "s-label", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "read_file", Content: strings.Repeat("code line\n", 80)}, CreatedAt: now},
		{ID: "a2", ParentID: "t1", SessionID: "s-label", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c2", Name: "read_file", Arguments: map[string]any{"path": "other.rs"}}}, CreatedAt: now},
		{ID: "t2", ParentID: "a2", SessionID: "s-label", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c2", Name: "read_file", Content: "fresh"}, CreatedAt: now},
	}
	for _, m := range msgs {
		if err := st.AppendMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	history, err := e.buildContextMessages(t.Context(), "s-label", "")
	if err != nil {
		t.Fatal(err)
	}
	pruned := e.pruneToolResults(t.Context(), "s-label", history)
	for _, m := range pruned {
		if m.ID == "t1" {
			want := "tool=read_file(crates/ris-core/src/runtime.rs:100-300)"
			if m.ToolRes == nil || !strings.Contains(m.ToolRes.Content, want) {
				t.Fatalf("expected %q in pruned placeholder, got %q", want, m.ToolRes.Content)
			}
		}
	}

	// Explicit compact_threshold=100000 in JSON must NOT auto-scale even on 1M window.
	cfgDir := t.TempDir()
	cfgFile := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(cfgFile, []byte(`{"agent":{"compact_threshold":100000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedCfg, _, err := config.Load(t.TempDir(), cfgFile, false)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	e.cfg.Agent = loadedCfg.Agent
	if got := e.effectiveCompactThreshold("s-scale"); got != 100000 {
		t.Fatalf("explicit JSON compact_threshold=100000 scaled to %d, want 100000", got)
	}

	// CJK / multi-byte UTF-8 tool args must clip on rune boundaries and marshal cleanly under json/v2.
	cjkPattern := strings.Repeat("审批流程验证边界", 10)
	cjkLabel := summarizeToolCallLabel(protocol.ToolCall{
		Name:      "grep",
		Arguments: map[string]any{"pattern": cjkPattern, "path": strings.Repeat("中文目录/", 20) + "测试文件.go"},
	})
	if !utf8.ValidString(cjkLabel) {
		t.Fatalf("clipped CJK label contains invalid UTF-8: %q", cjkLabel)
	}
	if _, err := json.Marshal(map[string]string{"content": formatOmittedToolPlaceholder(cjkLabel, "m1", 1024, "")}); err != nil {
		t.Fatalf("json/v2 marshal failed on CJK pruned placeholder: %v", err)
	}
}

func TestMaxToolOutputConfigLimit(t *testing.T) {
	ws := t.TempDir()
	e, _ := newTestEngineWithSQLite(t, ws)
	e.cfg.Agent.MaxToolOutputBytes = 100
	e.registry.Register(&tools.FuncTool{ToolName: "big", Risk: protocol.RiskRead, ExecuteFn: func(context.Context, map[string]any) (string, error) {
		return strings.Repeat("Z", 500), nil
	}})
	res, _ := e.ExecuteToolGate(t.Context(), "s", "t", protocol.ToolCall{ID: "c1", Name: "big"}, false, nil, nil)
	if res.SpillPath == "" || !strings.Contains(res.Content, "truncated") {
		t.Fatalf("configured spill limit not applied: %+v", res)
	}
	if _, err := os.Stat(res.SpillPath); err != nil {
		t.Fatalf("spill file missing: %v", err)
	}
}

func TestToolResultPruningBatchHysteresisAndColdCache(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	// Budget = 200 tokens -> 70% target = 140 tokens.
	e.cfg.Agent.ToolResultBudgetTokens = 200
	e.ensureSessionForTest(t, "s-hyst")
	now := time.Now().UTC()

	// Each tool output of 320 ASCII chars is ~80 tokens.
	// 3 old tool results (240 tokens) + 1 protected current result (20 tokens) = 260 tokens > 200 budget.
	chunk := strings.Repeat("abcd", 80) // 320 chars = 80 tokens
	msgs := []protocol.Message{
		{ID: "u1", SessionID: "s-hyst", Role: protocol.RoleUser, Content: "task", CreatedAt: now},
		{ID: "a1", ParentID: "u1", SessionID: "s-hyst", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "grep"}}, CreatedAt: now},
		{ID: "t1", ParentID: "a1", SessionID: "s-hyst", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "grep", Content: chunk}, CreatedAt: now},
		{ID: "a2", ParentID: "t1", SessionID: "s-hyst", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c2", Name: "grep"}}, CreatedAt: now},
		{ID: "t2", ParentID: "a2", SessionID: "s-hyst", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c2", Name: "grep", Content: chunk}, CreatedAt: now},
		{ID: "a3", ParentID: "t2", SessionID: "s-hyst", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c3", Name: "grep"}}, CreatedAt: now},
		{ID: "t3", ParentID: "a3", SessionID: "s-hyst", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c3", Name: "grep", Content: chunk}, CreatedAt: now},
		{ID: "a4", ParentID: "t3", SessionID: "s-hyst", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c4", Name: "grep"}}, CreatedAt: now},
		{ID: "t4", ParentID: "a4", SessionID: "s-hyst", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c4", Name: "grep", Content: strings.Repeat("z", 80)}, CreatedAt: now},
	}
	for _, m := range msgs {
		if err := st.AppendMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	e.touchSessionActivity("s-hyst")
	history, err := e.buildContextMessages(t.Context(), "s-hyst", "")
	if err != nil {
		t.Fatal(err)
	}
	pruned := e.pruneToolResults(t.Context(), "s-hyst", history)
	// Batch pruning down to <= 70% (140 tokens) must prune BOTH t1 and t2 in one batch
	// (pruning only t1 would leave ~195 tokens > 140 target!), leaving t3 and t4 intact.
	var t1Omitted, t2Omitted, t3Intact bool
	for _, m := range pruned {
		switch m.ID {
		case "t1":
			t1Omitted = strings.HasPrefix(m.ToolRes.Content, "[old tool output omitted:")
		case "t2":
			t2Omitted = strings.HasPrefix(m.ToolRes.Content, "[old tool output omitted:")
		case "t3":
			t3Intact = m.ToolRes.Content == chunk
		}
	}
	if !t1Omitted || !t2Omitted || !t3Intact {
		t.Fatalf("expected batch prune of t1 & t2 down to 70%% target with t3 intact: t1=%v t2=%v t3=%v", t1Omitted, t2Omitted, t3Intact)
	}

	// Next warm step adds 40 tokens (total ~170 <= 200 budget, > 140 target): must NOT prune t3 while cache is warm!
	for _, m := range []protocol.Message{
		{ID: "a5", ParentID: "t4", SessionID: "s-hyst", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c5", Name: "grep"}}, CreatedAt: now},
		{ID: "t5", ParentID: "a5", SessionID: "s-hyst", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c5", Name: "grep", Content: strings.Repeat("w", 160)}, CreatedAt: now},
	} {
		if err := st.AppendMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	warmHist, _ := e.buildContextMessages(t.Context(), "s-hyst", "")
	warmPruned := e.pruneToolResults(t.Context(), "s-hyst", warmHist)
	for _, m := range warmPruned {
		if m.ID == "t3" && m.ToolRes.Content != chunk {
			t.Fatal("warm step within budget must NOT mutate t3 (would break KV cache prefix)")
		}
	}

	// When prompt cache goes cold (>5 min idle), pruning down to 70% target IS allowed freely.
	e.lastReqMu.Lock()
	e.lastReqAt["s-hyst"] = time.Now().UTC().Add(-6 * time.Minute)
	e.lastReqMu.Unlock()
	coldHist, _ := e.buildContextMessages(t.Context(), "s-hyst", "")
	coldPruned := e.pruneToolResults(t.Context(), "s-hyst", coldHist)
	for _, m := range coldPruned {
		if m.ID == "t3" && !strings.HasPrefix(m.ToolRes.Content, "[old tool output omitted:") {
			t.Fatal("cold cache (>5 min idle) should prune t3 down to 70% headroom")
		}
	}
}

func TestCompactRestoresRecentActiveFiles(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "handler.go"), []byte("package app\n\nfunc Handle() string { return \"v2\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("TOP_SECRET=never-inline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e, st := newTestEngineWithSQLite(t, ws)
	prov := &summaryCaptureProvider{}
	e.SetProvider("mock", "model", prov)
	e.ensureSessionForTest(t, "s-hot")
	e.FileState("s-hot").RecordWrite("handler.go", []byte("package app\n\nfunc Handle() string { return \"v2\" }\n"), time.Now().UTC())
	e.FileState("s-hot").RecordRead(".env", []byte("TOP_SECRET=never-inline\n"), time.Now().UTC(), false)

	now := time.Now().UTC()
	for _, msg := range []protocol.Message{
		{ID: "m1", SessionID: "s-hot", Role: protocol.RoleUser, Content: "update handler", CreatedAt: now},
		{ID: "m2", ParentID: "m1", SessionID: "s-hot", Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "handler.go"}}}, CreatedAt: now},
		{ID: "m3", ParentID: "m2", SessionID: "s-hot", Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "read_file", Content: "package app"}, CreatedAt: now},
		{ID: "m4", ParentID: "m3", SessionID: "s-hot", Role: protocol.RoleAssistant, Content: "updated", CreatedAt: now},
	} {
		if err := st.AppendMessage(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	head, err := e.Compact(t.Context(), "s-hot", nil)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListBranch(t.Context(), "s-hot", head)
	if err != nil {
		t.Fatal(err)
	}
	comp := msgs[len(msgs)-1].Content
	if !strings.Contains(comp, "[Recent Active Files]") || !strings.Contains(comp, "### handler.go") || !strings.Contains(comp, `func Handle() string { return "v2" }`) {
		t.Fatalf("expected active workspace file restored in compaction node, got:\n%s", comp)
	}
	if strings.Contains(comp, "TOP_SECRET") || strings.Contains(comp, "### .env") {
		t.Fatalf("sensitive .env file must never be inlined in compaction node:\n%s", comp)
	}
}
