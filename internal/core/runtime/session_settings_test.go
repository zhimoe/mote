package runtime

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestSessionSettingsIsolationAndRestart(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	t.Setenv("DEEPSEEK_API_KEY", "sk-deepseek-settings-test")
	t.Setenv("OPENAI_API_KEY", "sk-openai-settings-test")
	ws := t.TempDir()
	open := func() *Runtime {
		t.Helper()
		rt, err := New(t.Context(), Options{Workspace: ws, DisableMCP: true, ApprovalMode: "auto"})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		return rt
	}

	rt := open()
	a, err := rt.NewSession(t.Context(), "A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := rt.NewSession(t.Context(), "B")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SwitchSessionModel(a.ID, "openai", "o4-mini"); err != nil {
		t.Fatalf("switch A model: %v", err)
	}
	if _, err := rt.SetThinkingLevel(a.ID, "low"); err != nil {
		t.Fatalf("A thinking: %v", err)
	}
	if _, err := rt.SetThinkingLevel(b.ID, "high"); err != nil {
		t.Fatalf("B thinking: %v", err)
	}
	if got := rt.Config.Profiles["openai"].Model; got == "o4-mini" {
		t.Fatalf("session model switch mutated global profile: %q", got)
	}
	if got := rt.Config.Profiles["deepseek"].ReasoningEffort; got == "high" {
		t.Fatalf("session thinking level mutated global profile: %q", got)
	}
	if prov, model := rt.engine.SessionModel(a.ID); prov != "openai" || model != "o4-mini" {
		t.Fatalf("A live model = %s/%s", prov, model)
	}
	if got := rt.ThinkingLevel(a.ID); got != "low" {
		t.Fatalf("A live thinking = %q", got)
	}
	if prov, model := rt.engine.SessionModel(b.ID); prov != "deepseek" || model != "deepseek-flash" {
		t.Fatalf("B live model = %s/%s", prov, model)
	}
	if got := rt.ThinkingLevel(b.ID); got != "high" {
		t.Fatalf("B live thinking = %q", got)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := open()
	defer reopened.Close()
	if _, _, err := reopened.LoadSession(t.Context(), a.ID); err != nil {
		t.Fatalf("load A: %v", err)
	}
	if _, _, err := reopened.LoadSession(t.Context(), b.ID); err != nil {
		t.Fatalf("load B: %v", err)
	}
	if prov, model := reopened.engine.SessionModel(a.ID); prov != "openai" || model != "o4-mini" {
		t.Fatalf("restored A model = %s/%s", prov, model)
	}
	if got := reopened.ThinkingLevel(a.ID); got != "low" {
		t.Fatalf("restored A thinking = %q", got)
	}
	if prov, model := reopened.engine.SessionModel(b.ID); prov != "deepseek" || model != "deepseek-flash" {
		t.Fatalf("restored B model = %s/%s", prov, model)
	}
	if got := reopened.ThinkingLevel(b.ID); got != "high" {
		t.Fatalf("restored B thinking = %q", got)
	}

	if err := reopened.SwitchSessionModel(a.ID, "deepseek", "deepseek-flash"); err != nil {
		t.Fatalf("switch A again: %v", err)
	}
	if prov, model := reopened.engine.SessionModel(b.ID); prov != "deepseek" || model != "deepseek-flash" {
		t.Fatalf("B changed by A: %s/%s", prov, model)
	}
	if got := reopened.ThinkingLevel(b.ID); got != "high" {
		t.Fatalf("B thinking changed by A: %q", got)
	}
}

func TestMissingCredentialForStoredSessionIsDeterministic(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	t.Setenv("DEEPSEEK_API_KEY", "sk-deepseek-missing-test")
	t.Setenv("OPENAI_API_KEY", "sk-openai-missing-test")
	ws := t.TempDir()
	rt, err := New(t.Context(), Options{Workspace: ws, DisableMCP: true, ApprovalMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := rt.NewSession(t.Context(), "missing-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SwitchSessionModel(sess.ID, "openai", "gpt-4.1"); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OPENAI_API_KEY", "")
	reopened, err := New(t.Context(), Options{Workspace: ws, DisableMCP: true, ApprovalMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, _, err := reopened.LoadSession(t.Context(), sess.ID); err != nil {
		t.Fatalf("transcript should remain readable without a key: %v", err)
	}
	if prov, model := reopened.engine.SessionModel(sess.ID); prov != "openai" || model != "gpt-4.1" {
		t.Fatalf("stored model not visible: %s/%s", prov, model)
	}
	_, err = reopened.RunTurn(t.Context(), engine.TurnInput{SessionID: sess.ID, Prompt: "hi"}, nil)
	if err == nil || !strings.Contains(err.Error(), `no API key configured for provider "openai"`) {
		t.Fatalf("run error = %v", err)
	}
}

func TestSessionDisabledToolsPersistAndApply(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	provider := &capturingProvider{}
	rt, err := New(t.Context(), Options{
		Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	one, err := rt.NewSession(t.Context(), "one")
	if err != nil {
		t.Fatal(err)
	}
	two, err := rt.NewSession(t.Context(), "two")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SetSessionDisabledTools(t.Context(), one.ID, []string{"read_file", "glob"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: one.ID, Prompt: "one"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RunTurn(t.Context(), engine.TurnInput{SessionID: two.ID, Prompt: "two"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(provider.requests) != 2 {
		t.Fatalf("requests = %d", len(provider.requests))
	}
	toolNames := func(req int) []string {
		names := make([]string, 0, len(provider.requests[req].Tools))
		for _, spec := range provider.requests[req].Tools {
			names = append(names, spec.Name)
		}
		return names
	}
	oneTools := toolNames(0)
	for _, disabled := range []string{"read_file", "glob"} {
		if slices.Contains(oneTools, disabled) {
			t.Fatalf("session one exposed disabled tool %q: %v", disabled, oneTools)
		}
	}
	twoTools := toolNames(1)
	if !slices.Contains(twoTools, "read_file") || !slices.Contains(twoTools, "glob") {
		t.Fatalf("session two lost its default tools: %v", twoTools)
	}
	settings, err := rt.SessionSettings(context.Background(), one.ID)
	if err != nil || !slices.Equal(settings.DisabledTools, []string{"glob", "read_file"}) {
		t.Fatalf("persisted disabled tools = %v, %v", settings.DisabledTools, err)
	}
}

func TestAgentIsolatedScopeRejectedAfterRestart(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	rt, err := New(t.Context(), Options{Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true, ApprovalMode: "auto", CustomProvider: &capturingProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if err := rt.Store.CreateSession(t.Context(), protocol.Session{
		ID: "child", Title: "isolated", Workspace: rt.Config.Workspace, ParentSession: "parent", AgentProfile: "general",
		Settings: protocol.SessionSettings{AgentScopeSet: true, AgentAllowedSet: true, AgentAllowedTools: []string{"read_file"}, AgentMode: "auto", AgentIsolated: true},
	}); err != nil {
		t.Fatal(err)
	}
	err = rt.SendAgent(t.Context(), "parent", "child", "more", nil)
	if err == nil || !strings.Contains(err.Error(), "isolated worktree agent cannot be resumed") {
		t.Fatalf("SendAgent error = %v", err)
	}
}
