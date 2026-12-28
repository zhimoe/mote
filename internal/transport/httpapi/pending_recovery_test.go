package httpapi

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type pendingTestProvider struct {
	parentCalls atomic.Int32
	childCalls  atomic.Int32
}

func (p *pendingTestProvider) Name() string { return "pending-test" }

func (p *pendingTestProvider) Stream(_ context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	isChild := false
	for _, m := range req.Messages {
		if strings.Contains(m.Content, "run gated check") {
			isChild = true
			break
		}
	}
	if !isChild {
		if p.parentCalls.Add(1) == 1 {
			call := protocol.ToolCall{
				ID:   "call-spawn",
				Name: "spawn_agent",
				Arguments: map[string]any{
					"profile":    "general",
					"task":       "run gated check",
					"background": true,
				},
			}
			return llm.Response{ToolCalls: []protocol.ToolCall{call}, StopReason: "tool_calls"}, nil
		}
		if emit != nil {
			emit(llm.Delta{Text: "Spawned background worker."})
		}
		return llm.Response{Text: "Spawned background worker.", StopReason: "end_turn"}, nil
	}
	if p.childCalls.Add(1) == 1 {
		call := protocol.ToolCall{
			ID:        "call-sub-read",
			Name:      "read_file",
			Arguments: map[string]any{"path": "README.md"},
		}
		return llm.Response{ToolCalls: []protocol.ToolCall{call}, StopReason: "tool_calls"}, nil
	}
	if emit != nil {
		emit(llm.Delta{Text: "Subagent finished."})
	}
	return llm.Response{Text: "Subagent finished.", StopReason: "end_turn"}, nil
}

func TestBackgroundSubagentPendingApprovalIdempotent(t *testing.T) {
	ws := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", cfgDir)
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("# demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"permissions":{"mode":"auto","ask":["read_file"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		Provider:       "openai",
		Model:          "mock",
		APIKey:         "test",
		ApprovalMode:   "auto",
		SandboxMode:    "off",
		InMemoryStore:  true,
		DisableMCP:     true,
		CustomProvider: &pendingTestProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	srv := NewServer(rt, "secret", false)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Create parent session and run a turn that spawns a background subagent.
	resp := doReq(http.MethodPost, "/api/v1/sessions", `{"title":"Parent Task"}`)
	var sess protocol.Session
	if err := json.UnmarshalRead(resp.Body, &sess); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp = doReq(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/prompt", `{"prompt":"delegate","wait":false}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Wait for the detached background subagent's approval to appear in GET /api/v1/pending.
	var pending PendingInteraction
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r := doReq(http.MethodGet, "/api/v1/pending", "")
		var body struct {
			Items []PendingInteraction `json:"items"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		r.Body.Close()
		if len(body.Items) > 0 {
			pending = body.Items[0]
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if pending.ID == "" {
		t.Fatal("timed out waiting for background subagent pending approval")
	}
	if pending.Kind != "approval" || pending.ParentSessionID != sess.ID || pending.SessionID == sess.ID || pending.AgentProfile == "" {
		t.Fatalf("unexpected pending item metadata: %+v", pending)
	}
	if pending.ExpiresAt.IsZero() || !pending.ExpiresAt.After(pending.CreatedAt) {
		t.Fatalf("expected valid expires_at, got %+v", pending)
	}

	// Verify it also surfaces in the parent session's /state.
	stateResp := doReq(http.MethodGet, "/api/v1/sessions/"+sess.ID+"/state", "")
	var state struct {
		PendingApprovals []protocol.Event `json:"pending_approvals"`
	}
	if err := json.UnmarshalRead(stateResp.Body, &state); err != nil {
		t.Fatal(err)
	}
	stateResp.Body.Close()
	if len(state.PendingApprovals) != 1 {
		t.Fatalf("parent state pending_approvals = %d, want 1", len(state.PendingApprovals))
	}

	// Concurrent approval from two clients: strictly one 200 and one 409.
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Go(func() {
			r := doReq(http.MethodPost, "/api/v1/approvals/"+pending.ID, `{"approved":true}`)
			codes <- r.StatusCode
			r.Body.Close()
		})
	}
	wg.Wait()
	close(codes)
	var okCount, conflictCount int
	for c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("unexpected approval status %d", c)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("concurrent approval codes: ok=%d conflict=%d, want 1 and 1", okCount, conflictCount)
	}
}

func TestGoalRecoveryAndAgentPatchAfterRestart(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ws := t.TempDir()
	dataDir := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", cfgDir)
	t.Setenv("MOTE_DATA_DIR", dataDir)

	if err := os.WriteFile(filepath.Join(ws, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "t@example.invalid"}, {"config", "user.name", "Test"}, {"add", "."}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		Provider:       "openai",
		Model:          "mock",
		APIKey:         "test",
		ApprovalMode:   "auto",
		SandboxMode:    "off",
		DisableMCP:     true,
		CustomProvider: echoProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	srv := NewServer(rt, "secret", false)
	ts := httptest.NewServer(srv.Handler())

	doReq := func(baseURL, method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, baseURL+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Create session and run a Goal to persist base_commit + max_cost_usd.
	r := doReq(ts.URL, http.MethodPost, "/api/v1/sessions", `{"title":"Goal Recovery"}`)
	var sess protocol.Session
	if err := json.UnmarshalRead(r.Body, &sess); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()

	r = doReq(ts.URL, http.MethodPost, "/api/v1/sessions/"+sess.ID+"/goal", `{"goal":"check repo","max_cycles":4,"max_cost_usd":3.5}`)
	if r.StatusCode != http.StatusAccepted {
		t.Fatalf("start goal status = %d", r.StatusCode)
	}
	r.Body.Close()

	deadline := time.Now().Add(10 * time.Second)
	var finalGoal runtime.GoalState
	for time.Now().Before(deadline) {
		gr := doReq(ts.URL, http.MethodGet, "/api/v1/sessions/"+sess.ID+"/goal", "")
		if gr.StatusCode != http.StatusOK {
			gr.Body.Close()
			t.Fatalf("GET goal status = %d, want 200", gr.StatusCode)
		}
		if err := json.UnmarshalRead(gr.Body, &finalGoal); err != nil {
			gr.Body.Close()
			t.Fatalf("decode goal status: %v", err)
		}
		gr.Body.Close()
		if finalGoal.Status == runtime.GoalCompleted {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalGoal.Status != runtime.GoalCompleted {
		t.Fatalf("goal did not complete before deadline: %+v", finalGoal)
	}

	// Seed a persisted isolated worktree subagent snapshot to verify restart patch recovery.
	childID := "sub-restarted"
	if _, err := rt.EnsureSession(t.Context(), childID, "Subagent: coder", sess.ID, "coder"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.UpdateSessionSettings(t.Context(), childID, func(settings *protocol.SessionSettings) error {
		settings.AgentIsolated = true
		settings.AgentBaseCommit = "abc1234567890"
		settings.AgentChangedFiles = []string{"app.txt"}
		settings.AgentPatch = "--- a/app.txt\n+++ b/app.txt\n@@ -1 +1 @@\n-v1\n+v2\n"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Dirty workspace and create a new commit to test GoalRecovery site-check.
	if err := os.WriteFile(filepath.Join(ws, "app.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "app.txt"}, {"commit", "-q", "-m", "advance"}} {
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "dirty.txt"), []byte("uncommitted\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate server restart on the same SQLite dataDir.
	ts.Close()
	_ = srv.Shutdown(context.Background())
	_ = rt.Close()

	rt2, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		Provider:       "openai",
		Model:          "mock",
		APIKey:         "test",
		ApprovalMode:   "auto",
		SandboxMode:    "off",
		DisableMCP:     true,
		CustomProvider: echoProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New restart: %v", err)
	}
	t.Cleanup(func() { _ = rt2.Close() })
	srv2 := NewServer(rt2, "secret", false)
	t.Cleanup(func() { _ = srv2.Shutdown(context.Background()) })
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	// 1. Verify GET /goal/recovery detects HEAD drift and dirty files after restart.
	recResp := doReq(ts2.URL, http.MethodGet, "/api/v1/sessions/"+sess.ID+"/goal/recovery", "")
	if recResp.StatusCode != http.StatusOK {
		t.Fatalf("goal/recovery status = %d", recResp.StatusCode)
	}
	var rec runtime.GoalRecoveryReport
	if err := json.UnmarshalRead(recResp.Body, &rec); err != nil {
		t.Fatal(err)
	}
	recResp.Body.Close()
	if !rec.HeadChanged || rec.CurrentHead == "" || rec.Goal.BaseCommit == "" {
		t.Fatalf("expected HeadChanged=true, got %+v", rec)
	}
	if len(rec.DirtyFiles) == 0 || rec.RemainingCostUSD <= 0 {
		t.Fatalf("expected dirty files and remaining budget, got %+v", rec)
	}

	// 2. Verify GET /agents/{childID}/patch returns persisted patch after restart.
	patchResp := doReq(ts2.URL, http.MethodGet, "/api/v1/sessions/"+sess.ID+"/agents/"+childID+"/patch", "")
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("agent patch status = %d", patchResp.StatusCode)
	}
	var wt runtime.AgentWorktreeInfo
	if err := json.UnmarshalRead(patchResp.Body, &wt); err != nil {
		t.Fatal(err)
	}
	patchResp.Body.Close()
	if !wt.Isolated || wt.WorktreeAlive || wt.CanFollowUp || !strings.Contains(wt.Patch, "+v2") {
		t.Fatalf("unexpected restarted worktree info: %+v", wt)
	}
	// 3. Verify GET /agents/{childID} report also embeds worktree metadata.
	repResp := doReq(ts2.URL, http.MethodGet, "/api/v1/sessions/"+sess.ID+"/agents/"+childID, "")
	if repResp.StatusCode != http.StatusOK {
		t.Fatalf("agent report status = %d", repResp.StatusCode)
	}
	var rep struct {
		Worktree *runtime.AgentWorktreeInfo `json:"worktree"`
	}
	if err := json.UnmarshalRead(repResp.Body, &rep); err != nil {
		t.Fatal(err)
	}
	repResp.Body.Close()
	if rep.Worktree == nil || !rep.Worktree.Isolated || !strings.Contains(rep.Worktree.Patch, "+v2") {
		t.Fatalf("agent report missing worktree patch: %+v", rep.Worktree)
	}
}
