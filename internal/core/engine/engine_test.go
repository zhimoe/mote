package engine

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

func newTestEngineWithSQLite(t *testing.T, ws string) (*Engine, store.Store) {
	t.Helper()
	st, err := store.NewSQLite(filepath.Join(t.TempDir(), "mote.db"))
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.DataDir = t.TempDir()
	eng := New(Dependencies{
		Config:   cfg,
		Store:    st,
		Registry: tools.NewRegistry(),
		Policy:   security.NewPolicyEngine(ws, config.PermissionsConfig{Mode: "yolo"}),
	})
	return eng, st
}

func seedTwoMessageBranch(t *testing.T, st store.Store, sid string) (m1ID, m2ID string) {
	t.Helper()
	now := time.Now().UTC()
	if err := st.CreateSession(t.Context(), protocol.Session{ID: sid, Title: "rewind-test", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	m1ID, m2ID = "m1", "m2"
	if err := st.AppendMessage(t.Context(), protocol.Message{ID: m1ID, SessionID: sid, Role: protocol.RoleUser, Content: "u1", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(t.Context(), protocol.Message{ID: m2ID, ParentID: m1ID, SessionID: sid, Role: protocol.RoleAssistant, Content: "a1", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	return m1ID, m2ID
}

func TestForkCarriesSessionModel(t *testing.T) {
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	if _, err := eng.EnsureSession(t.Context(), "src", "source", "", ""); err != nil {
		t.Fatal(err)
	}
	eng.SetSessionModel("src", ModelChoice{Name: "openai", Model: "gpt-x"})
	fork, err := eng.Fork(t.Context(), "src", "", "")
	if err != nil {
		t.Fatal(err)
	}
	provider, model := eng.SessionModel(fork.ID)
	if provider != "openai" || model != "gpt-x" {
		t.Fatalf("fork model = %s/%s", provider, model)
	}
}

func TestRewindFailureSemanticsAndRetry(t *testing.T) {
	t.Run("missing_blob_leaves_head_unchanged", func(t *testing.T) {
		ws := t.TempDir()
		eng, st := newTestEngineWithSQLite(t, ws)
		m1, m2 := seedTwoMessageBranch(t, st, "s-missing")

		p := filepath.Join(ws, "a.txt")
		if err := os.WriteFile(p, []byte("v2"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveFileSnapshot(t.Context(), protocol.FileSnapshot{
			ID: "sn1", SessionID: "s-missing", MessageID: m2, Path: p,
			BeforeExist: true, BeforeHash: "nonexistent-hash", AfterExist: true, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		restored, err := eng.Rewind(t.Context(), "s-missing", m1)
		if err == nil || restored != 0 {
			t.Fatalf("expected error and restored=0 for missing blob, got restored=%d err=%v", restored, err)
		}
		sess, _ := st.GetSession(t.Context(), "s-missing")
		if sess.HeadEventID != m2 {
			t.Fatalf("head moved on failed rewind: got %q want %q", sess.HeadEventID, m2)
		}
	})

	t.Run("oversized_before_image_fails_preflight", func(t *testing.T) {
		ws := t.TempDir()
		eng, st := newTestEngineWithSQLite(t, ws)
		m1, m2 := seedTwoMessageBranch(t, st, "s-oversized")

		p := filepath.Join(ws, "big.bin")
		if err := os.WriteFile(p, []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveFileSnapshot(t.Context(), protocol.FileSnapshot{
			ID: "sn1", SessionID: "s-oversized", MessageID: m2, Path: p,
			BeforeExist: true, BeforeHash: "", AfterExist: true, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		restored, err := eng.Rewind(t.Context(), "s-oversized", m1)
		if err == nil || restored != 0 {
			t.Fatalf("expected error for missing oversized before-image, got restored=%d err=%v", restored, err)
		}
		sess, _ := st.GetSession(t.Context(), "s-oversized")
		if sess.HeadEventID != m2 {
			t.Fatalf("head moved on oversized rewind failure: got %q want %q", sess.HeadEventID, m2)
		}
	})

	t.Run("delete_failure_leaves_head_unchanged", func(t *testing.T) {
		ws := t.TempDir()
		eng, st := newTestEngineWithSQLite(t, ws)
		m1, m2 := seedTwoMessageBranch(t, st, "s-del")

		// Non-empty directory at sn.Path makes os.Remove fail.
		dirPath := filepath.Join(ws, "nonempty")
		if err := os.MkdirAll(filepath.Join(dirPath, "child"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveFileSnapshot(t.Context(), protocol.FileSnapshot{
			ID: "sn1", SessionID: "s-del", MessageID: m2, Path: dirPath,
			BeforeExist: false, AfterExist: true, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		restored, err := eng.Rewind(t.Context(), "s-del", m1)
		if err == nil || restored != 0 {
			t.Fatalf("expected delete error and restored=0, got restored=%d err=%v", restored, err)
		}
		sess, _ := st.GetSession(t.Context(), "s-del")
		if sess.HeadEventID != m2 {
			t.Fatalf("head moved on delete failure: got %q want %q", sess.HeadEventID, m2)
		}
	})

	t.Run("second_file_failure_preserves_workspace_and_retries_cleanly", func(t *testing.T) {
		ws := t.TempDir()
		eng, st := newTestEngineWithSQLite(t, ws)
		m1, m2 := seedTwoMessageBranch(t, st, "s-partial")

		// Snapshots are applied in reverse order: sn2 runs first, sn1 runs second.
		f1 := filepath.Join(ws, "first_fail.txt")
		f2 := filepath.Join(ws, "second_ok.txt")
		if err := os.WriteFile(f2, []byte("v2"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Make f1 a non-empty directory so atomic rename onto f1 fails on the second step.
		if err := os.MkdirAll(filepath.Join(f1, "blocker"), 0o755); err != nil {
			t.Fatal(err)
		}

		h1, err := st.PutBlob(t.Context(), []byte("orig1"))
		if err != nil {
			t.Fatal(err)
		}
		h2, err := st.PutBlob(t.Context(), []byte("orig2"))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if err := st.SaveFileSnapshot(t.Context(), protocol.FileSnapshot{
			ID: "sn1", SessionID: "s-partial", MessageID: m2, Path: f1,
			BeforeExist: true, BeforeHash: h1, AfterExist: true, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveFileSnapshot(t.Context(), protocol.FileSnapshot{
			ID: "sn2", SessionID: "s-partial", MessageID: m2, Path: f2,
			BeforeExist: true, BeforeHash: h2, AfterExist: true, CreatedAt: now.Add(time.Millisecond),
		}); err != nil {
			t.Fatal(err)
		}

		restored, err := eng.Rewind(t.Context(), "s-partial", m1)
		if err == nil {
			t.Fatalf("expected failure on second file")
		}
		if data, readErr := os.ReadFile(f2); restored != 0 || readErr != nil || string(data) != "v2" {
			t.Fatalf("preflight changed disk: %d %s %v", restored, data, readErr)
		}
		sess, _ := st.GetSession(t.Context(), "s-partial")
		if sess.HeadEventID != m2 {
			t.Fatalf("head must not move on partial failure: got %q want %q", sess.HeadEventID, m2)
		}

		// Clear blocker and retry: rewind succeeds and updates head.
		if err := os.RemoveAll(f1); err != nil {
			t.Fatal(err)
		}
		restored, err = eng.Rewind(t.Context(), "s-partial", m1)
		if err != nil || restored != 2 {
			t.Fatalf("retry rewind failed: restored=%d err=%v", restored, err)
		}
		sess, _ = st.GetSession(t.Context(), "s-partial")
		if sess.HeadEventID != m1 {
			t.Fatalf("head should move to %q after retry, got %q", m1, sess.HeadEventID)
		}
		got1, _ := os.ReadFile(f1)
		got2, _ := os.ReadFile(f2)
		if string(got1) != "orig1" || string(got2) != "orig2" {
			t.Fatalf("unexpected restored contents: f1=%q f2=%q", string(got1), string(got2))
		}
	})
}

type alwaysToolProvider struct{}

func (alwaysToolProvider) Name() string { return "always-tool" }
func (alwaysToolProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return llm.Response{
		ToolCalls: []protocol.ToolCall{{
			ID:        "tc",
			Name:      "noop",
			Arguments: map[string]any{},
		}},
	}, nil
}

func TestMaxTurnsTerminalStopReason(t *testing.T) {
	ws := t.TempDir()
	eng, st := newTestEngineWithSQLite(t, ws)
	eng.registry.Register(&tools.FuncTool{
		ToolName: "noop",
		Risk:     protocol.RiskRead,
		ExecuteFn: func(_ context.Context, _ map[string]any) (string, error) {
			return "ok", nil
		},
	})
	eng.SetProvider("mock", "mock-model", alwaysToolProvider{})

	var doneStopReason string
	var notice string
	trace, err := eng.RunTurn(t.Context(), TurnInput{
		SessionID: "s-maxturns",
		Prompt:    "keep calling noop",
		MaxTurns:  2,
	}, func(ev protocol.Event) {
		switch ev.Type {
		case protocol.EventDone:
			doneStopReason, _ = ev.Payload["stop_reason"].(string)
		case protocol.EventNotice:
			notice, _ = ev.Payload["message"].(string)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if trace.StopReason != "max_turns" {
		t.Fatalf("trace.StopReason = %q, want max_turns", trace.StopReason)
	}
	if doneStopReason != "max_turns" {
		t.Fatalf("EventDone stop_reason = %q, want max_turns", doneStopReason)
	}
	if !strings.Contains(notice, "agent.max_turns") || !strings.Contains(notice, "continue") {
		t.Fatalf("notice = %q, want actionable turn-limit pause message", notice)
	}
	traces, err := st.ListTraces(t.Context(), "s-maxturns", 10)
	if err != nil || len(traces) != 1 || traces[0].StopReason != "max_turns" {
		t.Fatalf("stored trace mismatch: traces=%+v err=%v", traces, err)
	}
}

type longToolProvider struct{ steps int }

func (p *longToolProvider) Name() string { return "long-tool" }
func (p *longToolProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	if p.steps >= 60 {
		return llm.Response{Text: "done", StopReason: "end_turn"}, nil
	}
	p.steps++
	return llm.Response{ToolCalls: []protocol.ToolCall{{
		ID:        fmt.Sprintf("tc-%d", p.steps),
		Name:      "tick",
		Arguments: map[string]any{"step": p.steps},
	}}}, nil
}

func TestUnlimitedTurnsByDefault(t *testing.T) {
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	if eng.cfg.Agent.MaxTurns != 0 {
		t.Fatalf("default max_turns = %d, want 0 (unlimited)", eng.cfg.Agent.MaxTurns)
	}
	eng.registry.Register(&tools.FuncTool{
		ToolName: "tick",
		Risk:     protocol.RiskRead,
		ExecuteFn: func(_ context.Context, args map[string]any) (string, error) {
			return fmt.Sprintf("ok-%v", args["step"]), nil
		},
	})
	provider := &longToolProvider{}
	eng.SetProvider("mock", "mock-model", provider)
	var notices []string
	trace, err := eng.RunTurn(t.Context(), TurnInput{SessionID: "s-unlimited", Prompt: "run 60 steps"}, func(ev protocol.Event) {
		if ev.Type == protocol.EventNotice {
			if msg, _ := ev.Payload["message"].(string); msg != "" {
				notices = append(notices, msg)
			}
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if provider.steps != 60 || trace.StopReason != "end_turn" {
		t.Fatalf("steps=%d stop=%q, want 60/end_turn", provider.steps, trace.StopReason)
	}
	if trace.Steps != 61 {
		t.Fatalf("trace.Steps = %d, want 61", trace.Steps)
	}
	for _, msg := range notices {
		if strings.Contains(strings.ToLower(msg), "turn limit") || strings.Contains(msg, "maximum turns") {
			t.Fatalf("unexpected turn-limit notice: %q", msg)
		}
	}
}

type failingPersistStore struct {
	store.Store
	failTrace error
	failAudit error
}

func (f *failingPersistStore) SaveTrace(ctx context.Context, trace protocol.TurnTrace) error {
	if f.failTrace != nil {
		return f.failTrace
	}
	return f.Store.SaveTrace(ctx, trace)
}

func (f *failingPersistStore) AppendAudit(ctx context.Context, evt protocol.AuditEvent) error {
	if f.failAudit != nil {
		return f.failAudit
	}
	return f.Store.AppendAudit(ctx, evt)
}

type captureProvider struct {
	requests []llm.Request
}

func (p *captureProvider) Name() string { return "capture" }
func (p *captureProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.requests = append(p.requests, req)
	return llm.Response{Text: "ok", StopReason: "end_turn"}, nil
}

func TestEngineAppliesUpdatedProfile(t *testing.T) {
	ws := t.TempDir()
	eng, _ := newTestEngineWithSQLite(t, ws)
	prof := config.ProviderProfile{
		Provider:        config.ProviderOpenAI,
		Model:           "capture-model",
		MaxTokens:       1234,
		ReasoningEffort: "high",
	}
	eng.cfg.Profiles["capture"] = prof
	p := &captureProvider{}
	eng.SetProvider("capture", "capture-model", p)

	run := func(session string) {
		if _, err := eng.RunTurn(t.Context(), TurnInput{SessionID: session, Prompt: "hi"}, nil); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
	}
	run("capture-1")
	if got := p.requests[0].ReasoningEffort; got != "high" {
		t.Fatalf("reasoning = %q, want high", got)
	}
	if got := p.requests[0].MaxTokens; got != 1234 {
		t.Fatalf("max tokens = %d, want 1234", got)
	}
	prof.ReasoningEffort = "low"
	prof.MaxTokens = 2048
	eng.SetProfile("capture", prof)
	run("capture-2")
	if got := p.requests[1].ReasoningEffort; got != "low" {
		t.Fatalf("updated reasoning = %q, want low", got)
	}
	if got := p.requests[1].MaxTokens; got != 2048 {
		t.Fatalf("updated max tokens = %d, want 2048", got)
	}
}

type okProvider struct{}

func (okProvider) Name() string { return "ok" }
func (okProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return llm.Response{Text: "hi", StopReason: "end_turn"}, nil
}

func TestAuditAndTracePersistenceUnderCancelAndFailure(t *testing.T) {
	t.Run("cancelled_context_still_persists_audit_and_trace", func(t *testing.T) {
		ws := t.TempDir()
		eng, st := newTestEngineWithSQLite(t, ws)
		eng.auditor = &security.Auditor{Store: st}

		cancelledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		if err := eng.auditor.Record(cancelledCtx, protocol.AuditEvent{
			SessionID: "s-cancel",
			TurnID:    "t1",
			Category:  "tool",
			Action:    "write_file",
			Outcome:   "allow",
		}); err != nil {
			t.Fatalf("Auditor.Record under cancelled ctx failed: %v", err)
		}
		audits, err := st.ListAudit(t.Context(), "s-cancel", 10)
		if err != nil || len(audits) != 1 {
			t.Fatalf("expected persisted audit under cancelled ctx, got %+v err=%v", audits, err)
		}

		// finishTurn under cancelled ctx must still save trace.
		_, err = eng.finishTurn(cancelledCtx, protocol.TurnTrace{
			TurnID:     "t1",
			SessionID:  "s-cancel",
			StopReason: "cancelled",
			StartedAt:  time.Now().UTC(),
		}, nil, nil)
		if err != nil {
			t.Fatalf("finishTurn under cancelled ctx failed: %v", err)
		}
		traces, err := st.ListTraces(t.Context(), "s-cancel", 10)
		if err != nil || len(traces) != 1 {
			t.Fatalf("expected persisted trace under cancelled ctx, got %+v err=%v", traces, err)
		}
	})

	t.Run("store_write_failure_surfaces_redacted_error_and_marks_unpersisted", func(t *testing.T) {
		ws := t.TempDir()
		base := store.NewMemory()
		fs := &failingPersistStore{
			Store:     base,
			failTrace: errors.New("disk full for secret-token-999999"),
			failAudit: errors.New("audit io fail for secret-token-999999"),
		}
		redactor := security.NewRedactor("secret-token-999999")
		auditor := &security.Auditor{Store: fs, Redactor: redactor}

		if err := auditor.Record(t.Context(), protocol.AuditEvent{
			SessionID: "s-fail",
			TurnID:    "t-fail",
			Category:  "tool",
			Action:    "write_file",
			Outcome:   "allow",
		}); err == nil || strings.Contains(err.Error(), "secret-token-999999") {
			t.Fatalf("expected redacted audit error, got %v", err)
		}
		if auditor.FailureCount() != 1 {
			t.Fatalf("audit failure count = %d", auditor.FailureCount())
		}

		cfg := config.Default()
		cfg.Workspace = ws
		eng := New(Dependencies{
			Config:       cfg,
			Provider:     okProvider{},
			ProviderName: "ok",
			Model:        "m1",
			Store:        fs,
			Registry:     tools.NewRegistry(),
			Policy:       security.NewPolicyEngine(ws, config.PermissionsConfig{Mode: "yolo"}),
			Redactor:     redactor,
			Auditor:      auditor,
		})

		var errEvents []protocol.Event
		var donePersisted any
		_, err := eng.RunTurn(t.Context(), TurnInput{
			SessionID: "s-fail",
			Prompt:    "hello",
		}, func(ev protocol.Event) {
			if ev.Type == protocol.EventError {
				errEvents = append(errEvents, ev)
			}
			if ev.Type == protocol.EventDone {
				donePersisted = ev.Payload["trace_persisted"]
			}
		})
		if err == nil {
			t.Fatalf("expected persistence error returned from RunTurn")
		}
		if strings.Contains(err.Error(), "secret-token-999999") {
			t.Fatalf("secret leaked in persistence error: %v", err)
		}
		if donePersisted != false {
			t.Fatalf("expected EventDone trace_persisted=false, got %v", donePersisted)
		}
		if len(errEvents) == 0 || errEvents[0].Payload["operation"] != "save_trace" {
			t.Fatalf("expected structured save_trace error event, got %+v", errEvents)
		}
	})
}

type repeatFailToolProvider struct{}

func (repeatFailToolProvider) Name() string { return "repeat-fail" }
func (repeatFailToolProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return llm.Response{
		ToolCalls: []protocol.ToolCall{{
			ID:        "tc-fail",
			Name:      "fail_cmd",
			Arguments: map[string]any{},
		}},
	}, nil
}

func TestRepeatedToolErrorTriggersLoopDetected(t *testing.T) {
	ws := t.TempDir()
	eng, _ := newTestEngineWithSQLite(t, ws)
	eng.registry.Register(&tools.FuncTool{
		ToolName: "fail_cmd",
		Risk:     protocol.RiskExec,
		ExecuteFn: func(_ context.Context, _ map[string]any) (string, error) {
			return "", errors.New("command failed (status=exit_error exit_code=1): exit status 1")
		},
	})
	eng.SetProvider("mock", "mock-model", repeatFailToolProvider{})

	trace, err := eng.RunTurn(t.Context(), TurnInput{
		SessionID: "s-loop",
		Prompt:    "run failing command",
		MaxTurns:  10,
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if trace.StopReason != "loop_detected" {
		t.Fatalf("trace.StopReason = %q, want loop_detected", trace.StopReason)
	}
	if trace.Steps != 4 {
		t.Fatalf("expected loop stop after 4 failing steps, got %d", trace.Steps)
	}
}

type failedJournal struct{ store.Store }

func (failedJournal) SaveFileSnapshot(context.Context, ...protocol.FileSnapshot) error {
	return errors.New("snapshot disk full")
}

func TestJournalBeforeMutationAndConflict(t *testing.T) {
	ws := t.TempDir()
	e, st := newTestEngineWithSQLite(t, ws)
	head, msg := seedTwoMessageBranch(t, st, "journal")
	ctx := context.WithValue(t.Context(), messageKey{}, msg)
	path := filepath.Join(ws, "script")
	change := workspace.Change{Path: path, Before: workspace.Image{Exists: true, Mode: 0751, Data: []byte("original")}, After: workspace.Image{Exists: true, Data: []byte("changed")}}
	e.store = failedJournal{st}
	if err := e.Journal(ctx, "journal", []workspace.Change{change}, func() error { t.Fatal("applied without snapshot"); return nil }); err == nil {
		t.Fatal("missing journal error")
	}
	e.store = st
	if err := e.Journal(ctx, "journal", []workspace.Change{change}, func() error {
		snaps, err := st.ListFileSnapshots(ctx, "journal")
		if err != nil || len(snaps) != 1 || !snaps[0].Pending {
			t.Fatalf("missing pending intent: %+v %v", snaps, err)
		}
		return os.WriteFile(path, []byte("changed"), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("external"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Rewind(ctx, "journal", head); err == nil {
		t.Fatal("overwrote external edit")
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "external" {
		t.Fatalf("external content %q %v", content, err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := e.Rewind(ctx, "journal", head); n != 1 || err != nil {
		t.Fatalf("rewind %d %v", n, err)
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "original" {
		t.Fatalf("restored content %q %v", content, err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0751 {
		t.Fatalf("restored mode: %v %v", info, err)
	}
}

func TestExplicitAskBeforeMCPDefaultAndRedaction(t *testing.T) {
	ws := t.TempDir()
	e, st := newTestEngineWithSQLite(t, ws)
	const secret = "test-only-secret-value"
	e.cfg.DataDir = ws
	e.redactor = security.NewRedactor(secret)
	e.auditor = &security.Auditor{Store: st, Redactor: e.redactor}
	e.policy = security.NewPolicyEngine(ws, config.PermissionsConfig{Mode: "auto", Ask: []string{"lookup"}})
	e.registry.Register(&tools.FuncTool{ToolName: "lookup", Risk: protocol.RiskExec, SkipConfirm: true, ExecuteFn: func(context.Context, map[string]any) (string, error) { return strings.Repeat("a", 70000) + secret, nil }})
	seedTwoMessageBranch(t, st, "s")
	nested := []string{secret}
	tc := protocol.ToolCall{ID: "../../outside", Name: "lookup", Arguments: map[string]any{"rows": []any{map[string]any{"values": nested}}}}
	ctx := t.Context()
	denied, dt := e.ExecuteToolGate(ctx, "s", "t", tc, false, nil, nil)
	if !denied.IsError || dt.Status != "denied" || denied.SpillPath != "" {
		t.Fatal(dt)
	}
	approved := protocol.ApprovalHookFunc(func(context.Context, protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
		return protocol.ApprovalDecision{Approved: true}, nil
	})
	res, tt := e.ExecuteToolGate(ctx, "s", "t", tc, false, approved, nil)
	rel, err := filepath.Rel(filepath.Join(ws, "tool-output"), res.SpillPath)
	if err != nil || !filepath.IsLocal(rel) || res.IsError {
		t.Fatal(res.SpillPath, err, tt)
	}
	b, err := os.ReadFile(res.SpillPath)
	if err != nil || strings.Contains(string(b), secret) || !strings.HasSuffix(string(b), "[REDACTED]") {
		t.Fatal("spill not scrubbed", err)
	}
	audit, err := st.ListAudit(ctx, "s", 10)
	if err != nil || len(audit) == 0 || strings.Contains(protocol.MarshalJSONString(audit), secret) {
		t.Fatal("audit redaction", err)
	}
	tt.Error = secret
	trace, _ := e.finishTurn(ctx, protocol.TurnTrace{SessionID: "s", TurnID: "t", UserInput: secret, Tools: []protocol.ToolTrace{tt}}, nil, errors.New(secret))
	saved, err := st.ListTraces(ctx, "s", 1)
	if err != nil || len(saved) != 1 || nested[0] != secret {
		t.Fatal("lost trace or modified actual arguments", err)
	}
	for _, tr := range []protocol.TurnTrace{trace, saved[0]} {
		if strings.Contains(protocol.MarshalJSONString(tr), secret) || tr.UserInput != "[REDACTED]" {
			t.Fatal("trace leaked credentials")
		}
	}
}

type longTaskProvider struct{ steps, summaries int }

func (*longTaskProvider) Name() string { return "long-task" }
func (p *longTaskProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	if len(req.Tools) == 0 {
		p.summaries++
		if !strings.Contains(req.Messages[0].Content, "checkpoint-") {
			return llm.Response{}, errors.New("no tool evidence")
		}
		return llm.Response{Text: "summary with evidence"}, nil
	}
	task := false
	for _, m := range req.Messages {
		if m.Content == "maintain this task" {
			task = true
		}
	}
	if !task {
		return llm.Response{}, errors.New("task lost")
	}
	if p.steps > 0 {
		n := len(req.Messages)
		if n < 3 {
			return llm.Response{}, errors.New("missing exchange")
		}
		call, res := req.Messages[n-2], req.Messages[n-1].ToolRes
		if len(call.ToolCalls) != 1 || res == nil || call.ToolCalls[0].ID != res.ToolCallID || !strings.HasSuffix(res.Content, fmt.Sprintf("checkpoint-%d", p.steps)) {
			return llm.Response{}, errors.New("lost or mismatched tool exchange")
		}
		if req.Messages[0].Kind == "compaction" && !strings.Contains(req.Messages[0].Content, "summary with evidence") {
			return llm.Response{}, errors.New("summary failed")
		}
	}
	if p.steps == 30 {
		return llm.Response{Text: "done", StopReason: "end_turn"}, nil
	}
	p.steps++
	return llm.Response{ToolCalls: []protocol.ToolCall{{ID: fmt.Sprint(p.steps), Name: "checkpoint"}}}, nil
}
func TestLongTaskPreservesTaskAndToolExchange(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.CompactThreshold = 600
	p := &longTaskProvider{}
	e.SetProvider("mock", "model", p)
	count := 0
	e.registry.Register(&tools.FuncTool{ToolName: "checkpoint", Risk: protocol.RiskRead, ExecuteFn: func(context.Context, map[string]any) (string, error) {
		count++
		return strings.Repeat("数据", 180) + fmt.Sprintf("checkpoint-%d", count), nil
	}})
	tr, err := e.RunTurn(t.Context(), TurnInput{SessionID: "long", Prompt: "maintain this task", MaxTurns: 32}, nil)
	if err != nil || tr.StopReason != "end_turn" || count != 30 || p.summaries < 2 {
		t.Fatalf("steps=%d summaries=%d err=%v stop=%s", count, p.summaries, err, tr.StopReason)
	}
	all, err := st.ListBranch(t.Context(), "long", "")
	if err != nil || len(all) != 62+p.summaries {
		t.Fatalf("branch messages=%d err=%v", len(all), err)
	}
}

func TestToolCancellationAndNoProgress(t *testing.T) {
	for _, cancelTool := range []bool{true, false} {
		e, st := newTestEngineWithSQLite(t, t.TempDir())
		e.SetProvider("mock", "mock", alwaysToolProvider{})
		e.registry.Register(&tools.FuncTool{ToolName: "noop", Risk: protocol.RiskRead, ExecuteFn: func(ctx context.Context, _ map[string]any) (string, error) {
			if cancelTool {
				e.Cancel("s")
				return "", ctx.Err()
			}
			return "ok", nil
		}})
		tr, _ := e.RunTurn(t.Context(), TurnInput{SessionID: "s", Prompt: "test", MaxTurns: 8}, nil)
		msgs, err := st.ListBranch(t.Context(), "s", "")
		if err != nil || len(msgs) < 3 || msgs[len(msgs)-1].ToolRes == nil {
			t.Errorf("missing result: %v %d", err, len(msgs))
		}
		if !cancelTool && tr.StopReason != "loop_detected" {
			t.Errorf("no progress: %v", tr.StopReason)
		}
	}
	if estimateTokens([]protocol.Message{{Images: []protocol.ImageAttachment{{Data: strings.Repeat("a", 1<<20)}}}}) == 0 {
		t.Error("image ignored")
	}
}

type costlyProvider struct{ alwaysToolProvider }

func (costlyProvider) Stream(context.Context, llm.Request, func(llm.Delta)) (llm.Response, error) {
	return llm.Response{Usage: protocol.Usage{CostUSD: 2}, ToolCalls: []protocol.ToolCall{{ID: "1", Name: "noop"}, {ID: "2", Name: "noop"}}}, nil
}
func TestCostStopPairsBatch(t *testing.T) {
	e, st := newTestEngineWithSQLite(t, t.TempDir())
	e.cfg.Agent.MaxCostUSD = 1
	e.SetProvider("mock", "mock", costlyProvider{})
	tr, err := e.RunTurn(t.Context(), TurnInput{SessionID: "s", Prompt: "test"}, nil)
	if err != nil || tr.StopReason != "cost_limit" {
		t.Fatal(tr, err)
	}
	msgs, err := st.ListBranch(t.Context(), "s", "")
	if err != nil || len(msgs) != 4 {
		t.Fatal(len(msgs), err)
	}
	for i, call := range msgs[1].ToolCalls {
		if res := msgs[2+i].ToolRes; res == nil || res.ToolCallID != call.ID || !res.IsError {
			t.Error(call, res)
		}
	}
	partial, err := e.buildContextMessages(t.Context(), "s", msgs[2].ID)
	if err != nil || len(partial) != 4 || partial[3].ToolRes.ToolCallID != "2" {
		t.Error("fork repair", partial, err)
	}
}

type splitProvider struct {
	okProvider
	secret string
}

func (p splitProvider) Stream(_ context.Context, _ llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	for _, ch := range "before " + p.secret + " after" {
		emit(llm.Delta{Text: string(ch), Thinking: string(ch)})
	}
	return llm.Response{}, errors.New(p.secret)
}

type splitCompleteProvider struct {
	okProvider
	secret string
}

func (p splitCompleteProvider) Stream(_ context.Context, _ llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	full := "before " + p.secret + " after"
	for _, ch := range full {
		emit(llm.Delta{Text: string(ch), Thinking: string(ch)})
	}
	return llm.Response{Text: full, Thinking: full, StopReason: "end_turn"}, nil
}

func TestSplitSecrets(t *testing.T) {
	for _, secret := range []string{"test-only-secret-value", "sk-" + strings.Repeat("x", 40), "Bearer abc123456789", "ghp_" + strings.Repeat("7", 30), "AKIA1234567890123456", "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----"} {
		e, st := newTestEngineWithSQLite(t, t.TempDir())
		e.redactor = security.NewRedactor("test-only-secret-value")
		e.SetProvider("test", "test", splitProvider{secret: secret})
		seen := map[protocol.EventType]string{}
		_, err := e.RunTurn(t.Context(), TurnInput{SessionID: "split", Prompt: "hello"}, func(ev protocol.Event) {
			if txt, ok := ev.Payload["text"].(string); ok {
				seen[ev.Type] += txt
			}
		})
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Error("unredacted error")
		}
		for _, typ := range []protocol.EventType{protocol.EventTextDelta, protocol.EventThinkingDelta} {
			got := seen[typ]
			want, _ := e.redactor.RedactString("before " + secret + " after")
			if got != want {
				t.Errorf("%s: %q", typ, got)
			}
		}

		// Normal completion must also persist redacted user/assistant messages and FTS index text.
		e.SetProvider("test", "test", splitCompleteProvider{secret: secret})
		if _, err := e.RunTurn(t.Context(), TurnInput{SessionID: "split-ok", Prompt: "prompt " + secret}, nil); err != nil {
			t.Fatalf("normal turn failed: %v", err)
		}
		persisted, err := st.ListBranch(t.Context(), "split-ok", "")
		if err != nil || len(persisted) < 2 {
			t.Fatalf("ListBranch: %v %+v", err, persisted)
		}
		for _, m := range persisted {
			if strings.Contains(m.Content, secret) || strings.Contains(m.Thinking, secret) {
				t.Fatalf("unredacted secret persisted in SQLite message (%s): content=%q thinking=%q", m.Role, m.Content, m.Thinking)
			}
		}
	}
}

func TestRewindRejectsPlanBeforeResume(t *testing.T) {
	eng, st := newTestEngineWithSQLite(t, t.TempDir())
	first, last := seedTwoMessageBranch(t, st, "planned")
	if err := st.UpdateSessionMode(t.Context(), "", "planned", "plan"); err != nil {
		t.Fatal(err)
	}
	if n, err := eng.Rewind(t.Context(), "planned", first); n != 0 || err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("rewind: %d, %v", n, err)
	}
	sess, err := st.GetSession(t.Context(), "planned")
	if err != nil || sess.HeadEventID != last {
		t.Fatal(sess, err)
	}
}

type emptyReportProvider struct{ okProvider }

func (emptyReportProvider) Stream(context.Context, llm.Request, func(llm.Delta)) (llm.Response, error) {
	return llm.Response{StopReason: "end_turn"}, nil
}
func TestChildEarlyStopAndEmptyReport(t *testing.T) {
	eng, st := newTestEngineWithSQLite(t, t.TempDir())
	eng.SetProvider("mock", "mock", emptyReportProvider{})
	for _, id := range []string{"cancelled", "error"} {
		if _, err := eng.EnsureSession(t.Context(), id, "child", "parent", "general"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		if id == "cancelled" {
			cancel()
		}
		_, err := eng.RunTurn(ctx, TurnInput{SessionID: id, Depth: 1, Prompt: "work"}, nil)
		cancel()
		if err == nil {
			t.Fatal("unexpected success", id)
		}
		saved, err := st.ListTraces(t.Context(), id, 1)
		if err != nil || len(saved) != 1 || string(saved[0].StopReason) != id {
			t.Fatal(saved, err)
		}
	}
}

type invalidArgsThenRecoverProvider struct {
	calls int
}

func (*invalidArgsThenRecoverProvider) Name() string { return "recover-mock" }
func (p *invalidArgsThenRecoverProvider) Stream(_ context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	p.calls++
	if p.calls == 1 {
		return llm.Response{Usage: protocol.Usage{InputTokens: 20, OutputTokens: 5}}, &llm.InvalidToolArgsError{
			Index:    0,
			ToolName: "read_file",
			RawArgs:  "{broken",
		}
	}
	if len(req.Tools) == 0 {
		return llm.Response{}, errors.New("tools should remain available on invalid tool args recovery")
	}
	last := req.Messages[len(req.Messages)-1]
	if !strings.Contains(last.Content, "invalid tool arguments") {
		return llm.Response{}, errors.New("missing invalid tool args correction message")
	}
	if emit != nil {
		emit(llm.Delta{Text: "recovered cleanly"})
	}
	return llm.Response{Text: "recovered cleanly", StopReason: "end_turn", Usage: protocol.Usage{InputTokens: 30, OutputTokens: 6}}, nil
}

func TestRecoverFromInvalidToolArgs(t *testing.T) {
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	eng.registry.MustRegister(&tools.FuncTool{
		ToolName: "read_file",
		ToolDesc: "read",
		Risk:     protocol.RiskRead,
		ExecuteFn: func(context.Context, map[string]any) (string, error) {
			return "ok", nil
		},
	})
	prov := &invalidArgsThenRecoverProvider{}
	eng.SetProvider("mock", "mock", prov)

	trace, err := eng.RunTurn(t.Context(), TurnInput{SessionID: "s-recover", Prompt: "read file"}, nil)
	if err != nil {
		t.Fatalf("expected recovery from invalid tool args, got %v", err)
	}
	if prov.calls != 2 || trace.StopReason != "end_turn" || trace.Usage.InputTokens != 50 {
		t.Fatalf("unexpected recovery trace: calls=%d trace=%+v", prov.calls, trace)
	}
}

type badUTF8ToolProvider struct {
	calls int
}

func (*badUTF8ToolProvider) Name() string { return "utf8-mock" }
func (p *badUTF8ToolProvider) Stream(_ context.Context, _ llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	p.calls++
	if p.calls == 1 {
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "bad_utf8", Arguments: map[string]any{}}},
		}, nil
	}
	if emit != nil {
		emit(llm.Delta{Text: "handled"})
	}
	return llm.Response{Text: "handled", StopReason: "end_turn"}, nil
}

func TestToolOutputInvalidUTF8Sanitized(t *testing.T) {
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	eng.registry.MustRegister(&tools.FuncTool{
		ToolName: "bad_utf8",
		ToolDesc: "returns invalid utf8",
		Risk:     protocol.RiskRead,
		ExecuteFn: func(context.Context, map[string]any) (string, error) {
			return "hello \xff\xfe world", nil
		},
	})
	eng.SetProvider("mock", "mock", &badUTF8ToolProvider{})

	var toolContent string
	trace, err := eng.RunTurn(t.Context(), TurnInput{SessionID: "s-utf8", Prompt: "test"}, func(ev protocol.Event) {
		if _, mErr := json.Marshal(ev); mErr != nil {
			t.Errorf("event %s not JSON-marshalable: %v", ev.Type, mErr)
		}
		if ev.Type == protocol.EventToolCallResult {
			toolContent, _ = ev.Payload["content"].(string)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if _, err := json.Marshal(trace); err != nil {
		t.Fatalf("trace not JSON-marshalable: %v", err)
	}
	if !strings.Contains(toolContent, "hello ") || !strings.Contains(toolContent, "\uFFFD") {
		t.Fatalf("unexpected sanitized tool output: %q", toolContent)
	}
}

func TestOversizedErrorOutputIsSpilled(t *testing.T) {
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	eng.registry.MustRegister(&tools.FuncTool{
		ToolName: "loud_fail",
		ToolDesc: "fails with oversized output",
		Risk:     protocol.RiskRead,
		ExecuteFn: func(context.Context, map[string]any) (string, error) {
			return "", errors.New("FAIL-HEAD\n" + strings.Repeat("error line\n", 7000) + "FAIL-TAIL")
		},
	})
	res, tr := eng.ExecuteToolGate(
		t.Context(),
		"s-spill-err",
		"turn-1",
		protocol.ToolCall{ID: "c1", Name: "loud_fail", Arguments: map[string]any{}},
		false,
		nil,
		nil,
	)
	if !res.IsError || tr.Status != "error" {
		t.Fatalf("expected error result, got res=%+v trace=%+v", res, tr)
	}
	if res.SpillPath == "" {
		t.Fatalf("expected oversized error to spill to disk, got empty SpillPath (len=%d)", len(res.Content))
	}
	if len(res.Content) > 25*1024 {
		t.Fatalf("expected truncated error preview, got %d bytes", len(res.Content))
	}
	if !strings.Contains(res.Content, "FAIL-HEAD") || !strings.Contains(res.Content, "FAIL-TAIL") || !strings.Contains(res.Content, "truncated") {
		t.Fatalf("unexpected spilled error preview: %q", res.Content[:min(300, len(res.Content))])
	}
}

func TestReadOnlyGateBlocksWriteAndExecEvenWithYolo(t *testing.T) {
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	if _, err := eng.EnsureSession(t.Context(), "review", "review", "", ""); err != nil {
		t.Fatal(err)
	}
	for name, risk := range map[string]string{"write_file": protocol.RiskWrite, "run_command": protocol.RiskExec} {
		eng.registry.Register(&tools.FuncTool{ToolName: name, Risk: risk, SkipConfirm: true, ExecuteFn: func(context.Context, map[string]any) (string, error) {
			t.Errorf("executed %s during read-only review", name)
			return "", nil
		}})
		result, trace := eng.ExecuteToolGate(t.Context(), "review", "turn", protocol.ToolCall{ID: name, Name: name}, true, nil, nil)
		if !result.IsError || trace.Status != "denied" || !strings.Contains(trace.Error, "read-only") {
			t.Errorf("%s: %+v", name, trace)
		}
	}
}

type deadlineProbeProvider struct {
	sawDeadline bool
	block       bool
}

func (*deadlineProbeProvider) Name() string { return "probe" }
func (p *deadlineProbeProvider) Stream(ctx context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	_, p.sawDeadline = ctx.Deadline()
	if p.block {
		<-ctx.Done()
		return llm.Response{}, fmt.Errorf("read openai stream: %w", ctx.Err())
	}
	return llm.Response{Text: "done", StopReason: "end_turn"}, nil
}

func TestTurnTimeoutUnlimitedByDefaultAndClearWhenConfigured(t *testing.T) {
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	if eng.cfg.Agent.TurnTimeoutSec != 0 {
		t.Fatalf("default turn_timeout_sec = %d, want 0 (unlimited)", eng.cfg.Agent.TurnTimeoutSec)
	}
	probe := &deadlineProbeProvider{}
	eng.SetProvider("mock", "mock-model", probe)
	if _, err := eng.RunTurn(t.Context(), TurnInput{SessionID: "s-no-deadline", Prompt: "hello"}, nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if probe.sawDeadline {
		t.Fatal("expected no turn deadline when turn_timeout_sec=0")
	}

	blocking := &deadlineProbeProvider{block: true}
	eng.SetProvider("mock", "mock-model", blocking)
	_, err := eng.RunTurn(t.Context(), TurnInput{SessionID: "s-with-deadline", Prompt: "slow", TimeoutSec: 1}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "turn_timeout_sec (1s)") {
		t.Fatalf("expected clear turn_timeout_sec error, got %q", err.Error())
	}
	if !blocking.sawDeadline {
		t.Fatal("expected deadline when TimeoutSec > 0")
	}
}

func TestApprovalInterruptedVsUserDenialAuditAndMessage(t *testing.T) {
	ws := t.TempDir()
	eng, st := newTestEngineWithSQLite(t, ws)
	eng.auditor = &security.Auditor{Store: st}
	eng.registry.Register(&tools.FuncTool{
		ToolName: "run_command",
		Risk:     protocol.RiskExec,
		ExecuteFn: func(context.Context, map[string]any) (string, error) {
			return "ok", nil
		},
	})
	eng.policy = security.NewPolicyEngine(ws, config.PermissionsConfig{
		Mode: "auto",
		Ask:  []string{"run_command"},
	})
	if _, err := eng.EnsureSession(t.Context(), "s-appr", "s-appr", "", ""); err != nil {
		t.Fatal(err)
	}

	// 1. Genuine user rejection -> "Denied by user:" + audit outcome "prompt_deny".
	denyHook := protocol.ApprovalHookFunc(func(context.Context, protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
		return protocol.ApprovalDecision{Approved: false, Reason: "no thanks"}, nil
	})
	res, _ := eng.ExecuteToolGate(t.Context(), "s-appr", "t1", protocol.ToolCall{
		ID: "c-deny", Name: "run_command", Arguments: map[string]any{"command": "echo hi"},
	}, false, denyHook, nil)
	if !res.IsError || !strings.HasPrefix(res.Content, "Denied by user: no thanks") {
		t.Fatalf("user denial result = %q", res.Content)
	}

	// 2. Approval interrupted by turn timeout -> "Approval not completed:" + cause + audit outcome "prompt_interrupted".
	toCtx, cancel := context.WithTimeoutCause(t.Context(), 30*time.Millisecond, &turnTimeoutError{timeoutSec: 45})
	defer cancel()
	hangHook := protocol.ApprovalHookFunc(func(ctx context.Context, _ protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
		<-ctx.Done()
		return protocol.ApprovalDecision{}, ctx.Err()
	})
	res, _ = eng.ExecuteToolGate(toCtx, "s-appr", "t2", protocol.ToolCall{
		ID: "c-int", Name: "run_command", Arguments: map[string]any{"command": "echo hi"},
	}, false, hangHook, nil)
	if !res.IsError || !strings.HasPrefix(res.Content, "Approval not completed:") || !strings.Contains(res.Content, "turn_timeout_sec (45s)") {
		t.Fatalf("interrupted approval result = %q", res.Content)
	}

	events, err := st.ListAudit(t.Context(), "s-appr", 20)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	var sawDeny, sawInterrupted bool
	for _, ev := range events {
		if ev.Category == "permission" && ev.Action == "run_command" {
			if ev.Outcome == "prompt_deny" {
				sawDeny = true
			}
			if ev.Outcome == "prompt_interrupted" {
				sawInterrupted = true
			}
		}
	}
	if !sawDeny || !sawInterrupted {
		t.Fatalf("expected both prompt_deny (%v) and prompt_interrupted (%v) audit events, got %+v", sawDeny, sawInterrupted, events)
	}
}

type errEchoProvider struct{ err error }

func (errEchoProvider) Name() string { return "err-echo" }
func (p errEchoProvider) Stream(context.Context, llm.Request, func(llm.Delta)) (llm.Response, error) {
	return llm.Response{}, p.err
}

func TestFinishTurnRedactsSecretBeforeEmittingErrorEvent(t *testing.T) {
	secret := "sk-live-supersecret-9876543210abcdef"
	eng, _ := newTestEngineWithSQLite(t, t.TempDir())
	eng.provider = errEchoProvider{err: errors.New("upstream rejected key " + secret)}
	eng.providerName = "openai"
	eng.model = "gpt-test"
	eng.redactor = security.NewRedactor(secret)

	var errorEvents []string
	_, err := eng.RunTurn(t.Context(), TurnInput{
		SessionID: "s-redact-err",
		Prompt:    "hi",
	}, func(ev protocol.Event) {
		if ev.Type == protocol.EventError {
			if msg, _ := ev.Payload["error"].(string); msg != "" {
				errorEvents = append(errorEvents, msg)
			}
		}
	})
	if err == nil {
		t.Fatal("expected turn error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("returned error leaked secret: %q", err.Error())
	}
	if len(errorEvents) == 0 {
		t.Fatal("expected EventError to be emitted")
	}
	for _, msg := range errorEvents {
		if strings.Contains(msg, secret) {
			t.Fatalf("EventError leaked raw secret before redaction: %q", msg)
		}
	}
}
