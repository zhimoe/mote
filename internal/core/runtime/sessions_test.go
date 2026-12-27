package runtime

import (
	"context"
	"testing"

	"github.com/zhimoe/mote/internal/config"
)

func TestSessionHelpers(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	rt, err := New(t.Context(), Options{
		Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: &capturingProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	sess, err := rt.NewSession(t.Context(), "first")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Title != "first" || sess.ID == "" {
		t.Fatalf("new session = %+v", sess)
	}
	if err := rt.RenameSession(t.Context(), sess.ID, "renamed"); err != nil {
		t.Fatal(err)
	}
	loaded, msgs, err := rt.LoadSession(t.Context(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Title != "renamed" || len(msgs) != 0 {
		t.Fatalf("loaded = %+v, msgs=%d", loaded, len(msgs))
	}
	usage, turns, err := rt.SessionUsage(t.Context(), sess.ID)
	if err != nil || turns != 0 || usage.InputTokens != 0 {
		t.Fatalf("usage = %+v, turns=%d, err=%v", usage, turns, err)
	}
}

func TestSessionModePersistence(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	rt, err := New(t.Context(), Options{
		Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: &capturingProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	sess, err := rt.NewSession(t.Context(), "mode")
	if err != nil {
		t.Fatal(err)
	}
	mode, err := rt.SetSessionMode(t.Context(), sess.ID, "plan")
	if err != nil || mode != "plan" {
		t.Fatalf("set mode = %q, %v", mode, err)
	}
	stored, err := rt.Store.GetSession(t.Context(), sess.ID)
	if err != nil || stored.PermissionMode != "plan" {
		t.Fatalf("stored mode = %q, %v", stored.PermissionMode, err)
	}
	if err := rt.Policy.SetSessionMode(sess.ID, "yolo"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.LoadSession(t.Context(), sess.ID); err != nil {
		t.Fatal(err)
	}
	if got := rt.Policy.SessionMode(sess.ID); got != "plan" {
		t.Fatalf("restored mode = %q", got)
	}
}

func TestAgentListingAndAuthorization(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	rt, err := New(t.Context(), Options{
		Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: &capturingProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	parent, err := rt.NewSession(t.Context(), "parent")
	if err != nil {
		t.Fatal(err)
	}
	child, err := rt.engine.EnsureSession(t.Context(), "child", "Subagent", parent.ID, "general")
	if err != nil {
		t.Fatal(err)
	}
	fork, err := rt.engine.Fork(t.Context(), parent.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	agents, err := rt.ListAgents(t.Context(), parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].ID != child.ID {
		t.Fatalf("agents = %+v", agents)
	}
	if _, _, err := rt.AgentReport(t.Context(), parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.AgentReport(t.Context(), parent.ID, fork.ID); err == nil {
		t.Fatal("fork was accepted as an agent")
	}
	if _, err := rt.StopAgent(t.Context(), "wrong-parent", child.ID); err == nil {
		t.Fatal("cross-parent stop allowed")
	}
	stopped, err := rt.StopAgent(t.Context(), parent.ID, child.ID)
	if err != nil || stopped {
		t.Fatalf("idle stop = %v, %v", stopped, err)
	}
}

func TestLogoutProviderSwitchesSession(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	if err := config.SaveCredentials(&config.Credentials{
		DefaultProvider: config.ProviderDeepSeek,
		Providers: map[string]config.ProviderCredential{
			"deepseek": {APIKey: "sk-deepseek"},
			"openai":   {APIKey: "sk-openai"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	rt, err := New(t.Context(), Options{
		Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true,
		CustomProvider: &capturingProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	sess, err := rt.NewSession(t.Context(), "logout")
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.LogoutProvider(context.Background(), sess.ID, "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Removed || res.SwitchedTo != "openai" {
		t.Fatalf("logout result = %+v", res)
	}
	creds, err := config.LoadCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := creds.Providers["deepseek"]; ok {
		t.Fatal("deepseek credential still stored")
	}
	if prov, _ := rt.engine.SessionModel(sess.ID); prov != "openai" {
		t.Fatalf("session provider = %q, want openai", prov)
	}
}

func TestModeFailureDoesNotChangePolicy(t *testing.T) {
	for _, memory := range []bool{true, false} {
		t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
		t.Setenv("MOTE_DATA_DIR", t.TempDir())
		rt, err := New(t.Context(), Options{Workspace: t.TempDir(), InMemoryStore: memory, DisableMCP: true, ApprovalMode: "auto", CustomProvider: &capturingProvider{}})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		if _, err := rt.SetSessionMode(t.Context(), "missing", "yolo"); err == nil || rt.Policy.SessionMode("missing") != "auto" {
			t.Fatal("missing session changed policy")
		}
		s, err := rt.NewSession(t.Context(), "saved")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.SetSessionMode(t.Context(), s.ID, "plan"); err != nil {
			t.Fatal(err)
		}
		saved, err := rt.Store.GetSession(t.Context(), s.ID)
		if err != nil || saved.PermissionMode != "plan" || saved.Title != s.Title {
			t.Fatal(saved, err)
		}
	}
}
