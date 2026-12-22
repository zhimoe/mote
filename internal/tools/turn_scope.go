package tools

import (
	"context"
	"uuid"
)

type fetchTurnKey struct{}

// WithTurnScope isolates transient tool data even when a caller reuses a turn ID.
func WithTurnScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, fetchTurnKey{}, uuid.New().String())
}

func TurnScope(ctx context.Context) string {
	id, _ := ctx.Value(fetchTurnKey{}).(string)
	return id
}
