package httpapi

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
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

type heldProvider struct{ started, release chan struct{} }

func (*heldProvider) Name() string { return "held" }
func (p *heldProvider) Stream(ctx context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	select {
	case p.started <- struct{}{}:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	select {
	case <-p.release:
		return llm.Response{Text: "ok", StopReason: "end_turn"}, nil
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
}

func queueRuntime(t *testing.T, memory bool, p llm.Provider) *runtime.Runtime {
	t.Helper()
	home := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", home)
	t.Setenv("MOTE_DATA_DIR", home)
	rt, err := runtime.New(t.Context(), runtime.Options{Workspace: filepath.Join(home, "."), DisableMCP: true, InMemoryStore: memory, CustomProvider: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close() })
	return rt
}
func queueClient(t *testing.T, s *Server) func(string, string, string, string, int) string {
	t.Helper()
	t.Cleanup(func() { s.Shutdown(context.Background()) })
	h := s.Handler()
	return func(method, path, body, key string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/sessions"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
}
func acceptedID(t *testing.T, reply string) string {
	t.Helper()
	var result struct {
		Trace protocol.TurnTrace `json:"trace"`
	}
	if err := json.Unmarshal([]byte(reply), &result); err != nil || result.Trace.TurnID == "" {
		t.Fatal(reply, err)
	}
	return result.Trace.TurnID
}
func TestPromptFIFO(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			p := &heldProvider{make(chan struct{}, 4), make(chan struct{}, 4)}
			rt := queueRuntime(t, backend == "memory", p)
			s := NewServer(rt, "secret", true)
			call := queueClient(t, s)
			call("POST", "", `{"id":"s"}`, "", 201)
			prompt := func(body, key string, status int) string { return call("POST", "/s/prompt", body, key, status) }
			check := func(id, status string) {
				t.Helper()
				r, err := s.getTurnRun(t.Context(), "s", id)
				if err != nil || string(r.Status) != status {
					t.Fatalf("%s: %+v %v, want %s", id, r, err, status)
				}
			}
			started := func(id string) {
				t.Helper()
				select {
				case <-p.started:
					check(id, "running")
				case <-time.After(4 * time.Second):
					t.Fatal("no turn", id)
				}
			}
			first := acceptedID(t, prompt(`{"prompt":"one"}`, "", 202))
			started(first)
			prompt(`{"prompt":"busy"}`, "", 409)
			prompt(`{"prompt":"bad","queue_mode":"later"}`, "", 400)
			prompt(`{"prompt":"bad","queue_mode":"enqueue","wait":true}`, "", 400)
			prompt(`{"prompt":"guidance","queue_mode":"steer"}`, "", 200)
			const secondBody = `{"prompt":"two","queue_mode":"enqueue"}`
			second := acceptedID(t, prompt(secondBody, "key", 202))
			if acceptedID(t, prompt(secondBody, "key", 202)) != second {
				t.Fatal("duplicate request")
			}
			prompt(`{"prompt":"changed","queue_mode":"enqueue"}`, "key", 409)
			drop := acceptedID(t, prompt(`{"prompt":"drop","queue_mode":"enqueue"}`, "", 202))
			last := acceptedID(t, prompt(`{"prompt":"last","queue_mode":"enqueue"}`, "", 202))
			check(second, "queued")
			call("DELETE", "/s/queue/"+drop, "", "", 200)
			check(drop, "finished")
			list := call("GET", "/s/queue", "", "", 200)
			if !strings.Contains(list, second) || strings.Contains(list, drop) || strings.Index(list, second) >= strings.Index(list, last) {
				t.Fatal(list)
			}
			// Remove steering so the provider completes in a single step.
			var queue struct {
				Steering []protocol.QueuedPrompt `json:"steering"`
			}
			if err := json.Unmarshal([]byte(list), &queue); err != nil {
				t.Fatal(err)
			}
			for _, item := range queue.Steering {
				call("DELETE", "/s/queue/"+item.ID, "", "", 200)
			}
			p.release <- struct{}{}
			started(second)
			check(first, "finished")
			check(last, "queued")
			call("POST", "/s/cancel", "", "", 200)
			started(last)
			check(second, "finished")
			p.release <- struct{}{}
		})
	}
}

func TestExplicitRetry(t *testing.T) {
	rt := queueRuntime(t, false, echoProvider{})
	ctx := t.Context()
	if _, err := rt.Engine.EnsureSession(ctx, "s", "title", "", ""); err != nil {
		t.Fatal(err)
	}
	db := rt.Store.(store.JobStore)
	old := store.Job{Run: protocol.TurnRun{SessionID: "s", TurnID: "lost", Status: "running", CreatedAt: time.Now()}, Key: digest("original"), Digest: jobRequestDigest("work", "", nil), Prompt: "work"}
	if err := db.Enqueue(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := db.Lease(ctx, old, "dead"); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", rt.Config.SessionDB)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("UPDATE turn_jobs SET lease=0 WHERE turn_id='lost'"); err != nil {
		t.Fatal(err)
	}
	s := NewServer(rt, "secret", false)
	call := queueClient(t, s)
	const retry = "/s/runs/lost/retry"
	call("POST", retry, "", "", 400)
	call("POST", retry, "", "original", 409)
	call("POST", "/s/runs/unknown/retry", "", "fresh", 404)
	id := acceptedID(t, call("POST", retry, "", "fresh", 202))
	if id == "lost" || acceptedID(t, call("POST", retry, "", "fresh", 202)) != id {
		t.Fatal("retry identity")
	}
	call("POST", "/s/runs/"+id+"/retry", "", "other", 409)
	if r, err := rt.Store.GetTurnRun(ctx, "s", "lost"); err != nil || r.Status != "interrupted" {
		t.Fatal(r, err)
	}
}

func TestWaitingTurnRecovery(t *testing.T) {
	ctx := t.Context()
	p := &heldProvider{make(chan struct{}, 2), make(chan struct{}, 2)}
	rt := queueRuntime(t, false, p)
	if _, err := rt.Engine.EnsureSession(ctx, "s", "title", "", ""); err != nil {
		t.Fatal(err)
	}
	db := rt.Store.(store.JobStore)
	for _, id := range []string{"a", "b"} {
		j := store.Job{Run: protocol.TurnRun{SessionID: "s", TurnID: id, Status: "queued", CreatedAt: time.Now()}, Prompt: id, Key: digest(id), Digest: jobRequestDigest(id, "", nil)}
		if err := db.Enqueue(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	// A TUI sharing this workspace must not consume an accepted Web job.
	if _, ok, err := rt.PopFollowUp(ctx, "s"); ok || err != nil {
		t.Fatal(ok, err)
	}
	s := NewServer(rt, "secret", false)
	call := queueClient(t, s)
	select {
	case <-p.started:
	case <-time.After(3 * time.Second):
		t.Fatal("stranded queue")
	}
	if r, err := s.getTurnRun(ctx, "s", "a"); err != nil || r.Status != "running" {
		t.Fatal(r, err)
	}
	if id := acceptedID(t, call("POST", "/s/prompt", `{"prompt":"b","queue_mode":"enqueue"}`, "b", 202)); id != "b" {
		t.Fatal(id)
	}
	call("POST", "/s/queue/clear", "", "", 200)
	if r, err := s.getTurnRun(ctx, "s", "b"); err != nil || r.StopReason != "cancelled" {
		t.Fatal(r, err)
	}
}

func TestConcurrentEnqueueKey(t *testing.T) {
	p := &heldProvider{make(chan struct{}, 1), make(chan struct{}, 1)}
	rt := queueRuntime(t, false, p)
	s := NewServer(rt, "secret", false)
	call := queueClient(t, s)
	call("POST", "", `{"id":"s"}`, "", 201)
	call("POST", "/s/prompt", `{"prompt":"one"}`, "", 202)
	const n = 12
	ids := make(chan string, n)
	for range n {
		go func() {
			tr, status, err := s.startTurn(t.Context(), store.Job{Run: protocol.TurnRun{SessionID: "s"}, Prompt: "two", Key: "one-key", AllowQueue: true}, false)
			if status != 202 || err != nil {
				t.Errorf("%d %v", status, err)
			}
			ids <- tr.TurnID
		}()
	}
	id := <-ids
	for range n - 1 {
		if other := <-ids; other != id {
			t.Errorf("got %q and %q", id, other)
		}
	}
	_, items, err := rt.ListQueue(t.Context(), "s")
	if err != nil || len(items) != 1 || items[0].ID != id {
		t.Fatal(items, err)
	}
}

func TestWebQueueReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := &heldProvider{make(chan struct{}, 1), make(chan struct{}, 1)}
	rt := queueRuntime(t, false, p)
	s := NewServer(rt, "secret", true)
	call := queueClient(t, s)
	call("POST", "", `{"id":"s"}`, "", 201)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/sessions/s/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer secret"}}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	read := func(c *websocket.Conn, kind string) string {
		t.Helper()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var frame struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(data, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.Type == kind {
				return string(data)
			}
		}
	}
	c := dial()
	defer c.CloseNow()
	read(c, "session_state")
	for _, text := range []string{"first", "second"} {
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"prompt","queue_mode":"enqueue","prompt":"`+text+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if update := read(c, "queue_update"); !strings.Contains(update, `"text":"second"`) {
		t.Fatal(update)
	}
	c.CloseNow()
	c = dial()
	defer c.CloseNow()
	if state := read(c, "session_state"); !strings.Contains(state, `"text":"second"`) {
		t.Fatal(state)
	}
	select {
	case <-p.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "mote_queue_depth 1\n") || !strings.Contains(w.Body.String(), "mote_active_turns 1\n") {
		t.Fatal(w.Body)
	}
	p.release <- struct{}{}
	if update := read(c, "queue_update"); !strings.Contains(update, `"promoted_id":"`) {
		t.Fatal(update)
	}
	if start := read(c, "turn_start"); !strings.Contains(start, `"user_message_id":"`) {
		t.Fatal(start)
	}
	p.release <- struct{}{}
	read(c, "done")
}
