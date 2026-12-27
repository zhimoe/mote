package runtime

import (
	"context"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
)

// Shared turn contracts keep adapters independent of the engine package.
type TurnInput = engine.TurnInput
type ContextEstimate = engine.ContextEstimate

var ErrSessionBusy = engine.ErrSessionBusy

func SchemaText(schema any) string { return engine.SchemaText(schema) }

func ValidateSchema(raw string) error {
	_, err := engine.ResolveSchema(raw)
	return err
}

func (r *Runtime) HasEngine() bool { return r.Engine != nil }

func (r *Runtime) SessionModel(id string) (string, string) {
	return r.Engine.SessionModel(id)
}

// CreateSession requires a fresh ID, unlike EnsureSession.
func (r *Runtime) CreateSession(ctx context.Context, id, title, parent, profile string) (protocol.Session, error) {
	return r.Engine.CreateSession(ctx, id, title, parent, profile)
}

func (r *Runtime) Compact(ctx context.Context, id string) (string, error) {
	return r.Engine.Compact(ctx, id, nil)
}

func (r *Runtime) Fork(ctx context.Context, id, messageID, title string) (protocol.Session, error) {
	return r.Engine.Fork(ctx, id, messageID, title)
}

func (r *Runtime) Rewind(ctx context.Context, id, messageID string) (int, error) {
	return r.Engine.Rewind(ctx, id, messageID)
}

func (r *Runtime) EstimateContext(ctx context.Context, id string, allowed []string) (ContextEstimate, error) {
	return r.Engine.EstimateContext(ctx, id, allowed)
}
