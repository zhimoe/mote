package tools

import (
	"context"
	"uuid"
)

type (
	fetchTurnKey  struct{}
	fullAccessKey struct{}
)

// WithTurnScope isolates transient tool data even when a caller reuses a turn ID.
func WithTurnScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, fetchTurnKey{}, uuid.New().String())
}

func TurnScope(ctx context.Context) string {
	id, _ := ctx.Value(fetchTurnKey{}).(string)
	return id
}

// WithFullAccess marks ctx as running in unrestricted yolo mode (bypassing
// workspace path confinement and default OS sandboxing unless NoNetwork is set).
func WithFullAccess(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, fullAccessKey{}, enabled)
}

// FullAccess reports whether unrestricted yolo full-host access is active on ctx.
func FullAccess(ctx context.Context) bool {
	v, _ := ctx.Value(fullAccessKey{}).(bool)
	return v
}
