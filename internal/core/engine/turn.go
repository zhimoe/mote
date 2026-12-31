package engine

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
)

type ModelChoice struct {
	Provider      llm.Provider
	Name, Model   string
	ThinkingLevel string
}

func (e *Engine) SetSessionModel(id string, c ModelChoice) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sessions == nil {
		e.sessions = map[string]ModelChoice{}
	}
	e.sessions[id] = c
}
func (e *Engine) SessionModel(id string) (string, string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if c, ok := e.sessions[id]; ok {
		return c.Name, c.Model
	}
	return e.providerName, e.model
}

func (e *Engine) SessionThinkingLevel(id string) string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if c, ok := e.sessions[id]; ok {
		return c.ThinkingLevel
	}
	return ""
}

func (e *Engine) SetSessionThinkingLevel(id, level string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.sessions[id]; ok {
		c.ThinkingLevel = level
		e.sessions[id] = c
	}
}

func (e *Engine) DefaultChoice() ModelChoice {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return ModelChoice{Provider: e.provider, Name: e.providerName, Model: e.model}
}

type stateKey struct{}
type TurnState struct {
	ModelChoice
	ID, Mode          string
	Send              func(protocol.EventType, map[string]any)
	usage             *protocol.Usage
	budget            *TurnBudget
	tainted           atomic.Bool
	approvalWaitMS    atomic.Int64
	mu                sync.Mutex
	searchLinks       map[string]bool
	approvedFetchURLs map[string]bool
	seenScopedRules   map[string]bool
	nestedTools       []protocol.ToolTrace
}

// RecordNestedTool appends a tool trace executed inside a container tool (such
// as codemode) so RunTurn records accurate tool counts, changed files, and
// mutation telemetry for outer loops like /goal.
func (s *TurnState) RecordNestedTool(tr protocol.ToolTrace) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.nestedTools = append(s.nestedTools, tr)
	s.mu.Unlock()
}

// DrainNestedTools returns and clears any recorded nested tool traces.
func (s *TurnState) DrainNestedTools() []protocol.ToolTrace {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.nestedTools) == 0 {
		return nil
	}
	out := s.nestedTools
	s.nestedTools = nil
	return out
}

func (s *TurnState) MarkScopedRulesSeen(rules string) bool {
	if s == nil || rules == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenScopedRules == nil {
		s.seenScopedRules = make(map[string]bool)
	}
	if s.seenScopedRules[rules] {
		return true
	}
	s.seenScopedRules[rules] = true
	return false
}

func (s *TurnState) AddApprovalWait(ms int64) {
	if s != nil && ms > 0 {
		s.approvalWaitMS.Add(ms)
	}
}

func (s *TurnState) ApprovalWaitMS() int64 {
	if s == nil {
		return 0
	}
	return s.approvalWaitMS.Load()
}

// MarkTainted records that untrusted tool output entered this turn. Subsequent
// mutating or external tool calls require fresh approval.
func (s *TurnState) MarkTainted() {
	if s != nil {
		s.tainted.Store(true)
	}
}

// Tainted reports whether untrusted tool output has entered this turn.
func (s *TurnState) Tainted() bool { return s != nil && s.tainted.Load() }

// Exact result links never grant access to the rest of the origin.
// DNS and redirect checks remain the responsibility of the fetcher.
func (s *TurnState) recordSearchLink(raw string) {
	if len(raw) > 2048 || !strings.HasPrefix(raw, "https://") || strings.ContainsAny(raw, "?#@\\") {
		return
	}
	host, _, _ := strings.Cut(raw[8:], "/")
	if !strings.Contains(host, ".") || strings.Contains(host, ":") {
		return
	}
	if _, ok := security.WebFetchOrigin(raw); !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.searchLinks == nil {
		s.searchLinks = make(map[string]bool)
	}
	if len(s.searchLinks) < 256 {
		s.searchLinks[raw] = true
	}
}

func (s *TurnState) matchesSearchLinks(args map[string]any) bool {
	if s == nil {
		return false
	}
	for k := range args {
		switch k {
		case "url", "urls", "response_type", "select", "timeout_ms", "offset", "find", "max_chars":
		default:
			return false
		}
	}
	urls := extractFetchURLs(args)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range urls {
		if !s.searchLinks[u] {
			return false
		}
	}
	return len(urls) > 0
}

// RecordApprovedFetchURLs remembers canonical HTTP(S) origins already approved
// for read-only web_fetch in this turn so follow-up fetches to the same origin
// (e.g. paginated API items or extraction retries) do not trigger redundant
// taint re-approval while requests to new origins still prompt.
func (s *TurnState) RecordApprovedFetchURLs(urls []string) {
	if s == nil || len(urls) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.approvedFetchURLs == nil {
		s.approvedFetchURLs = make(map[string]bool, len(urls))
	}
	for _, u := range urls {
		if origin, ok := security.WebFetchOrigin(u); ok {
			s.approvedFetchURLs[origin] = true
		}
	}
}

// HasApprovedFetchURLs reports whether every non-empty URL in urls belongs to
// a canonical HTTP(S) origin already approved for read-only web_fetch in this turn.
func (s *TurnState) HasApprovedFetchURLs(urls []string) bool {
	if s == nil || len(urls) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.approvedFetchURLs) == 0 {
		return false
	}
	matched := 0
	for _, u := range urls {
		trimmed := strings.TrimSpace(u)
		if trimmed == "" {
			continue
		}
		origin, ok := security.WebFetchOrigin(trimmed)
		if !ok || !s.approvedFetchURLs[origin] {
			return false
		}
		matched++
	}
	return matched > 0
}

func CurrentTurn(ctx context.Context) *TurnState {
	v, _ := ctx.Value(stateKey{}).(*TurnState)
	return v
}

// WithApprovalMode attaches a lightweight TurnState carrying mode when running
// standalone gated tool calls (such as /goal verification) outside RunTurn.
func WithApprovalMode(ctx context.Context, mode string) context.Context {
	if strings.TrimSpace(mode) == "" || CurrentTurn(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, stateKey{}, &TurnState{
		Mode:   mode,
		budget: newTurnBudget(0, 1),
		usage:  &protocol.Usage{},
	})
}
func (s *TurnState) Exhausted() bool { return s != nil && s.budget != nil && s.budget.Exhausted() }

// Account rolls usage into a trace. Requests charge the shared budget separately.
func (s *TurnState) Account(u protocol.Usage) {
	if s != nil && s.usage != nil {
		s.usage.Add(u)
	}
}

func missingResult(tc protocol.ToolCall, reason string) protocol.ToolResult {
	return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: reason, IsError: true}
}

// Repair incomplete historical batches in memory, including branches forked
// between an assistant call and the last result. Never replay side effects.
func paired(history []protocol.Message) []protocol.Message {
	out := make([]protocol.Message, 0, len(history))
	for i := 0; i < len(history); i++ {
		m := history[i]
		if m.Role == protocol.RoleTool {
			continue
		}
		out = append(out, m)
		if len(m.ToolCalls) == 0 {
			continue
		}
		results := map[string]protocol.Message{}
		for i+1 < len(history) && history[i+1].Role == protocol.RoleTool {
			i++
			if res := history[i].ToolRes; res != nil {
				results[res.ToolCallID] = history[i]
			}
		}
		for _, call := range m.ToolCalls {
			result, ok := results[call.ID]
			if !ok {
				result = protocol.Message{Role: protocol.RoleTool, ToolRes: new(missingResult(call, "interrupted before result was recorded"))}
			}
			out = append(out, result)
		}
	}
	return out
}

func (e *Engine) ForgetSession(id string) {
	if e.registry != nil {
		e.registry.ClearSession(id)
	}
	e.mu.Lock()
	delete(e.sessions, id)
	e.mu.Unlock()
	e.fileStatesMu.Lock()
	delete(e.fileStates, id)
	e.fileStatesMu.Unlock()
	e.lastReqMu.Lock()
	delete(e.lastReqAt, id)
	e.lastReqMu.Unlock()
	e.compactMu.Lock()
	delete(e.compactFailures, id)
	e.compactMu.Unlock()
	e.policy.ForgetSession(id)
	e.drainSteer(id)
}
