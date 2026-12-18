package tools

import (
	"context"
	"testing"
)

func TestSpecsForStablePrefixAndSuffixOrder(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(&FuncTool{ToolName: "z_builtin"})
	r.MustRegister(&FuncTool{ToolName: "a_builtin"})
	if err := r.ReplaceExtensions(nil, []*FuncTool{{ToolName: "ext_tool"}}, false); err != nil {
		t.Fatal(err)
	}
	if err := r.ReplaceExtensions(nil, []*FuncTool{{ToolName: "deferred_tool"}}, true); err != nil {
		t.Fatal(err)
	}
	ctx := WithScope(t.Context(), "s", nil)
	before := r.SpecsFor(ctx)
	got := make([]string, 0, len(before))
	for _, s := range before {
		got = append(got, s.Name)
	}
	want := []string{"a_builtin", "z_builtin", "ext_tool"}
	if len(got) != len(want) {
		t.Fatalf("specs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("specs = %v, want %v", got, want)
		}
	}
	stableBefore := r.StableSpecsFor(ctx)
	if len(stableBefore) != 3 || r.BuiltinSpecCount() != 2 {
		t.Fatalf("stable specs=%d builtins=%d", len(stableBefore), r.BuiltinSpecCount())
	}
	// Activating a deferred tool appends to the suffix without reshuffling the prefix.
	r.Activate(ctx, "deferred_tool")
	after := r.SpecsFor(ctx)
	got = got[:0]
	for _, s := range after {
		got = append(got, s.Name)
	}
	want = []string{"a_builtin", "z_builtin", "ext_tool", "deferred_tool"}
	if len(got) != len(want) {
		t.Fatalf("activated specs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("activated specs = %v, want %v", got, want)
		}
	}
	stableAfter := r.StableSpecsFor(ctx)
	if len(stableAfter) != len(stableBefore) {
		t.Fatalf("stable prefix changed after activation: %d vs %d", len(stableAfter), len(stableBefore))
	}
	// SQL-like deterministic behavior is exercised through a fresh context too.
	other := WithScope(context.Background(), "other", nil)
	if specs := r.SpecsFor(other); len(specs) != 3 {
		t.Fatalf("activation leaked across scopes: %d", len(specs))
	}
}

func TestToolActivationPersistsPerSessionAndPromptMetadata(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(&FuncTool{
		ToolName: "active_tool", ToolDesc: "active",
		PromptSnippet: "Do active things", PromptGuidelines: []string{"Use active_tool for X.", "Use active_tool for X."},
	})
	r.MustRegister(&FuncTool{ToolName: "turn_tool", ToolDesc: "deferred for turn"})
	r.MustRegister(&FuncTool{ToolName: "session_tool", ToolDesc: "deferred for session"})
	r.Defer("turn_tool", "session_tool")

	scope := WithScope(t.Context(), "s1", nil)
	r.Activate(scope, "session_tool")
	nextTurn := WithScope(t.Context(), "s1", nil)
	if specs := r.SpecsFor(nextTurn); len(specs) != 2 {
		t.Fatalf("session-scoped activation did not persist: %v", specs)
	}
	if specs := r.SpecsFor(WithScope(t.Context(), "s2", nil)); len(specs) != 1 {
		t.Fatalf("activation leaked to another session: %v", specs)
	}

	turnScope := WithScope(t.Context(), "s3", nil)
	r.ActivateTurn(turnScope, "turn_tool")
	if specs := r.SpecsFor(turnScope); len(specs) != 2 {
		t.Fatalf("turn activation missing in current turn: %v", specs)
	}
	if specs := r.SpecsFor(WithScope(t.Context(), "s3", nil)); len(specs) != 1 {
		t.Fatalf("turn activation leaked into next turn: %v", specs)
	}
	r.ClearSession("s1")
	if specs := r.SpecsFor(WithScope(t.Context(), "s1", nil)); len(specs) != 1 {
		t.Fatalf("ClearSession did not drop activations: %v", specs)
	}

	promptTools := r.PromptTools()
	if len(promptTools) != 1 || promptTools[0].Name != "active_tool" || promptTools[0].Snippet != "Do active things" || len(promptTools[0].Guidelines) != 1 {
		t.Fatalf("PromptTools = %+v", promptTools)
	}
}
