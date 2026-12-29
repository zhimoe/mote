package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeArtifact struct {
	meta workerArtifact
	data []byte
}

type fakeWorker struct {
	rawState        string
	mu              sync.Mutex
	token           string
	sessions        map[string]bool
	prompts         []string
	artifacts       map[string][]*fakeArtifact
	pendingApproval string
	pendingAsk      string
	approvals       []string
	asks            []string
	lastEventHeader string
	srv             *httptest.Server
}

func newFakeWorker(token string) *fakeWorker {
	fw := &fakeWorker{token: token, sessions: map[string]bool{}, artifacts: map[string][]*fakeArtifact{}}
	mux := http.NewServeMux()
	fw.srv = httptest.NewServer(mux)
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	api := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+fw.token {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			h(w, r)
		})
	}
	api("POST /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		}
		data, _ := io.ReadAll(r.Body)
		_ = unmarshalJSON(data, &body)
		id := body.ID
		if id == "" {
			id = newID()
		}
		fw.mu.Lock()
		if fw.sessions[id] && r.Header.Get("If-None-Match") == "*" {
			fw.mu.Unlock()
			w.WriteHeader(409)
			return
		}
		w.Header().Set("Mote-Session-Created", "true")
		fw.sessions[id] = true
		fw.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]any{"id": id, "title": body.Title})
	})
	api("DELETE /api/v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		fw.mu.Lock()
		delete(fw.sessions, r.PathValue("id"))
		delete(fw.artifacts, r.PathValue("id"))
		fw.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	api("POST /api/v1/sessions/{id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Prompt string `json:"prompt"`
		}
		data, _ := io.ReadAll(r.Body)
		_ = unmarshalJSON(data, &body)
		fw.mu.Lock()
		fw.prompts = append(fw.prompts, body.Prompt)
		fw.mu.Unlock()
		switch body.Prompt {
		case "fail":
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "boom"})
		case "conflict":
			writeJSON(w, http.StatusConflict, map[string]any{"error": "busy"})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"session_id": r.PathValue("id"), "trace": map[string]any{"turn_id": "turn-1", "stop_reason": "end_turn"}})
		}
	})
	api("GET /api/v1/sessions/{id}/state", func(w http.ResponseWriter, r *http.Request) {
		fw.mu.Lock()
		approval, ask := fw.pendingApproval, fw.pendingAsk
		raw := fw.rawState
		fw.mu.Unlock()
		if raw != "" {
			fmt.Fprint(w, raw)
			return
		}
		pendingApprovals := []any{}
		pendingAsks := []any{}
		if approval != "" {
			pendingApprovals = append(pendingApprovals, map[string]any{"type": "approval_required", "payload": map[string]any{"approval_id": approval}})
		}
		if ask != "" {
			pendingAsks = append(pendingAsks, map[string]any{"type": "ask_required", "payload": map[string]any{"ask_id": ask}})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"session_id": r.PathValue("id"), "busy": true, "last_seq": 2,
			"pending_approvals": pendingApprovals, "pending_asks": pendingAsks,
		})
	})
	api("GET /api/v1/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		fw.mu.Lock()
		fw.lastEventHeader = r.Header.Get("Last-Event-ID")
		approval, ask := fw.pendingApproval, fw.pendingAsk
		fw.mu.Unlock()
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, ": ping\n\n")
		if approval != "" {
			payload, _ := marshalJSON(map[string]any{"seq": 1, "type": "approval_required", "session_id": r.PathValue("id"), "payload": map[string]any{"approval_id": approval}})
			fmt.Fprintf(w, "id: 1\nevent: approval_required\ndata: %s\n\n", payload)
		}
		if ask != "" {
			payload, _ := marshalJSON(map[string]any{"seq": 2, "type": "ask_required", "session_id": r.PathValue("id"), "payload": map[string]any{"ask_id": ask}})
			fmt.Fprintf(w, "id: 2\nevent: ask_required\ndata: %s\n\n", payload)
		}
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	})
	api("POST /api/v1/approvals/{id}", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		fw.mu.Lock()
		ok := fw.pendingApproval == r.PathValue("id")
		if ok {
			fw.approvals = append(fw.approvals, string(data))
		}
		fw.mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "interaction no longer pending"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	api("POST /api/v1/asks/{id}", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		fw.mu.Lock()
		ok := fw.pendingAsk == r.PathValue("id")
		if ok {
			fw.asks = append(fw.asks, string(data))
		}
		fw.mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "interaction no longer pending"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	api("POST /api/v1/sessions/{id}/uploads", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		name := r.URL.Query().Get("name")
		id := "wa-" + newID()
		uploadDir := "mote-upload-" + newID()
		art := workerArtifact{ID: id, Name: name, Path: uploadDir + "/" + name, Kind: "input", Size: len(data), SHA256: hashBytes(data), CreatedAt: time.Now().UTC()}
		fw.mu.Lock()
		fw.artifacts[r.PathValue("id")] = append(fw.artifacts[r.PathValue("id")], &fakeArtifact{meta: art, data: data})
		fw.mu.Unlock()
		writeJSON(w, http.StatusCreated, art)
	})
	api("GET /api/v1/sessions/{id}/artifacts", func(w http.ResponseWriter, r *http.Request) {
		fw.mu.Lock()
		list := fw.artifacts[r.PathValue("id")]
		out := make([]workerArtifact, 0, len(list))
		for _, a := range list {
			out = append(out, a.meta)
		}
		fw.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"artifacts": out})
	})
	api("GET /api/v1/sessions/{id}/artifacts/{aid}", func(w http.ResponseWriter, r *http.Request) {
		fw.mu.Lock()
		list := fw.artifacts[r.PathValue("id")]
		var found *fakeArtifact
		for _, a := range list {
			if a.meta.ID == r.PathValue("aid") {
				found = a
				break
			}
		}
		fw.mu.Unlock()
		if found == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(found.data)
	})
	api("GET /api/v1/sessions/{id}/messages", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"messages": []any{map[string]string{"role": "user", "content": "fixture"}}})
	})
	return fw
}
func (w *fakeWorker) close() { w.srv.Close() }
func (w *fakeWorker) addArtifact(sid, name, kind string, data []byte) workerArtifact {
	art := workerArtifact{ID: "wa-out-" + newID(), Name: name, Path: "out/" + name, Kind: kind, Size: len(data), SHA256: hashBytes(data), CreatedAt: time.Now().UTC()}
	w.mu.Lock()
	w.artifacts[sid] = append(w.artifacts[sid], &fakeArtifact{meta: art, data: data})
	w.mu.Unlock()
	return art
}
func (w *fakeWorker) setPending(approval, ask string) {
	w.mu.Lock()
	w.pendingApproval, w.pendingAsk = approval, ask
	w.mu.Unlock()
}
func (w *fakeWorker) sessionCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.sessions)
}
func (w *fakeWorker) promptCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.prompts)
}

type fakeRunner struct {
	mu        sync.Mutex
	workers   map[string]*fakeWorker
	destroyed []string
	snapshots int
}

func (f *fakeRunner) Provision(_ context.Context, spec WorkerSpec) (WorkerInstance, error) {
	w := newFakeWorker(spec.Token)
	inst := WorkerInstance{URL: w.srv.URL, ContainerID: "container-" + spec.WorkspaceID, Volume: "mote-ws-" + spec.WorkspaceID}
	f.mu.Lock()
	if f.workers == nil {
		f.workers = map[string]*fakeWorker{}
	}
	f.workers[spec.WorkspaceID] = w
	f.mu.Unlock()
	return inst, nil
}
func (f *fakeRunner) Destroy(_ context.Context, inst WorkerInstance) error {
	f.mu.Lock()
	f.destroyed = append(f.destroyed, inst.ContainerID)
	var worker *fakeWorker
	for _, w := range f.workers {
		if "container-"+w.token != inst.ContainerID && w.srv.URL == inst.URL {
			worker = w
		}
	}
	f.mu.Unlock()
	if worker != nil {
		worker.close()
	}
	return nil
}
func (f *fakeRunner) Snapshot(context.Context, WorkerInstance) (string, error) {
	f.mu.Lock()
	f.snapshots++
	f.mu.Unlock()
	return "/tmp/snapshot.tgz", nil
}
func (f *fakeRunner) Restore(context.Context, WorkerInstance, string) error { return nil }
func (f *fakeRunner) worker(wid string) *fakeWorker {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.workers[wid]
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type testGateway struct {
	t      *testing.T
	store  *Store
	runner *fakeRunner
	server *Server
	http   *httptest.Server
	client *http.Client
}

func newTestGateway(t *testing.T) *testGateway {
	t.Helper()
	st, err := OpenStore(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	objects, err := NewLocalObjectStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	srv, err := NewServer(st, objects, runner, Config{
		TempDir: t.TempDir(), WaitReady: true, ReadyTimeout: 5 * time.Second,
		SigningKey: []byte("test-signing-key"), SignedTTL: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testGateway{t: t, store: st, runner: runner, server: srv, http: ts, client: &http.Client{Timeout: 10 * time.Second}}
}

type apiReply struct {
	status int
	body   []byte
	header http.Header
}

func (g *testGateway) do(method, path, token string, body any) apiReply {
	g.t.Helper()
	var reader io.Reader
	switch v := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(v)
	case string:
		reader = strings.NewReader(v)
	default:
		data, err := marshalJSON(v)
		if err != nil {
			g.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, g.http.URL+path, reader)
	if err != nil {
		g.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		g.t.Fatal(err)
	}
	return apiReply{status: resp.StatusCode, body: data, header: resp.Header.Clone()}
}

func (r apiReply) json(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := unmarshalJSON(r.body, &out); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
	return out
}

func (g *testGateway) register(email, password string) (token, tenantID, userID string) {
	g.t.Helper()
	reply := g.do("POST", "/api/auth/register", "", map[string]any{"email": email, "password": password, "name": email, "tenant_name": email + " org"})
	if reply.status != http.StatusCreated {
		g.t.Fatalf("register %s: %d %s", email, reply.status, reply.body)
	}
	body := reply.json(g.t)
	token = body["token"].(string)
	memberships := body["memberships"].([]any)
	m := memberships[0].(map[string]any)
	return token, m["tenant_id"].(string), body["user"].(map[string]any)["id"].(string)
}

func (g *testGateway) createWorkspace(token, tenantID, name string, quotas map[string]any) string {
	g.t.Helper()
	reply := g.do("POST", "/api/tenants/"+tenantID+"/workspaces", token, map[string]any{"name": name, "quotas": quotas})
	if reply.status != http.StatusCreated {
		g.t.Fatalf("create workspace: %d %s", reply.status, reply.body)
	}
	return reply.json(g.t)["id"].(string)
}

func (g *testGateway) createSession(token, wid, sid string) {
	g.t.Helper()
	reply := g.do("POST", "/api/workspaces/"+wid+"/sessions", token, map[string]any{"id": sid, "title": "fixture"})
	if reply.status != http.StatusCreated {
		g.t.Fatalf("create session: %d %s", reply.status, reply.body)
	}
}

func TestAuthRBACOwnershipAndCookieSession(t *testing.T) {
	g := newTestGateway(t)
	aliceToken, aliceTenant, aliceID := g.register("alice@example.com", "password-alice")
	bobToken, bobTenant, _ := g.register("bob@example.com", "password-bob")
	if aliceTenant == bobTenant {
		t.Fatal("separate registrations shared a tenant")
	}
	wid := g.createWorkspace(aliceToken, aliceTenant, "sales", nil)

	// Cross-tenant workspace and session access is denied.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/workspaces/" + wid, nil},
		{"GET", "/api/tenants/" + aliceTenant + "/workspaces", nil},
		{"POST", "/api/workspaces/" + wid + "/sessions", map[string]any{"id": "bob-session"}},
		{"POST", "/api/tenants/" + aliceTenant + "/members", map[string]any{"email": "evil@example.com", "password": "password-evil", "role": "owner"}},
	} {
		reply := g.do(tc.method, tc.path, bobToken, tc.body)
		if reply.status != http.StatusForbidden {
			t.Fatalf("bob %s %s = %d %s, want 403", tc.method, tc.path, reply.status, reply.body)
		}
	}
	// Anonymous access is rejected.
	if reply := g.do("GET", "/api/workspaces/"+wid, "", nil); reply.status != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d", reply.status)
	}

	// Owner adds a viewer and a member in the same tenant.
	addMember := func(email string, role Role) (token, userID string) {
		t.Helper()
		reply := g.do("POST", "/api/tenants/"+aliceTenant+"/members", aliceToken, map[string]any{
			"email": email, "password": "password-" + string(role), "name": email, "role": role,
		})
		if reply.status != http.StatusCreated {
			t.Fatalf("add %s: %d %s", role, reply.status, reply.body)
		}
		body := reply.json(t)
		userID = body["user"].(map[string]any)["id"].(string)
		login := g.do("POST", "/api/auth/login", "", map[string]any{"email": email, "password": "password-" + string(role)})
		if login.status != http.StatusOK {
			t.Fatalf("login %s: %d %s", email, login.status, login.body)
		}
		return login.json(t)["token"].(string), userID
	}
	viewerToken, _ := addMember("viewer@example.com", RoleViewer)
	memberToken, memberID := addMember("member@example.com", RoleMember)
	if memberID == "" {
		t.Fatal("member id missing")
	}

	// Viewer cannot create sessions or workspaces.
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions", viewerToken, map[string]any{"id": "v"}); reply.status != http.StatusForbidden {
		t.Fatalf("viewer create session = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/tenants/"+aliceTenant+"/workspaces", viewerToken, map[string]any{"name": "x"}); reply.status != http.StatusForbidden {
		t.Fatalf("viewer create workspace = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/tenants/"+aliceTenant+"/members", memberToken, map[string]any{"email": "x@example.com", "password": "password-x", "role": "member"}); reply.status != http.StatusForbidden {
		t.Fatalf("member add member = %d %s", reply.status, reply.body)
	}
	// Member creates own session; owner of tenant cannot read or act on it.
	g.createSession(memberToken, wid, "member-session")
	if reply := g.do("GET", "/api/workspaces/"+wid+"/sessions/member-session/state", aliceToken, nil); reply.status != http.StatusNotFound {
		t.Fatalf("alice read member session = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions/member-session/prompt", aliceToken, map[string]any{"prompt": "hi"}); reply.status != http.StatusNotFound {
		t.Fatalf("alice prompt member session = %d %s", reply.status, reply.body)
	}
	// Alice's session is invisible to member and viewer.
	g.createSession(aliceToken, wid, "alice-session")
	for _, token := range []string{memberToken, viewerToken} {
		if reply := g.do("GET", "/api/workspaces/"+wid+"/sessions/alice-session/messages", token, nil); reply.status != http.StatusNotFound {
			t.Fatalf("other user read alice session = %d %s", reply.status, reply.body)
		}
	}
	list := g.do("GET", "/api/workspaces/"+wid+"/sessions", memberToken, nil).json(t)["sessions"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != "member-session" {
		t.Fatalf("member session list = %v", list)
	}
	// Viewer can read workspace metadata/listing but not sessions they do not own.
	if reply := g.do("GET", "/api/workspaces/"+wid, viewerToken, nil); reply.status != http.StatusOK {
		t.Fatalf("viewer workspace read = %d %s", reply.status, reply.body)
	}
	// Owner can list members; member cannot.
	if reply := g.do("GET", "/api/tenants/"+aliceTenant+"/members", aliceToken, nil); reply.status != http.StatusOK || !strings.Contains(string(reply.body), "viewer@example.com") {
		t.Fatalf("list members = %d %s", reply.status, reply.body)
	}

	// Cookie login is HttpOnly + SameSite=Strict, logout revokes it, and cross-origin cookie POST is rejected.
	jar, _ := cookiejar.New(nil)
	cookieClient := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	login, err := cookieClient.Post(g.http.URL+"/api/auth/login", "application/json", strings.NewReader(`{"email":"alice@example.com","password":"password-alice"}`))
	if err != nil {
		t.Fatal(err)
	}
	setCookie := login.Header.Get("Set-Cookie")
	_, _ = io.Copy(io.Discard, login.Body)
	_ = login.Body.Close()
	if login.StatusCode != http.StatusOK || !strings.Contains(setCookie, "HttpOnly") || !strings.Contains(setCookie, "SameSite=Strict") || !strings.Contains(setCookie, "mote_gateway_session=") {
		t.Fatalf("cookie login status=%d set-cookie=%q", login.StatusCode, setCookie)
	}
	me, err := cookieClient.Get(g.http.URL + "/api/auth/me")
	if err != nil || me.StatusCode != http.StatusOK {
		t.Fatalf("cookie me: %v %v", me, err)
	}
	_, _ = io.Copy(io.Discard, me.Body)
	_ = me.Body.Close()
	crossReq, _ := http.NewRequest("POST", g.http.URL+"/api/tenants/"+aliceTenant+"/workspaces", strings.NewReader(`{"name":"csrf"}`))
	crossReq.Header.Set("Origin", "https://evil.example")
	resp, err := cookieClient.Do(crossReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-origin cookie POST = %d, want 401", resp.StatusCode)
	}
	logoutReq, _ := http.NewRequest("POST", g.http.URL+"/api/auth/logout", nil)
	logoutResp, err := cookieClient.Do(logoutReq)
	if err != nil || logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout: %v %v", logoutResp, err)
	}
	_, _ = io.Copy(io.Discard, logoutResp.Body)
	_ = logoutResp.Body.Close()
	me2, err := cookieClient.Get(g.http.URL + "/api/auth/me")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, me2.Body)
	_ = me2.Body.Close()
	if me2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie survived logout: %d", me2.StatusCode)
	}
	_ = aliceID
}

func TestAuthRateLimiterPerClientIsolation(t *testing.T) {
	var rl authRateLimiter
	now := time.Now()
	for i := range 20 {
		if !rl.allow("203.0.113.10", now) {
			t.Fatalf("client A throttled early at attempt %d", i)
		}
	}
	if rl.allow("203.0.113.10", now) {
		t.Fatal("expected client A to be rate-limited after burst")
	}
	if !rl.allow("198.51.100.22", now) {
		t.Fatal("client B must not be starved by client A's auth burst")
	}
}

func TestWorkspaceQuotasPromptUsageAndTeardown(t *testing.T) {
	g := newTestGateway(t)
	token, tenantID, _ := g.register("quota@example.com", "password-quota")
	wid := g.createWorkspace(token, tenantID, "quota", map[string]any{
		"max_sessions": 1, "max_storage_bytes": 100, "max_daily_prompts": 1, "max_upload_bytes": 60,
	})
	worker := g.runner.worker(wid)
	g.createSession(token, wid, "s1")
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions", token, map[string]any{"id": "s2"}); reply.status != http.StatusTooManyRequests || !strings.Contains(string(reply.body), "quota_exceeded") {
		t.Fatalf("session quota = %d %s", reply.status, reply.body)
	}
	worker.mu.Lock()
	original, rejected := worker.sessions["s1"], worker.sessions["s2"]
	worker.mu.Unlock()
	if !original || rejected || worker.sessionCount() != 1 {
		t.Fatalf("rejected session remained on worker: %d", worker.sessionCount())
	}
	// Raw upload: per-file and workspace storage quotas.
	data := bytes.Repeat([]byte("a"), 60)
	reply := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads?name=a.bin", token, data)
	if reply.status != http.StatusCreated {
		t.Fatalf("upload = %d %s", reply.status, reply.body)
	}
	uploaded := reply.json(t)
	if uploaded["sha256"] != hashBytes(data) || uploaded["size"].(float64) != 60 || !strings.HasPrefix(uploaded["path"].(string), "mote-upload-") {
		t.Fatalf("upload record = %v", uploaded)
	}
	tooBig := bytes.Repeat([]byte("b"), 61)
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads?name=big.bin", token, tooBig); reply.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("per-file limit = %d %s", reply.status, reply.body)
	}
	overStorage := bytes.Repeat([]byte("c"), 50)
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads?name=over.bin", token, overStorage); reply.status != http.StatusRequestEntityTooLarge || !strings.Contains(string(reply.body), "quota_exceeded") {
		t.Fatalf("storage quota = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads?name=../evil", token, []byte("x")); reply.status != http.StatusBadRequest {
		t.Fatalf("invalid upload name = %d", reply.status)
	}
	// Prompt quota and rollback on worker failure.
	prompt := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/prompt", token, map[string]any{"prompt": "hello", "wait": true})
	if prompt.status != http.StatusOK {
		t.Fatalf("prompt = %d %s", prompt.status, prompt.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/prompt", token, map[string]any{"prompt": "again"}); reply.status != http.StatusTooManyRequests || !strings.Contains(string(reply.body), "quota_exceeded") {
		t.Fatalf("prompt quota = %d %s", reply.status, reply.body)
	}
	if worker.promptCount() != 1 {
		t.Fatalf("worker prompt count = %d", worker.promptCount())
	}
	usage := g.do("GET", "/api/workspaces/"+wid+"/usage", token, nil).json(t)
	if usage["sessions"].(float64) != 1 || usage["storage_bytes"].(float64) != 60 || usage["daily_prompts"].(float64) != 1 {
		t.Fatalf("usage = %v", usage)
	}
	// A failed prompt releases its reserved daily quota.
	wid2 := g.createWorkspace(token, tenantID, "rollback", map[string]any{"max_daily_prompts": 1})
	g.createSession(token, wid2, "s-fail")
	if reply := g.do("POST", "/api/workspaces/"+wid2+"/sessions/s-fail/prompt", token, map[string]any{"prompt": "fail"}); reply.status != http.StatusInternalServerError {
		t.Fatalf("failing prompt = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid2+"/sessions/s-fail/prompt", token, map[string]any{"prompt": "ok"}); reply.status != http.StatusOK {
		t.Fatalf("prompt quota not rolled back: %d %s", reply.status, reply.body)
	}
	// Delete workspace tears down the worker and removes metadata.
	if reply := g.do("DELETE", "/api/workspaces/"+wid, token, nil); reply.status != http.StatusNoContent {
		t.Fatalf("delete workspace = %d %s", reply.status, reply.body)
	}
	if reply := g.do("GET", "/api/workspaces/"+wid, token, nil); reply.status != http.StatusNotFound {
		t.Fatalf("deleted workspace = %d", reply.status)
	}
	g.runner.mu.Lock()
	destroyed := append([]string(nil), g.runner.destroyed...)
	g.runner.mu.Unlock()
	if len(destroyed) < 1 || destroyed[0] != "container-"+wid {
		t.Fatalf("destroyed = %v", destroyed)
	}
}

func TestSSEProxyStateRefreshAndInteractionOwnership(t *testing.T) {
	g := newTestGateway(t)
	aliceToken, tenantID, _ := g.register("sse-alice@example.com", "password-alice")
	wid := g.createWorkspace(aliceToken, tenantID, "sse", nil)
	g.createSession(aliceToken, wid, "s1")
	worker := g.runner.worker(wid)
	worker.setPending("appr-1", "ask-1")

	// Add a second tenant user to check same-workspace cross-account interaction denial.
	other := g.do("POST", "/api/tenants/"+tenantID+"/members", aliceToken, map[string]any{
		"email": "sse-other@example.com", "password": "password-other", "name": "other", "role": "member",
	})
	if other.status != http.StatusCreated {
		t.Fatal(other.status, string(other.body))
	}
	login := g.do("POST", "/api/auth/login", "", map[string]any{"email": "sse-other@example.com", "password": "password-other"})
	otherToken := login.json(t)["token"].(string)

	// Open SSE stream through the gateway; read until both pending events arrive.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", g.http.URL+"/api/workspaces/"+wid+"/sessions/s1/events", nil)
	req.Header.Set("Authorization", "Bearer "+aliceToken)
	req.Header.Set("Last-Event-ID", "2")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("sse status=%d header=%v", resp.StatusCode, resp.Header)
	}
	scanner := bufio.NewScanner(resp.Body)
	for _, id := range []string{"appr-1", "ask-1"} {
		for {
			if !scanner.Scan() {
				t.Fatalf("stream ended before %s: %v", id, scanner.Err())
			}
			if strings.HasPrefix(scanner.Text(), "data:") && strings.Contains(scanner.Text(), id) {
				break
			}
		}
		if _, err := g.store.GetInteraction(t.Context(), wid, id); err != nil {
			t.Fatalf("%s not registered at delivery: %v", id, err)
		}
	}
	worker.mu.Lock()
	lastHeader := worker.lastEventHeader
	worker.mu.Unlock()
	if lastHeader != "2" {
		t.Fatalf("Last-Event-ID forwarded = %q", lastHeader)
	}

	// Another user in the same tenant/workspace cannot answer either interaction.
	if reply := g.do("POST", "/api/workspaces/"+wid+"/approvals/appr-1", otherToken, map[string]any{"approved": true}); reply.status != http.StatusNotFound {
		t.Fatalf("other user approval = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/asks/ask-1", otherToken, map[string]any{"answer": "steal"}); reply.status != http.StatusNotFound {
		t.Fatalf("other user ask = %d %s", reply.status, reply.body)
	}
	// Owner can answer once; the interaction is consumed.
	if reply := g.do("POST", "/api/workspaces/"+wid+"/approvals/appr-1", aliceToken, map[string]any{"approved": true, "always_allow": false}); reply.status != http.StatusOK {
		t.Fatalf("owner approval = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/approvals/appr-1", aliceToken, map[string]any{"approved": true}); reply.status != http.StatusNotFound {
		t.Fatalf("replayed approval = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/asks/ask-1", aliceToken, map[string]any{"answer": "yes"}); reply.status != http.StatusOK {
		t.Fatalf("owner ask = %d %s", reply.status, reply.body)
	}
	worker.mu.Lock()
	if len(worker.approvals) != 1 || !strings.Contains(worker.approvals[0], `"approved":true`) || len(worker.asks) != 1 || !strings.Contains(worker.asks[0], `"answer":"yes"`) {
		t.Fatalf("worker interactions approvals=%v asks=%v", worker.approvals, worker.asks)
	}
	worker.mu.Unlock()
	cancel()

	// Refresh path: state snapshot repopulates pending interaction ownership after a reconnect/restart.
	worker.setPending("appr-state", "ask-state")
	state := g.do("GET", "/api/workspaces/"+wid+"/sessions/s1/state", aliceToken, nil)
	if state.status != http.StatusOK || !strings.Contains(string(state.body), "appr-state") || !strings.Contains(string(state.body), "ask-state") {
		t.Fatalf("state = %d %s", state.status, state.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/approvals/appr-state", aliceToken, map[string]any{"approved": true}); reply.status != http.StatusOK {
		t.Fatalf("state-recorded approval = %d %s", reply.status, reply.body)
	}
	if reply := g.do("POST", "/api/workspaces/"+wid+"/asks/ask-state", aliceToken, map[string]any{"answer": "ok"}); reply.status != http.StatusOK {
		t.Fatalf("state-recorded ask = %d %s", reply.status, reply.body)
	}
	// Generic session GET proxy works.
	messages := g.do("GET", "/api/workspaces/"+wid+"/sessions/s1/messages", aliceToken, nil)
	if messages.status != http.StatusOK || !strings.Contains(string(messages.body), "fixture") {
		t.Fatalf("messages proxy = %d %s", messages.status, messages.body)
	}
}

func TestSignedUploadsObjectStorageArtifactsAndSignedDownloads(t *testing.T) {
	g := newTestGateway(t)
	aliceToken, tenantID, _ := g.register("files-alice@example.com", "password-alice")
	wid := g.createWorkspace(aliceToken, tenantID, "files", map[string]any{"max_upload_bytes": 1 << 20, "max_storage_bytes": 4 << 20})
	g.createSession(aliceToken, wid, "s1")
	worker := g.runner.worker(wid)

	// Direct-to-object upload: init -> signed PUT (no bearer) -> complete.
	payload := []byte("region,amount\n华东,12.50\n")
	initBody := map[string]any{"name": "sales.csv", "size": len(payload), "sha256": hashBytes(payload)}
	init := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads/init", aliceToken, initBody)
	if init.status != http.StatusCreated {
		t.Fatalf("upload init = %d %s", init.status, init.body)
	}
	initObj := init.json(t)
	uploadURL := initObj["upload_url"].(string)
	if !strings.HasPrefix(uploadURL, "/api/object-upload/") {
		t.Fatalf("upload_url = %q", uploadURL)
	}
	// Tampered signed URL is rejected.
	if reply := g.do("PUT", uploadURL+"x", "", payload); reply.status != http.StatusForbidden {
		t.Fatalf("tampered upload token = %d", reply.status)
	}
	putReq, _ := http.NewRequest("PUT", g.http.URL+uploadURL, bytes.NewReader(payload))
	putReq.Header.Set("Content-Type", "application/octet-stream")
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putBody, _ := io.ReadAll(putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK || !strings.Contains(string(putBody), `"status":"stored"`) {
		t.Fatalf("signed PUT = %d %s", putResp.StatusCode, putBody)
	}
	fileID := initObj["id"].(string)
	if reply := g.do("PUT", uploadURL, "", payload); reply.status != http.StatusConflict {
		t.Fatalf("replayed signed upload = %d %s", reply.status, reply.body)
	}
	complete := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads/"+fileID+"/complete", aliceToken, nil)
	if complete.status != http.StatusCreated {
		t.Fatalf("upload complete = %d %s", complete.status, complete.body)
	}
	completed := complete.json(t)
	if completed["status"] != "complete" || !strings.HasPrefix(completed["path"].(string), "mote-upload-") {
		t.Fatalf("completed file = %v", completed)
	}
	// Idempotent complete returns the same record.
	if reply := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads/"+fileID+"/complete", aliceToken, nil); reply.status != http.StatusOK || !bytes.Equal(reply.body, complete.body) {
		t.Fatalf("idempotent complete = %d %s", reply.status, reply.body)
	}
	// Digest mismatch is rejected and leaves the pending record unusable.
	badInit := g.do("POST", "/api/workspaces/"+wid+"/sessions/s1/uploads/init", aliceToken, map[string]any{"name": "bad.bin", "size": 3, "sha256": strings.Repeat("0", 64)})
	badURL := badInit.json(t)["upload_url"].(string)
	badReq, _ := http.NewRequest("PUT", g.http.URL+badURL, bytes.NewReader([]byte("abc")))
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("digest mismatch = %d", badResp.StatusCode)
	}

	// Output artifact is archived into object storage on list.
	outputData := []byte("final report bytes")
	output := worker.addArtifact("s1", "report.txt", "output", outputData)
	artifacts := g.do("GET", "/api/workspaces/"+wid+"/sessions/s1/artifacts", aliceToken, nil)
	if artifacts.status != http.StatusOK {
		t.Fatalf("artifacts = %d %s", artifacts.status, artifacts.body)
	}
	var listed struct {
		Artifacts []FileRecord `json:"artifacts"`
	}
	if err := unmarshalJSON(artifacts.body, &listed); err != nil || len(listed.Artifacts) != 2 {
		t.Fatalf("artifacts list = %s err=%v", artifacts.body, err)
	}
	var outputFile FileRecord
	for _, f := range listed.Artifacts {
		if f.Name == "report.txt" {
			outputFile = f
		}
	}
	if outputFile.ID == "" || outputFile.SHA256 != output.SHA256 || outputFile.Size != int64(len(outputData)) || outputFile.Kind != "output" {
		t.Fatalf("archived output = %+v", outputFile)
	}
	// Download through gateway with ownership check.
	download := g.do("GET", "/api/workspaces/"+wid+"/sessions/s1/artifacts/"+outputFile.ID, aliceToken, nil)
	if download.status != http.StatusOK || !bytes.Equal(download.body, outputData) || download.header.Get("ETag") != `"`+output.SHA256+`"` {
		t.Fatalf("artifact download status=%d etag=%q body=%q", download.status, download.header.Get("ETag"), download.body)
	}
	// Conditional GET returns 304.
	condReq, _ := http.NewRequest("GET", g.http.URL+"/api/workspaces/"+wid+"/sessions/s1/artifacts/"+outputFile.ID, nil)
	condReq.Header.Set("Authorization", "Bearer "+aliceToken)
	condReq.Header.Set("If-None-Match", `"`+output.SHA256+`"`)
	condResp, _ := http.DefaultClient.Do(condReq)
	_ = condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional GET = %d", condResp.StatusCode)
	}
	// Another account in the same workspace cannot list, download, or mint a URL for this file.
	other := g.do("POST", "/api/tenants/"+tenantID+"/members", aliceToken, map[string]any{"email": "files-other@example.com", "password": "password-other", "name": "other", "role": "member"})
	if other.status != http.StatusCreated {
		t.Fatal(other.status, string(other.body))
	}
	otherLogin := g.do("POST", "/api/auth/login", "", map[string]any{"email": "files-other@example.com", "password": "password-other"})
	otherToken := otherLogin.json(t)["token"].(string)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/workspaces/" + wid + "/sessions/s1/artifacts"},
		{"GET", "/api/workspaces/" + wid + "/sessions/s1/artifacts/" + outputFile.ID},
		{"POST", "/api/workspaces/" + wid + "/files/" + outputFile.ID + "/download-url"},
		{"POST", "/api/workspaces/" + wid + "/sessions/s1/uploads/init"},
	} {
		body := any(nil)
		if tc.method == "POST" && strings.HasSuffix(tc.path, "/init") {
			body = map[string]any{"name": "x.bin", "size": 1, "sha256": hashBytes([]byte("x"))}
		}
		reply := g.do(tc.method, tc.path, otherToken, body)
		if reply.status != http.StatusNotFound && reply.status != http.StatusForbidden {
			t.Fatalf("other user %s %s = %d %s", tc.method, tc.path, reply.status, reply.body)
		}
	}
	// Signed download URL works without bearer and rejects tampering.
	urlReply := g.do("POST", "/api/workspaces/"+wid+"/files/"+outputFile.ID+"/download-url", aliceToken, nil)
	if urlReply.status != http.StatusOK {
		t.Fatalf("download-url = %d %s", urlReply.status, urlReply.body)
	}
	downloadURL := urlReply.json(t)["url"].(string)
	resp, err := http.Get(g.http.URL + downloadURL)
	if err != nil {
		t.Fatal(err)
	}
	signedBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(signedBody, outputData) {
		t.Fatalf("signed download = %d %q", resp.StatusCode, signedBody)
	}
	tResp, err := http.Get(g.http.URL + downloadURL + "tamper")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, tResp.Body)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusForbidden {
		t.Fatalf("tampered download = %d", tResp.StatusCode)
	}
	// Uploaded input artifact is also downloadable by its worker artifact id.
	inputList := g.do("GET", "/api/workspaces/"+wid+"/sessions/s1/artifacts", aliceToken, nil)
	if inputList.status != http.StatusOK || !strings.Contains(string(inputList.body), completed["id"].(string)) {
		t.Fatalf("input artifact missing: %s", inputList.body)
	}
	// Deleting the session removes its file snapshots from object storage.
	if reply := g.do("DELETE", "/api/workspaces/"+wid+"/sessions/s1", aliceToken, nil); reply.status != http.StatusNoContent {
		t.Fatalf("delete session = %d %s", reply.status, reply.body)
	}
	if reply := g.do("GET", downloadURL, "", nil); reply.status != http.StatusNotFound {
		t.Fatalf("signed download after delete = %d", reply.status)
	}
	_ = os.Remove
}

var _ = url.PathEscape
var _ = io.Discard

func TestWorkerResponseLimits(t *testing.T) {
	for _, n := range []int{3, 4, 5} {
		data, err := readWorkerBody(strings.NewReader(strings.Repeat("a", n)), 4)
		if n > 4 {
			if err == nil || data != nil {
				t.Fatal("oversize response accepted")
			}
		} else if err != nil || len(data) != n {
			t.Fatalf("size %d: %v", n, err)
		}
	}
	w := httptest.NewRecorder()
	copyWorkerResponse(w, &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(make([]byte, (32<<20)+1)))})
	if w.Code != 502 {
		t.Fatalf("oversize proxy response: %d", w.Code)
	}
}

func TestWorkerStateAndInteractionFailures(t *testing.T) {
	g := newTestGateway(t)
	token, tenant, _ := g.register("failure@example.com", "password-alice")
	wid := g.createWorkspace(token, tenant, "failure", nil)
	g.createSession(token, wid, "s1")
	worker := g.runner.worker(wid)
	path := "/api/workspaces/" + wid + "/sessions/s1/"
	for _, raw := range []string{"{", "null", strings.Repeat(" ", 4<<20) + "{}"} {
		worker.mu.Lock()
		worker.rawState = raw
		worker.mu.Unlock()
		if got := g.do("GET", path+"state", token, nil); got.status != 502 {
			t.Fatalf("invalid state: %d", got.status)
		}
	}
	worker.mu.Lock()
	worker.rawState = ""
	worker.mu.Unlock()
	worker.setPending("blocked", "")
	if _, err := g.store.db.ExecContext(t.Context(), `CREATE TRIGGER reject_interaction BEFORE INSERT ON interactions BEGIN SELECT RAISE(FAIL,'write failed'); END`); err != nil {
		t.Fatal(err)
	}
	if got := g.do("GET", path+"state", token, nil); got.status != 503 {
		t.Fatalf("failed registration: %d", got.status)
	}
	got := g.do("GET", path+"events", token, nil)
	if got.status != 200 || !bytes.Contains(got.body, []byte(": ping")) || bytes.Contains(got.body, []byte("blocked")) {
		t.Fatalf("stream: %d %s", got.status, got.body)
	}
}

func TestImmediateApprovalOnSSEDelivery(t *testing.T) {
	g := newTestGateway(t)
	token, tenant, _ := g.register("immediate@example.com", "password-alice")
	wid := g.createWorkspace(token, tenant, "immediate", nil)
	g.createSession(token, wid, "s1")
	g.runner.worker(wid).setPending("first", "")
	base := "/api/workspaces/" + wid
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, g.http.URL+base+"/sessions/s1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := g.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if !strings.HasPrefix(scanner.Text(), "data:") {
			continue
		}
		if !strings.Contains(scanner.Text(), "first") {
			t.Fatalf("unexpected event: %s", scanner.Text())
		}
		got := g.do("POST", base+"/approvals/first", token, map[string]any{"approved": true})
		if got.status != http.StatusOK {
			t.Fatalf("immediate approval: %d %s", got.status, got.body)
		}
		return
	}
	t.Fatalf("stream ended before approval: %v", scanner.Err())
}
