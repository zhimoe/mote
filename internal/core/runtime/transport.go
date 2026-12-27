package runtime

import (
	"context"
	"errors"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
)

// Shared turn contracts keep adapters independent of the engine package.
type TurnInput = engine.TurnInput
type ContextEstimate = engine.ContextEstimate

var (
	ErrSessionBusy       = engine.ErrSessionBusy
	ErrEngineUnavailable = errors.New("runtime engine not initialized")
)

func SchemaText(schema any) string { return engine.SchemaText(schema) }

func ValidateSchema(raw string) error {
	_, err := engine.ResolveSchema(raw)
	return err
}

func (r *Runtime) HasEngine() bool { return r != nil && r.engine != nil }

func (r *Runtime) SessionModel(id string) (string, string) {
	if !r.HasEngine() {
		return "", ""
	}
	return r.engine.SessionModel(id)
}

// CreateSession requires a fresh ID, unlike EnsureSession.
func (r *Runtime) CreateSession(ctx context.Context, id, title, parent, profile string) (protocol.Session, error) {
	if !r.HasEngine() {
		return protocol.Session{}, ErrEngineUnavailable
	}
	return r.engine.CreateSession(ctx, id, title, parent, profile)
}

func (r *Runtime) Compact(ctx context.Context, id string) (string, error) {
	if !r.HasEngine() {
		return "", ErrEngineUnavailable
	}
	return r.engine.Compact(ctx, id, nil)
}

func (r *Runtime) Fork(ctx context.Context, id, messageID, title string) (protocol.Session, error) {
	if !r.HasEngine() {
		return protocol.Session{}, ErrEngineUnavailable
	}
	return r.engine.Fork(ctx, id, messageID, title)
}

func (r *Runtime) Rewind(ctx context.Context, id, messageID string) (int, error) {
	if !r.HasEngine() {
		return 0, ErrEngineUnavailable
	}
	return r.engine.Rewind(ctx, id, messageID)
}

func (r *Runtime) EstimateContext(ctx context.Context, id string, allowed []string) (ContextEstimate, error) {
	if !r.HasEngine() {
		return ContextEstimate{}, ErrEngineUnavailable
	}
	return r.engine.EstimateContext(ctx, id, allowed)
}

// Steer enqueues a mid-turn instruction into an active session.
func (r *Runtime) Steer(sessionID, instruction string) {
	if !r.HasEngine() {
		return
	}
	r.engine.Steer(sessionID, instruction)
}

// Cancel aborts an in-flight turn for sessionID.
func (r *Runtime) Cancel(sessionID string) bool {
	if r == nil {
		return false
	}
	cancelled, _ := r.CancelTurn(context.Background(), sessionID, "")
	return cancelled
}

// ForgetSession evicts cached in-memory model/session state for id.
func (r *Runtime) ForgetSession(id string) {
	if !r.HasEngine() {
		return
	}
	r.engine.ForgetSession(id)
}
