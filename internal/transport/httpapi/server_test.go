package httpapi

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

type echoProvider struct{}

func (echoProvider) Name() string { return "mock" }
func (echoProvider) Stream(_ context.Context, _ llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	if onDelta != nil {
		onDelta(llm.Delta{Text: "hello from httpapi"})
	}
	return llm.Response{Text: "hello from httpapi", StopReason: "end_turn"}, nil
}

func TestHTTPAPISessionPromptWebUIAndAuth(t *testing.T) {
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      t.TempDir(),
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: echoProvider{},
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer rt.Close()

	srv := NewServer(rt, "secret-token", true)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	snippet := func(b []byte) string {
		const maxLen = 256
		if len(b) > maxLen {
			return string(b[:maxLen]) + "...(truncated)"
		}
		return string(b)
	}

	// 1. Embedded Web Terminal UI serves HTML at /.
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("GET / read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "MOTE // WEB TERMINAL") {
		t.Fatalf("GET / unexpected response: status=%d body=%q", resp.StatusCode, snippet(body))
	}

	// 2. Unauthorized API request rejected.
	resp, err = http.Get(ts.URL + "/api/v1/doctor")
	if err != nil {
		t.Fatalf("GET /api/v1/doctor: %v", err)
	}
	unauthBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("GET /api/v1/doctor read body: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/doctor expected 401 without token, got status=%d body=%q", resp.StatusCode, snippet(unauthBody))
	}

	// 3. Create session & run synchronous prompt with Bearer token.
	doJSON := func(method, path string, payload any) (*http.Response, []byte) {
		var r io.Reader
		if payload != nil {
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("%s %s marshal payload: %v", method, path, err)
			}
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, r)
		if err != nil {
			t.Fatalf("%s %s new request: %v", method, path, err)
		}
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("Content-Type", "application/json")
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		out, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("%s %s read body: %v", method, path, err)
		}
		return res, out
	}

	res, out := doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "biz-agent"})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/sessions failed: status=%d body=%q", res.StatusCode, snippet(out))
	}
	var sess map[string]any
	if err := json.Unmarshal(out, &sess); err != nil {
		t.Fatalf("POST /api/v1/sessions decode JSON: %v (body=%q)", err, snippet(out))
	}
	sid, ok := sess["id"].(string)
	if !ok || strings.TrimSpace(sid) == "" {
		t.Fatalf("POST /api/v1/sessions missing string id in response: %q", snippet(out))
	}

	promptPath := "/api/v1/sessions/" + sid + "/prompt"
	res, out = doJSON(http.MethodPost, promptPath, map[string]any{
		"prompt": "hello",
		"wait":   true,
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST %s failed: status=%d body=%q", promptPath, res.StatusCode, snippet(out))
	}
	var promptResp struct {
		SessionID string             `json:"session_id"`
		Trace     protocol.TurnTrace `json:"trace"`
	}
	if err := json.Unmarshal(out, &promptResp); err != nil {
		t.Fatalf("POST %s decode response: %v (body=%q)", promptPath, err, snippet(out))
	}
	if promptResp.SessionID != sid || promptResp.Trace.SessionID != sid {
		t.Fatalf("POST %s session_id mismatch: top=%q trace=%q want=%q", promptPath, promptResp.SessionID, promptResp.Trace.SessionID, sid)
	}
	if promptResp.Trace.StopReason != "end_turn" {
		t.Fatalf("POST %s trace.StopReason = %q, want %q (error=%q)", promptPath, promptResp.Trace.StopReason, "end_turn", promptResp.Trace.Error)
	}
	if promptResp.Trace.Error != "" {
		t.Fatalf("POST %s unexpected trace.Error = %q", promptPath, promptResp.Trace.Error)
	}
	if promptResp.Trace.Steps != 1 {
		t.Fatalf("POST %s trace.Steps = %d, want 1", promptPath, promptResp.Trace.Steps)
	}

	// 4. Invalid permission mode rejected with 400 and preserves previous mode.
	res, out = doJSON(http.MethodPost, "/api/v1/mode", map[string]any{"mode": "bogus-mode"})
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/mode invalid expected 400, got %d body=%q", res.StatusCode, snippet(out))
	}
	if rt.Policy.Mode() != "yolo" {
		t.Fatalf("policy mode changed on invalid SetMode: got %q, want yolo", rt.Policy.Mode())
	}
}

func TestSessionBrokerSlowConsumerRecoveryAndWatermark(t *testing.T) {
	// 1. Slow consumer is explicitly disconnected (channel closed) and can recover terminal EventDone from lastSeq.
	b := newSessionBroker()
	b.SetLimits(16, 2)

	ch, _, resync, initial, unsub := b.subscribe(0)
	defer unsub()
	if resync {
		t.Fatalf("unexpected resync on initial subscribe")
	}

	b.publish(protocol.Event{Seq: 1, Type: protocol.EventTextDelta})
	b.publish(protocol.Event{Seq: 2, Type: protocol.EventTextDelta})
	b.publish(protocol.Event{Seq: 3, Type: protocol.EventTextDelta}) // overflows queue size 2 -> closes ch
	b.publish(protocol.Event{Seq: 4, Type: protocol.EventDone})

	var lastReceived int64
	closed := false
	for range 10 {
		ev, ok := <-ch
		if !ok {
			closed = true
			break
		}
		lastReceived = ev.Seq
	}
	if !closed {
		t.Fatalf("expected slow subscriber channel to be closed on overflow")
	}
	if lastReceived != initial.LastSeq+2 {
		t.Fatalf("expected two received events before disconnect, got %d", lastReceived-initial.LastSeq)
	}

	// Reconnect from lastReceived=2 and recover events 3 and 4 (done) without resync.
	_, replay, resync, _, unsub2 := b.subscribe(lastReceived)
	defer unsub2()
	if resync {
		t.Fatalf("expected no resync when cursor is still within ring")
	}
	if len(replay) != 2 || replay[0].Seq != lastReceived+1 || replay[1].Seq != lastReceived+2 || replay[1].Type != protocol.EventDone {
		t.Fatalf("unexpected replay after reconnect: %+v", replay)
	}

	// 2. Interleaved global sequence numbers across two sessions must NOT trigger spurious resync.
	ba := newSessionBroker()
	ba.SetLimits(4, 0)
	ba.publish(protocol.Event{Seq: 10, SessionID: "A", Type: protocol.EventTextDelta})
	cursor := ba.state().LastSeq
	// Suppose session B consumed seqs 11..99 globally.
	ba.publish(protocol.Event{Seq: 100, SessionID: "A", Type: protocol.EventDone})
	_, replayA, resyncA, _, unsubA := ba.subscribe(cursor)
	defer unsubA()
	if resyncA {
		t.Fatalf("interleaved global sequence gap caused spurious resync")
	}
	if len(replayA) != 1 || replayA[0].Seq != cursor+1 {
		t.Fatalf("expected next local sequence replayed, got %+v", replayA)
	}

	// 3. Truly evicted cursor triggers resync.
	ba.publish(protocol.Event{Seq: 101, SessionID: "A"})
	ba.publish(protocol.Event{Seq: 102, SessionID: "A"})
	ba.publish(protocol.Event{Seq: 103, SessionID: "A"})
	ba.publish(protocol.Event{Seq: 104, SessionID: "A"}) // evicts 10 and 100 (evictedSeq=100)
	_, _, resyncExpired, _, unsubExp := ba.subscribe(cursor)
	defer unsubExp()
	if !resyncExpired {
		t.Fatalf("expected resync=true for evicted cursor 10 (evictedSeq=%d)", ba.EvictedSeq())
	}
}

type interactiveProvider struct{}

func (interactiveProvider) Name() string { return "interactive" }

func (interactiveProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	var toolResults int
	for _, msg := range req.Messages {
		if msg.Role == protocol.RoleTool {
			if msg.ToolRes == nil || msg.ToolRes.IsError {
				return llm.Response{}, fmt.Errorf("invalid tool result: %+v", msg.ToolRes)
			}
			toolResults++
		}
	}
	switch toolResults {
	case 0:
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "ask", Name: "ask_question", Arguments: map[string]any{"question": "Which file?", "options": []any{"report"}}}}}, nil
	case 1:
		return llm.Response{ToolCalls: []protocol.ToolCall{{ID: "write", Name: "write_file", Arguments: map[string]any{"path": ".env", "content": "report"}}}}, nil
	default:
		return llm.Response{Text: "Finished", StopReason: "end_turn"}, nil
	}
}

func TestWebSocketResumeAndPendingInteractions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rt, err := runtime.New(ctx, runtime.Options{
		Workspace: t.TempDir(), InMemoryStore: true, ApprovalMode: "auto", DisableMCP: true, CustomProvider: interactiveProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close() })
	for _, sid := range []string{"main", "other", "shutdown"} {
		if _, err := rt.EnsureSession(ctx, sid, sid, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	api := NewServer(rt, "test-token", true)
	ts := httptest.NewServer(api.Handler())
	t.Cleanup(ts.Close)
	base := "ws" + strings.TrimPrefix(ts.URL, "http")
	open := func(sid, origin string, seq int64) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, base+fmt.Sprintf("/api/v1/sessions/%s/ws?last_seq=%d", sid, seq), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer test-token"}, "Origin": {origin}},
		})
	}
	if conn, res, err := open("main", "https://unrelated.invalid", 0); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		if conn != nil {
			conn.CloseNow()
		}
		t.Fatalf("cross-origin dial response = %v, error = %v", res, err)
	}
	dial := func(sid string, seq int64) *websocket.Conn {
		conn, _, err := open(sid, ts.URL, seq)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
	read := func(conn *websocket.Conn, eventType protocol.EventType) protocol.Event {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %s: %v", eventType, err)
			}
			var ev protocol.Event
			if err := json.Unmarshal(data, &ev); err != nil {
				t.Fatalf("decode WebSocket event: %v, body %q", err, data)
			}
			if ev.Type == eventType {
				return ev
			}
		}
	}
	write := func(conn *websocket.Conn, message string) {
		if err := conn.Write(ctx, websocket.MessageText, []byte(message)); err != nil {
			t.Fatal(err)
		}
	}
	getState := func(sid string) sessionState {
		var state sessionState
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/sessions/"+sid+"/state", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-token")
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET state: status %d", res.StatusCode)
		}
		if err := json.UnmarshalRead(res.Body, &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	grantReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/sessions/main/ws-ticket", nil)
	if err != nil {
		t.Fatal(err)
	}
	grantReq.Header.Set("Authorization", "Bearer test-token")
	grantRes, err := ts.Client().Do(grantReq)
	if err != nil {
		t.Fatal(err)
	}
	defer grantRes.Body.Close()
	var grant struct {
		Ticket string `json:"ticket"`
	}
	if err := json.UnmarshalRead(grantRes.Body, &grant); err != nil || grantRes.StatusCode != http.StatusOK || grant.Ticket == "" {
		t.Fatalf("issue WebSocket ticket: %d, %+v, %v", grantRes.StatusCode, grant, err)
	}
	dialTicket := func(sid string) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, base+"/api/v1/sessions/"+sid+"/ws?ticket="+grant.Ticket, nil)
	}
	assertTicketDenied := func(sid string) {
		c, res, err := dialTicket(sid)
		if c != nil {
			c.CloseNow()
		}
		if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected ticket rejection for %s: %v, %v", sid, res, err)
		}
	}
	assertTicketDenied("other")
	authorized, _, err := dialTicket("main")
	if err != nil {
		t.Fatalf("dial with session ticket: %v", err)
	}
	read(authorized, "session_state")
	authorized.CloseNow()
	assertTicketDenied("main")

	conn := dial("main", 0)
	read(conn, "session_state")
	// WS steering uses the same validation as other Runtime clients.
	write(conn, `{"type":"steer","instruction":"   "}`)
	read(conn, "command_error")
	if len(getState("main").Steering) != 0 {
		t.Fatal("blank steer was queued")
	}
	promptReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/sessions/main/prompt", strings.NewReader(`{"prompt":"make a report"}`))
	if err != nil {
		t.Fatal(err)
	}
	promptReq.Header.Set("Authorization", "Bearer test-token")
	promptRes, err := ts.Client().Do(promptReq)
	if err != nil {
		t.Fatal(err)
	}
	defer promptRes.Body.Close()
	var accepted struct {
		Trace protocol.TurnTrace `json:"trace"`
	}
	if err := json.UnmarshalRead(promptRes.Body, &accepted); err != nil || promptRes.StatusCode != http.StatusAccepted || accepted.Trace.TurnID == "" {
		t.Fatalf("start async turn: %d, %+v, %v", promptRes.StatusCode, accepted, err)
	}
	ask := read(conn, protocol.EventAskRequired)
	if ask.TurnID != accepted.Trace.TurnID || ask.Seq <= 0 || ask.Payload["question"] != "Which file?" {
		t.Fatalf("invalid ask event: %+v", ask)
	}
	conn.CloseNow()
	state := getState("main")
	if !state.Busy || state.ActiveTurnID != accepted.Trace.TurnID || len(state.PendingAsks) != 1 || state.PendingAsks[0].ID != ask.ID ||
		state.LatestRun == nil || state.LatestRun.Status != protocol.TurnRunRunning {
		t.Fatalf("expected pending question after disconnect: %+v", state)
	}
	if state := getState("other"); len(state.PendingAsks) != 0 || len(state.PendingApprovals) != 0 {
		t.Fatalf("unexpected interaction from another session: %+v", state)
	}
	conn = dial("main", ask.Seq-1)
	if replay := read(conn, protocol.EventAskRequired); replay.ID != ask.ID || replay.Seq != ask.Seq {
		t.Fatalf("incorrect replay: %+v, want %+v", replay, ask)
	}
	read(conn, "session_state")
	write(conn, fmt.Sprintf(`{"type":"ask","ask_id":%q,"answer":"report"}`, ask.Payload["ask_id"]))
	read(conn, "ask_resolved")
	approval := read(conn, protocol.EventApprovalRequired)
	conn.CloseNow()
	state = getState("main")
	if !state.Busy || len(state.PendingApprovals) != 1 || state.PendingApprovals[0].ID != approval.ID || len(state.PendingAsks) != 0 {
		t.Fatalf("expected only the pending approval: %+v", state)
	}
	other := dial("other", 0)
	read(other, "session_state")
	write(other, fmt.Sprintf(`{"type":"approval","approval_id":%q,"approved":false}`, approval.Payload["approval_id"]))
	read(other, "command_error")
	write(other, `{"type":"prompt","prompt":"this interaction synchronizes the command order"}`)
	read(other, protocol.EventAskRequired)
	write(other, `{"type":"cancel"}`)
	read(other, protocol.EventDone)

	conn = dial("main", approval.Seq)
	read(conn, "session_state")
	write(conn, fmt.Sprintf(`{"type":"approval","approval_id":%q,"approved":true}`, approval.Payload["approval_id"]))
	resolved := read(conn, protocol.EventApprovalResolved)
	if resolved.Payload["approved"] != true {
		t.Fatalf("expected approval only from the owning session: %+v", resolved)
	}
	done := read(conn, protocol.EventDone)
	state = getState("main")
	if done.Payload["stop_reason"] != "end_turn" || done.TurnID != accepted.Trace.TurnID || state.Busy || state.LastTurn == nil || state.LastTurn.TurnID != done.TurnID {
		t.Fatalf("unexpected terminal state: %+v", done)
	}
	if state.LatestRun == nil || state.LatestRun.Status != protocol.TurnRunFinished || state.LatestRun.StopReason != "end_turn" || done.Payload["run_persisted"] != true {
		t.Fatalf("unexpected persisted run: %+v", state.LatestRun)
	}
	data, err := os.ReadFile(filepath.Join(rt.Config.Workspace, ".env"))
	if err != nil || string(data) != "report" {
		t.Fatalf("approved report: %q, %v", data, err)
	}
	traces, err := rt.Store.ListTraces(ctx, "main", 1)
	if err != nil || len(traces) != 1 || traces[0].TurnID != done.TurnID || len(traces[0].Tools) != 2 || traces[0].Tools[1].ToolName != "write_file" || traces[0].Tools[1].Status != "ok" {
		t.Fatalf("unexpected tool trace: %+v, %v", traces, err)
	}
	stale := dial("main", 1)
	read(stale, "resync_required")
	read(stale, "session_state")

	shutdownConn := dial("shutdown", 0)
	read(shutdownConn, "session_state")
	write(shutdownConn, `{"type":"prompt","prompt":"wait for operator"}`)
	read(shutdownConn, protocol.EventAskRequired)
	if err := api.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	state = getState("shutdown")
	if state.Busy || state.LatestRun == nil || state.LatestRun.Status != protocol.TurnRunFinished || state.LatestRun.StopReason != "cancelled" {
		t.Fatalf("shutdown did not record cancellation: %+v", state)
	}
}

func TestTurnRunAfterReopeningSQLite(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "runtime.db")
	db, err := store.NewSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Now().UTC()
	for _, id := range []string{"session", "another"} {
		if err := db.CreateSession(ctx, protocol.Session{ID: id, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	for _, run := range []protocol.TurnRun{
		{TurnID: "completed", SessionID: "session", Status: protocol.TurnRunFinished, StopReason: "end_turn", CreatedAt: now, FinishedAt: now.Add(time.Second)},
		{TurnID: "in-flight", SessionID: "session", Status: protocol.TurnRunRunning, CreatedAt: now.Add(time.Minute)},
	} {
		if err := db.SaveTurnRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.NewSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	h := NewServer(&runtime.Runtime{Store: reopened}, "", false).Handler()
	for _, tc := range []struct {
		sid, id string
		status  protocol.RunStatus
		code    int
	}{
		{"session", "completed", protocol.TurnRunFinished, http.StatusOK},
		{"session", "in-flight", protocol.TurnRunInterrupted, http.StatusOK},
		{"another", "in-flight", "", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sessions/"+tc.sid+"/runs/"+tc.id, nil))
		if w.Code != tc.code {
			t.Fatalf("GET %s/%s: %d, want %d, body %q", tc.sid, tc.id, w.Code, tc.code, w.Body.String())
		}
		if tc.code == http.StatusOK {
			var run protocol.TurnRun
			if err := json.UnmarshalRead(w.Body, &run); err != nil || run.Status != tc.status || run.TurnID != tc.id {
				t.Fatalf("GET %s/%s: got %+v, want %q, err %v", tc.sid, tc.id, run, tc.status, err)
			}
		}
	}
}

func TestHTTPBoundaries(t *testing.T) {
	rt, err := runtime.New(t.Context(), runtime.Options{Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true, CustomProvider: echoProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	srv := NewServer(rt, "", false)
	defer srv.Shutdown(t.Context())
	h := srv.Handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(body))
		req.Header.Set("Idempotency-Key", "key")
		h.ServeHTTP(w, req)
		return w
	}
	if got := request("POST", "sessions", `{"title":"`+strings.Repeat("a", 4<<20)+`"}`).Code; got != 413 {
		t.Error("body", got)
	}
	ch := make(chan protocol.AskResponse)
	expired := make(chan struct{})
	close(expired)
	srv.asks["busy"] = pendingReply[protocol.AskResponse]{sessionID: "s", ch: ch, done: expired}
	if got := request("POST", "asks/busy", `{"answer":"test"}`).Code; got != 409 {
		t.Error("duplicate reply", got)
	}
	for range 2 {
		w := request("POST", "sessions/s/prompt", `{"prompt":"one","wait":true}`)
		if w.Code != 200 {
			t.Error(w.Code, w.Body.String())
		}
	}
	if traces, _ := rt.Store.ListTraces(t.Context(), "s", 10); len(traces) != 1 {
		t.Error("duplicate turns", len(traces))
	}
	b := srv.brokerFor("s")
	cursor := b.state().LastSeq
	for range 520 {
		b.publish(protocol.Event{SessionID: "s", Type: protocol.EventNotice})
	}
	reopened := NewServer(rt, "", false)
	defer reopened.Shutdown(t.Context())
	_, replay, resync, _, unsub := reopened.brokerFor("s").subscribe(cursor)
	unsub()
	if resync || len(replay) != 520 {
		t.Error("replay", len(replay), resync)
	}
	if w := request("DELETE", "sessions/s", ""); w.Code != 204 {
		t.Error("delete", w.Code)
	}
}

func TestSQLiteJobRecoveryAndReplay(t *testing.T) {
	ctx := t.Context()
	ws := t.TempDir()
	path := filepath.Join(ws, "jobs.db")
	open := func() *store.SQLiteStore {
		db, err := store.NewWorkspaceSQLite(path, ws)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	now := time.Now().UTC()
	if err := db.CreateSession(ctx, protocol.Session{ID: "s", Workspace: ws, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	job := store.Job{Run: protocol.TurnRun{SessionID: "s", TurnID: "t", Status: "running", CreatedAt: now}, Prompt: "test", Key: "key", Digest: "digest"}
	if err := db.QueueSteer(ctx, "s", "steer", "next"); err != nil {
		t.Fatal(err)
	}
	if err := db.Enqueue(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	pending, err := db.PendingSteers(ctx, "s")
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	if err := db.AppendMessage(ctx, protocol.Message{ID: pending[0].ID, Role: protocol.RoleUser, Kind: "steer", SessionID: "s", Content: pending[0].Content, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.PendingSteers(ctx, "s"); err != nil || len(pending) != 0 {
		t.Fatal(pending, err)
	}
	jobs, err := db.RecoverJobs(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].Prompt != "test" {
		t.Fatal(jobs, err)
	}
	if err := db.Lease(ctx, job, "worker"); err != nil {
		t.Fatal(err)
	}
	if err := db.Lease(ctx, job, "other"); err == nil {
		t.Fatal("double lease")
	}
	job.Run.Status = "finished"
	job.Run.FinishedAt = now
	if err := db.FinishJob(ctx, job.Run, "worker"); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(&runtime.Runtime{Store: db}, "", false)
	b := srv.brokerFor("s")
	cursor := b.state().LastSeq
	b.publish(protocol.Event{SessionID: "s", TurnID: "t", Type: protocol.EventDone})
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	if turn, _, err := db.LookupKey(ctx, "s", "key"); err != nil || turn != "t" {
		t.Fatal(turn, err)
	}
	next := NewServer(&runtime.Runtime{Store: db}, "", false)
	defer next.Shutdown(ctx)
	_, events, resync, _, stop := next.brokerFor("s").subscribe(cursor)
	defer stop()
	if resync || len(events) != 1 || events[0].Type != protocol.EventDone {
		t.Fatal(events, resync)
	}
}

func TestWorkerResumesOnlyUnclaimedJob(t *testing.T) {
	ctx := t.Context()
	ws := t.TempDir()
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	open := func() *runtime.Runtime {
		rt, err := runtime.New(ctx, runtime.Options{Workspace: ws, DisableMCP: true, CustomProvider: echoProvider{}})
		if err != nil {
			t.Fatal(err)
		}
		return rt
	}
	first := open()
	if _, err := first.EnsureSession(ctx, "s", "test", "", ""); err != nil {
		t.Fatal(err)
	}
	job := store.Job{Run: protocol.TurnRun{SessionID: "s", TurnID: "queued", Status: protocol.TurnRunRunning, CreatedAt: time.Now().UTC()}, Prompt: "test", Key: digest("retry"), Digest: jobRequestDigest("test", "", nil)}
	if err := first.Store.(store.JobStore).Enqueue(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	rt := open()
	defer rt.Close()
	server := NewServer(rt, "", false)
	defer server.Shutdown(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		run, err := server.getTurnRun(ctx, "s", "queued")
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == "finished" {
			if run.StopReason != "end_turn" {
				t.Fatal(run)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(run)
		}
		time.Sleep(10 * time.Millisecond)
	}
	req := httptest.NewRequest("POST", "/api/v1/sessions/s/prompt", strings.NewReader(`{"prompt":"test","wait":true}`))
	req.Header.Set("Idempotency-Key", "retry")
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"turn_id":"queued"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	traces, err := rt.Store.ListTraces(ctx, "s", 10)
	if err != nil || len(traces) != 1 {
		t.Fatal(traces, err)
	}
}

func TestSessionSettingsSnapshotAndLimits(t *testing.T) {
	rt, err := runtime.New(t.Context(), runtime.Options{Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true, CustomProvider: echoProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	for _, id := range []string{"a", "b"} {
		if _, err := rt.EnsureSession(t.Context(), id, id, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	srv := NewServer(rt, "", false)
	defer srv.Shutdown(t.Context())
	h := srv.Handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(body)))
		return w
	}
	if w := call("POST", "mode", `{"session_id":"a","mode":"plan"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if rt.Policy.SessionMode("b") == "plan" || rt.Policy.SessionMode("a") != "plan" {
		t.Fatal("global mode leak")
	}
	broker := srv.brokerFor("a")
	broker.publish(protocol.Event{SessionID: "a", Type: protocol.EventTextDelta, Payload: map[string]any{"text": "first"}})
	var snap struct {
		LastSeq int64  `json:"last_seq"`
		Draft   string `json:"draft"`
	}
	if err := json.Unmarshal(call("GET", "sessions/a/messages", "").Body.Bytes(), &snap); err != nil || snap.Draft != "first" {
		t.Fatal(err, snap)
	}
	broker.publish(protocol.Event{SessionID: "a", Type: protocol.EventTextDelta, Payload: map[string]any{"text": "second"}})
	_, events, resync, _, stop := broker.subscribe(snap.LastSeq)
	defer stop()
	if resync || len(events) != 1 || events[0].Payload["text"] != "second" {
		t.Fatal(events, resync)
	}
	srv.rate = rateBudget{start: time.Now(), heavy: 12}
	if w := call("POST", "sessions/b/prompt", "{}"); w.Code != 429 {
		t.Error(w.Code)
	}
}

func TestLoopbackCSRFAndDNSRebinding(t *testing.T) {
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      t.TempDir(),
		InMemoryStore:  true,
		ApprovalMode:   "auto",
		DisableMCP:     true,
		CustomProvider: echoProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	srv := NewServer(rt, "", true)
	defer srv.Shutdown(t.Context())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	send := func(method, path string, headers map[string]string, body string) int {
		req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			if strings.EqualFold(k, "Host") {
				req.Host = v
			} else {
				req.Header.Set(k, v)
			}
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// DNS rebinding Host header is rejected on both GET and POST.
	if code := send(http.MethodGet, "/api/v1/sessions", map[string]string{"Host": "rebind.attacker.tld"}, ""); code != http.StatusForbidden {
		t.Fatalf("DNS rebinding GET = %d, want 403", code)
	}
	if code := send(http.MethodPost, "/api/v1/sessions", map[string]string{"Host": "rebind.attacker.tld", "Content-Type": "application/json"}, `{"title":"x"}`); code != http.StatusForbidden {
		t.Fatalf("DNS rebinding POST = %d, want 403", code)
	}

	// Browser cross-origin headers (Origin / Sec-Fetch-Site) are rejected.
	if code := send(http.MethodPost, "/api/v1/sessions", map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"}, `{"title":"x"}`); code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", code)
	}
	if code := send(http.MethodPost, "/api/v1/sessions", map[string]string{"Origin": "null", "Content-Type": "application/json"}, `{"title":"x"}`); code != http.StatusForbidden {
		t.Fatalf("null-origin POST = %d, want 403", code)
	}
	if code := send(http.MethodGet, "/api/v1/sessions", map[string]string{"Sec-Fetch-Site": "cross-site"}, ""); code != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site cross-site GET = %d, want 403", code)
	}

	// Preflight-free simple form Content-Type is rejected with 415.
	if code := send(http.MethodPost, "/api/v1/sessions", map[string]string{"Content-Type": "text/plain"}, `{"title":"x"}`); code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain POST = %d, want 415", code)
	}
	if code := send(http.MethodPost, "/api/v1/sessions", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, `title=x`); code != http.StatusUnsupportedMediaType {
		t.Fatalf("form POST = %d, want 415", code)
	}

	// Legitimate same-origin loopback JSON request succeeds.
	if code := send(http.MethodPost, "/api/v1/sessions", map[string]string{"Origin": ts.URL, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json"}, `{"title":"ok"}`); code != http.StatusCreated {
		t.Fatalf("same-origin loopback POST = %d, want 201", code)
	}
}
