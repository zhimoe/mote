package acp

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
)

func TestResumeRestoresPermissionMode(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	rt, err := runtime.New(t.Context(), runtime.Options{Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true, ApprovalMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	sess, err := rt.NewSession(t.Context(), "resume")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.SetSessionMode(t.Context(), sess.ID, "plan"); err != nil {
		t.Fatal(err)
	}
	rt.ForgetSession(sess.ID)
	var out bytes.Buffer
	NewServer(rt, nil, &out).handle(t.Context(), rpcFrame{ID: 1, Method: "session/resume", Params: map[string]any{"session_id": sess.ID}})
	if !strings.Contains(out.String(), `"mode":"plan"`) || rt.Policy.SessionMode(sess.ID) != "plan" {
		t.Fatal(out.String())
	}
}

type acpRecordingProvider struct {
	requests []llm.Request
}

func (p *acpRecordingProvider) Name() string { return "acp-recording" }
func (p *acpRecordingProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.requests = append(p.requests, req)
	return llm.Response{Text: "ok", StopReason: "end_turn"}, nil
}

func TestLoadRestoresModelThinkingAndDisabledTools(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("DEEPSEEK_API_KEY", "sk-acp-session-test")
	provider := &acpRecordingProvider{}
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	sess, err := rt.NewSession(t.Context(), "acp-settings")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SwitchSessionModel(sess.ID, "deepseek", "deepseek-flash"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.SetThinkingLevel(sess.ID, "low"); err != nil {
		t.Fatal(err)
	}
	if err := rt.SetSessionDisabledTools(t.Context(), sess.ID, []string{"glob"}); err != nil {
		t.Fatal(err)
	}
	rt.ForgetSession(sess.ID)

	var out bytes.Buffer
	server := NewServer(rt, nil, &out)
	server.handle(t.Context(), rpcFrame{ID: 1, Method: "session/load", Params: map[string]any{"sessionId": sess.ID}})
	if prov, model := rt.SessionModel(sess.ID); prov != "deepseek" || model != "deepseek-flash" {
		t.Fatalf("restored model = %s/%s", prov, model)
	}
	if got := rt.ThinkingLevel(sess.ID); got != "low" {
		t.Fatalf("restored thinking = %q", got)
	}
	out.Reset()
	server.handle(t.Context(), rpcFrame{ID: 2, Method: "session/prompt", Params: map[string]any{"sessionId": sess.ID, "prompt": "hi"}})
	if len(provider.requests) != 1 {
		t.Fatalf("requests = %d", len(provider.requests))
	}
	req := provider.requests[0]
	names := make([]string, 0, len(req.Tools))
	for _, spec := range req.Tools {
		names = append(names, spec.Name)
	}
	if req.Model != "deepseek-flash" || req.ReasoningEffort != "low" || slices.Contains(names, "glob") {
		t.Fatalf("ACP request model=%q effort=%q tools=%v", req.Model, req.ReasoningEffort, names)
	}
}
