package engine

import (
	"context"
	"sync/atomic"

	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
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
	ID, Mode       string
	Send           func(protocol.EventType, map[string]any)
	usage          *protocol.Usage
	budget         *TurnBudget
	tainted        atomic.Bool
	approvalWaitMS atomic.Int64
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

func CurrentTurn(ctx context.Context) *TurnState {
	v, _ := ctx.Value(stateKey{}).(*TurnState)
	return v
}
func (s *TurnState) Exhausted() bool { return s != nil && s.budget.Exhausted() }

// Account rolls usage into a trace. Requests charge the shared budget separately.
func (s *TurnState) Account(u protocol.Usage) { s.usage.Add(u) }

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
	e.policy.ForgetSession(id)
	e.drainSteer(id)
}
