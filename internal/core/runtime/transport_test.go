package runtime

import (
	"errors"
	"testing"
)

func TestNilEngineFacade(t *testing.T) {
	ctx := t.Context()
	for _, rt := range []*Runtime{nil, {}} {
		if rt.HasEngine() {
			t.Fatal("expected HasEngine() == false")
		}
		if prov, model := rt.SessionModel("s"); prov != "" || model != "" {
			t.Fatalf("SessionModel = (%q, %q), want empty", prov, model)
		}
		if _, err := rt.EnsureSession(ctx, "s", "title", "", ""); !errors.Is(err, ErrEngineUnavailable) {
			t.Fatalf("EnsureSession err = %v, want ErrEngineUnavailable", err)
		}
		if _, err := rt.CreateSession(ctx, "s", "title", "", ""); !errors.Is(err, ErrEngineUnavailable) {
			t.Fatalf("CreateSession err = %v, want ErrEngineUnavailable", err)
		}
		if _, err := rt.Compact(ctx, "s"); !errors.Is(err, ErrEngineUnavailable) {
			t.Fatalf("Compact err = %v, want ErrEngineUnavailable", err)
		}
		if _, err := rt.Fork(ctx, "s", "", ""); !errors.Is(err, ErrEngineUnavailable) {
			t.Fatalf("Fork err = %v, want ErrEngineUnavailable", err)
		}
		if _, err := rt.Rewind(ctx, "s", "m1"); !errors.Is(err, ErrEngineUnavailable) {
			t.Fatalf("Rewind err = %v, want ErrEngineUnavailable", err)
		}
		if _, err := rt.EstimateContext(ctx, "s", nil); !errors.Is(err, ErrEngineUnavailable) {
			t.Fatalf("EstimateContext err = %v, want ErrEngineUnavailable", err)
		}
		rt.Steer("s", "hello")
		rt.ForgetSession("s")
		if rt.Cancel("s") {
			t.Fatal("expected Cancel == false")
		}
	}
}
