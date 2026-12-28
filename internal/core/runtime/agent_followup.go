package runtime

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
)

// Only immutable delegation constraints survive a turn. Never retain the
// parent's stream, interactive callbacks, prompt, or request context.
type agentScope struct {
	tree     *agentTree
	budget   *engine.TurnBudget
	allowed  []string
	mode     string
	depth    int
	readOnly bool
	parentID string
	profile  string
}

func persistAgentScope(settings *protocol.SessionSettings, scope agentScope, allowedSet bool) {
	settings.AgentScopeSet = true
	settings.AgentAllowedSet = allowedSet
	if allowedSet {
		settings.AgentAllowedTools = slices.Clone(scope.allowed)
		if settings.AgentAllowedTools == nil {
			settings.AgentAllowedTools = []string{}
		}
	} else {
		settings.AgentAllowedTools = nil
	}
	settings.AgentMode = scope.mode
	settings.AgentReadOnly = scope.readOnly
	settings.AgentDepth = scope.depth
	settings.AgentIsolated = scope.tree != nil
}

func agentScopeFromSettings(settings protocol.SessionSettings) (agentScope, bool) {
	if !settings.AgentScopeSet {
		return agentScope{}, false
	}
	var allowed []string
	if settings.AgentAllowedSet {
		allowed = slices.Clone(settings.AgentAllowedTools)
		if allowed == nil {
			allowed = []string{}
		}
	}
	return agentScope{
		allowed: allowed, mode: settings.AgentMode, readOnly: settings.AgentReadOnly, depth: settings.AgentDepth,
	}, true
}

func intersectTools(a, b []string) []string {
	if a == nil {
		return slices.Clone(b)
	}
	if b == nil {
		return slices.Clone(a)
	}
	out := []string{}
	for _, name := range a {
		if slices.Contains(b, name) {
			out = append(out, name)
		}
	}
	return out
}

func narrowerMode(modes ...string) string {
	for _, mode := range []string{"plan", "auto", "yolo"} {
		if slices.Contains(modes, mode) {
			return mode
		}
	}
	return "auto"
}

// SendAgent starts another background turn on an idle child. The original
// authorization ceiling is restored from persisted session settings after a
// restart; isolated worktree children remain unavailable because their private
// tree and tool catalog do not survive process exit.
func (r *Runtime) SendAgent(ctx context.Context, parentID, id, message string, allowed []string) error {
	if strings.TrimSpace(message) == "" {
		return errors.New("message is required")
	}
	tc := turnContextFrom(ctx)
	if tc.noBackground {
		return errors.New("background follow-ups are unavailable in one-shot mode")
	}
	parent := engine.CurrentTurn(ctx)
	if parent == nil {
		release, err := r.reserveIdle(parentID)
		if err != nil {
			return err
		}
		defer release()
	} else if parentID != tc.sessionID {
		return errors.New("invalid parent session")
	}
	sess, err := r.agentSession(ctx, parentID, id)
	if err != nil {
		return err
	}
	r.mu.RLock()
	prof, ok := r.Subagents[sess.AgentProfile]
	r.mu.RUnlock()
	if !ok || prof.MaxTurns < 0 {
		return errors.New("agent profile unavailable")
	}
	if err := r.hydrateSession(ctx, sess); err != nil {
		return err
	}
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.baseCtx.Err(); err != nil {
		return err
	}
	if r.background[id] != nil || r.engine.Running(id) {
		return engine.ErrSessionBusy
	}
	scope, ok := r.agentScopes[id]
	if !ok {
		if sess.Settings.AgentIsolated {
			return errors.New("isolated worktree agent cannot be resumed after restart; spawn a new agent")
		}
		scope, ok = agentScopeFromSettings(sess.Settings)
		if !ok {
			return errors.New("original agent scope unavailable; spawn a new agent")
		}
		if parent != nil {
			scope.budget = parent.Budget()
		} else {
			scope.budget = engine.NewTurnBudget(r.Config.Agent.MaxCostUSD, cmp.Or(r.Config.Agent.MaxParallelAgents, 4))
		}
		if r.agentScopes == nil {
			r.agentScopes = make(map[string]agentScope)
		}
		r.agentScopes[id] = scope
	}
	mode := r.Policy.SessionMode(parentID)
	if parent != nil {
		scope.budget = parent.Budget()
		mode = parent.Mode
		allowed = intersectTools(allowed, tc.allowed)
	}
	if scope.budget == nil {
		scope.budget = engine.NewTurnBudget(r.Config.Agent.MaxCostUSD, cmp.Or(r.Config.Agent.MaxParallelAgents, 4))
	}
	if scope.budget.Exhausted() {
		return errors.New("agent budget exhausted")
	}
	release, ok := scope.budget.TrySubagent()
	if !ok {
		return errors.New("parallel subagent limit reached")
	}
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	scope.mode = narrowerMode(scope.mode, mode, sess.PermissionMode)
	scope.allowed = intersectTools(intersectTools(scope.allowed, allowed), prof.AllowedTools)
	scope.readOnly = scope.readOnly || prof.ReadOnly || tc.readOnly || scope.tree == nil
	if scope.readOnly {
		scope.allowed = intersectTools(scope.allowed, r.Registry.ReadOnlyNames())
	}
	if _, err := r.UpdateSessionSettings(ctx, id, func(settings *protocol.SessionSettings) error {
		persistAgentScope(settings, scope, scope.allowed != nil)
		return nil
	}); err != nil {
		return err
	}
	r.agentScopes[id] = scope
	in := engine.TurnInput{
		SessionID: id, Prompt: message, Model: sess.Model, SystemExtra: prof.SystemPrompt,
		MaxTurns: cmp.Or(prof.MaxTurns, defaultSubagentMaxTurns), Depth: scope.depth,
		ReadOnly: scope.readOnly, AllowedTools: scope.allowed, ApprovalMode: scope.mode,
	}
	if scope.tree != nil {
		scope.tree.bind(&in)
	}
	r.startAgentLocked(parentID, sess.AgentProfile, scope.budget, in, release)
	started = true
	return nil
}
