package runtime

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

// ListAgents returns child sessions spawned from parentID. Forks (AgentProfile
// empty) are deliberately excluded.
func (r *Runtime) ListAgents(ctx context.Context, parentID string) ([]protocol.Session, error) {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return nil, errors.New("parent session id required")
	}
	sessions, err := r.Store.ListSessions(ctx, 0)
	if err != nil {
		return nil, err
	}
	out := make([]protocol.Session, 0)
	for _, sess := range sessions {
		if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
			continue
		}
		if sess.ParentSession == parentID && strings.TrimSpace(sess.AgentProfile) != "" {
			out = append(out, sess)
		}
	}
	return out, nil
}

// AgentReport loads a child agent's transcript after validating ownership.
func (r *Runtime) AgentReport(ctx context.Context, parentID, childID string) (protocol.Session, []protocol.Message, error) {
	sess, err := r.agentSession(ctx, parentID, childID)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	msgs, err := r.Store.ListBranch(ctx, childID, "")
	if err != nil {
		return protocol.Session{}, nil, err
	}
	return sess, msgs, nil
}

// StopAgent cancels a running child agent after validating ownership.
func (r *Runtime) StopAgent(ctx context.Context, parentID, childID string) (bool, error) {
	if _, err := r.agentSession(ctx, parentID, childID); err != nil {
		return false, err
	}
	return r.cancelAgent(childID), nil
}

// SteerAgent injects a steering instruction into a running child agent.
func (r *Runtime) SteerAgent(ctx context.Context, parentID, childID, instruction string) error {
	if _, err := r.agentSession(ctx, parentID, childID); err != nil {
		return err
	}
	if strings.TrimSpace(instruction) == "" {
		return errors.New("instruction is required")
	}
	if !r.engine.Running(childID) {
		return errors.New("agent is not running")
	}
	return r.engine.QueueSteer(ctx, childID, instruction)
}

// AgentRunning reports whether a child session currently has a running turn.
func (r *Runtime) AgentRunning(childID string) bool {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	return r.background[childID] != nil || r.engine.Running(childID)
}

func (r *Runtime) agentSession(ctx context.Context, parentID, childID string) (protocol.Session, error) {
	if strings.TrimSpace(parentID) == "" || strings.TrimSpace(childID) == "" {
		return protocol.Session{}, errors.New("parent and child session ids are required")
	}
	sess, err := r.Store.GetSession(ctx, childID)
	if err != nil {
		return protocol.Session{}, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) || sess.ParentSession != parentID || strings.TrimSpace(sess.AgentProfile) == "" {
		return protocol.Session{}, store.ErrNotFound
	}
	return sess, nil
}

// BackgroundInteractionFactory creates transport-owned approval/ask hooks for
// detached background subagents so user authorization survives parent turn exit.
type BackgroundInteractionFactory func(parentSessionID, childSessionID, profile string) (protocol.ApprovalHook, protocol.AskHook)

// SetBackgroundInteractionFactory registers a transport hook factory for
// detached background subagents.
func (r *Runtime) SetBackgroundInteractionFactory(fn BackgroundInteractionFactory) {
	r.agentMu.Lock()
	r.bgInteractionFactory = fn
	r.agentMu.Unlock()
}

type backgroundRun struct {
	pending *agentQuestion
	changed chan struct{}
	cancel  context.CancelFunc
	done    chan struct{}
}

// Publishing the session and registering cancellation must be atomic with
// respect to the deletion snapshot. No model or tool runs under this lock.
func (r *Runtime) prepareAgent(ctx context.Context, parent *engine.TurnState, parentID, profile string, in engine.TurnInput, background bool, release func(), tree *agentTree) error {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.baseCtx.Err(); err != nil {
		return err
	}
	id := in.SessionID
	if err := r.Policy.SetSessionMode(id, parent.Mode); err != nil {
		return err
	}
	choice := parent.ModelChoice
	choice.Model = cmp.Or(in.Model, choice.Model)
	r.engine.SetSessionModel(id, choice)
	if _, err := r.EnsureSession(ctx, id, "Subagent: "+profile, parentID, profile); err != nil {
		r.engine.ForgetSession(id)
		return err
	}
	if r.agentScopes == nil {
		r.agentScopes = make(map[string]agentScope)
	}
	scope := agentScope{tree: tree, budget: parent.Budget(), allowed: in.AllowedTools, mode: parent.Mode, readOnly: in.ReadOnly, depth: in.Depth, parentID: parentID, profile: profile}
	r.agentScopes[id] = scope
	if _, err := r.UpdateSessionSettings(ctx, id, func(settings *protocol.SessionSettings) error {
		persistAgentScope(settings, scope, in.AllowedTools != nil)
		if tree != nil && tree.baseCommit != "" {
			settings.AgentBaseCommit = tree.baseCommit
		}
		return nil
	}); err != nil {
		delete(r.agentScopes, id)
		r.engine.ForgetSession(id)
		return err
	}
	if background {
		r.startAgentLocked(parentID, profile, parent.Budget(), in, release)
	}
	return nil
}

func (r *Runtime) startAgentLocked(parentID, profile string, budget *engine.TurnBudget, in engine.TurnInput, release func()) {
	id := in.SessionID
	child := turnContext{sessionID: id, allowed: in.AllowedTools, depth: in.Depth, readOnly: in.ReadOnly}
	if r.background == nil {
		r.background = make(map[string]*backgroundRun)
	}
	detached, cancel := context.WithCancel(budget.WithBudget(r.baseCtx))
	run := &backgroundRun{changed: make(chan struct{}), cancel: cancel, done: make(chan struct{})}
	child.background = run
	r.background[id] = run
	// Parent transports can disappear as soon as the spawning turn returns.
	// Route background authorization through the transport's detached interaction
	// factory when available; keep AskHook nil so browser handoff stays blocked.
	in.ApprovalHook, in.AskHook = nil, nil
	if r.bgInteractionFactory != nil {
		approval, _ := r.bgInteractionFactory(parentID, id, profile)
		in.ApprovalHook = approval
		child.approvalHook = approval
	}
	tree := r.agentScopes[id].tree
	r.agentWG.Go(func() {
		defer func() {
			if tree != nil {
				r.persistAgentWorktreeSnapshot(id, tree, false)
			}
			cancel()
			release()
			r.agentMu.Lock()
			delete(r.background, id)
			close(run.done)
			r.agentMu.Unlock()
		}()
		_, _ = r.engine.RunTurn(withTurnContext(detached, child), in, nil)
	})
}

func (r *Runtime) cancelAgent(id string) bool {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	if run := r.background[id]; run != nil {
		run.cancel()
		return true
	}
	return r.engine.Cancel(id)
}

// An admitted background agent may still be waiting to enter Engine.RunTurn.
func (r *Runtime) reserveIdle(id string) (func(), error) {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	if r.background[id] != nil {
		return nil, engine.ErrSessionBusy
	}
	r.goalMu.Lock()
	goalBusy := r.goals[id] != nil && r.goals[id].state.Status == GoalRunning
	r.goalMu.Unlock()
	if goalBusy {
		return nil, engine.ErrSessionBusy
	}
	return r.engine.ReserveSession(id)
}

// The root is reserved by DeleteSession. Cancel all detached descendants
// before releasing agentMu so no cancelled parent can publish a new child.
// Synchronous children inherit cancellation and finish before their caller.
func (r *Runtime) cancelDescendants(ctx context.Context, root string) ([]string, []chan struct{}, error) {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	sess, err := r.Store.GetSession(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return nil, nil, store.ErrNotFound
	}
	sessions, err := r.Store.ListSessions(ctx, 0)
	if err != nil {
		return nil, nil, err
	}
	children := make(map[string][]string)
	for _, s := range sessions {
		if sameWorkspacePath(s.Workspace, sess.Workspace) && strings.TrimSpace(s.AgentProfile) != "" {
			children[s.ParentSession] = append(children[s.ParentSession], s.ID)
		}
	}
	ids := []string{root}
	seen := map[string]bool{root: true}
	var wait []chan struct{}
	for i := 0; i < len(ids); i++ {
		for _, id := range children[ids[i]] {
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
			if run := r.background[id]; run != nil {
				run.cancel()
				wait = append(wait, run.done)
			}
		}
	}
	for _, id := range ids {
		if scope := r.agentScopes[id]; scope.tree != nil {
			if r.retiredTrees == nil {
				r.retiredTrees = make(map[string]*agentTree)
			}
			r.retiredTrees[id] = scope.tree
		}
		delete(r.agentScopes, id)
	}
	return ids[1:], wait, nil
}
