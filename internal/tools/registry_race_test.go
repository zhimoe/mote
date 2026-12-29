package tools

import (
	"context"
	"sync"
	"testing"

	"github.com/zhimoe/mote/internal/protocol"
)

func TestRegistryActivateTurnConcurrentRace(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(&FuncTool{
		ToolName:   "deferred_echo",
		ToolDesc:   "deferred",
		Risk:       protocol.RiskRead,
		ToolParams: map[string]any{"type": "object"},
		ExecuteFn:  func(context.Context, map[string]any) (string, error) { return "ok", nil },
	})
	reg.Defer("deferred_echo")
	ctx := WithScope(t.Context(), "s1", nil)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				reg.ActivateTurn(ctx, "deferred_echo")
				_ = reg.SpecsFor(ctx)
				_ = reg.AvailableDeferredNames(ctx)
			}
		})
	}
	wg.Wait()

	specs := reg.SpecsFor(ctx)
	if len(specs) != 1 || specs[0].Name != "deferred_echo" {
		t.Fatalf("expected activated deferred_echo spec, got %+v", specs)
	}
	if rem := reg.AvailableDeferredNames(ctx); len(rem) != 0 {
		t.Fatalf("expected zero remaining deferred tools after activation, got %v", rem)
	}
}
