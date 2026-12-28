package gateway

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayRejectsWorkerRedirectAndSetsSecurityHeaders(t *testing.T) {
	var canaryHits atomic.Int32
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		canaryHits.Add(1)
		_, _ = w.Write([]byte("secret-metadata"))
	}))
	defer canary.Close()

	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, canary.URL, http.StatusFound)
	}))
	defer worker.Close()

	store, err := OpenStore(t.TempDir() + "/gw.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv, err := NewServer(store, nil, &fakeRunner{}, Config{
		ObjectDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Health check carries security headers.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing security headers: %v", rec.Header())
	}

	// Direct callWorker to redirecting worker must return error and never hit canary.
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	resp, err := srv.callWorker(req, Workspace{WorkerURL: worker.URL, WorkerToken: "tok"}, http.MethodGet, "/sessions", nil, nil)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("callWorker followed or accepted 302 redirect")
	}
	if canaryHits.Load() != 0 {
		t.Fatalf("canaryHits = %d, want 0", canaryHits.Load())
	}

	// Auth rate limit returns 429 on burst (malformed body hits limiter without PBKDF2 delay).
	got429 := false
	for range 25 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(`{`)))
		if w.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected 429 from auth rate limiter on burst login attempts")
	}
}

type failingDeleteObjectStore struct {
	ObjectStore
	fail bool
}

func (f *failingDeleteObjectStore) Delete(ctx context.Context, key string) error {
	if f.fail {
		return errors.New("object storage delete failed")
	}
	return f.ObjectStore.Delete(ctx, key)
}

func TestGatewayCookieCSRFWithoutOriginAndCleanupInvariants(t *testing.T) {
	g := newTestGateway(t)
	token, tenant, userID := g.register("csrf-owner@example.com", "password-alice")
	wid := g.createWorkspace(token, tenant, "ws-csrf", nil)
	g.createSession(token, wid, "s-csrf")

	// 1. Cookie-authenticated form POST without Origin header (or with Sec-Fetch-Site: cross-site) is rejected.
	jar, _ := cookiejar.New(nil)
	cookieClient := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	loginResp, err := cookieClient.Post(g.http.URL+"/api/auth/login", "application/json", strings.NewReader(`{"email":"csrf-owner@example.com","password":"password-alice"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()

	formReq, _ := http.NewRequest(http.MethodPost, g.http.URL+"/api/tenants/"+tenant+"/workspaces", strings.NewReader(`{"name":"pwn"}`))
	formReq.Header.Set("Content-Type", "text/plain")
	formResp, err := cookieClient.Do(formReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = formResp.Body.Close()
	if formResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie text/plain POST without Origin = %d, want 401", formResp.StatusCode)
	}

	sfsReq, _ := http.NewRequest(http.MethodPost, g.http.URL+"/api/tenants/"+tenant+"/workspaces", strings.NewReader(`{"name":"pwn"}`))
	sfsReq.Header.Set("Content-Type", "application/json")
	sfsReq.Header.Set("Sec-Fetch-Site", "cross-site")
	sfsResp, err := cookieClient.Do(sfsReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = sfsResp.Body.Close()
	if sfsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie Sec-Fetch-Site cross-site POST = %d, want 401", sfsResp.StatusCode)
	}

	// 2. Parent turn "done" SSE event must not wipe pending background-subagent approvals on the session.
	sseReq := httptest.NewRequest(http.MethodGet, "/api/workspaces/"+wid+"/sessions/s-csrf/events", nil)
	if err := g.server.trackSSEEvent(sseReq, wid, "s-csrf", userID, "approval_required", `{"type":"approval_required","payload":{"approval_id":"bg-appr-1"}}`); err != nil {
		t.Fatal(err)
	}
	if err := g.server.trackSSEEvent(sseReq, wid, "s-csrf", userID, "done", `{"type":"done","payload":{}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.GetInteraction(t.Context(), wid, "bg-appr-1"); err != nil {
		t.Fatalf("parent done wiped pending background interaction: %v", err)
	}
	if err := g.server.trackSSEEvent(sseReq, wid, "s-csrf", userID, "approval_resolved", `{"type":"approval_resolved","payload":{"approval_id":"bg-appr-1"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.GetInteraction(t.Context(), wid, "bg-appr-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected interaction cleared on approval_resolved, got %v", err)
	}

	// 3. Signed download honors session cleanup_pending, and workspace delete preserves cleanup_pending when object delete fails.
	f := FileRecord{
		ID: newID(), WorkspaceID: wid, SessionID: "s-csrf", UserID: userID,
		Name: "doc.txt", Kind: "input", Size: 4, SHA256: strings.Repeat("a", 64),
		Status: FileComplete, ObjectKey: "test/doc.txt", CreatedAt: time.Now().UTC(),
	}
	if _, err := g.server.objects.Put(t.Context(), f.ObjectKey, strings.NewReader("data"), 16); err != nil {
		t.Fatal(err)
	}
	if err := g.store.reserveFile(t.Context(), f, 1<<20, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	dlResp := g.do(http.MethodPost, "/api/workspaces/"+wid+"/files/"+f.ID+"/download-url", token, nil)
	if dlResp.status != http.StatusOK {
		t.Fatalf("download-url = %d %s", dlResp.status, dlResp.body)
	}
	var dl struct {
		URL string `json:"url"`
	}
	if err := unmarshalJSON(dlResp.body, &dl); err != nil {
		t.Fatal(err)
	}
	if err := g.store.markCleanup(t.Context(), wid, "s-csrf"); err != nil {
		t.Fatal(err)
	}
	if got := g.do(http.MethodGet, dl.URL, "", nil); got.status != http.StatusConflict {
		t.Fatalf("signed download during session cleanup_pending = %d, want 409", got.status)
	}

	wrap := &failingDeleteObjectStore{ObjectStore: g.server.objects, fail: true}
	g.server.objects = wrap
	if del := g.do(http.MethodDelete, "/api/workspaces/"+wid, token, nil); del.status != http.StatusServiceUnavailable {
		t.Fatalf("workspace delete on object failure = %d, want 503", del.status)
	}
	wrap.fail = false
	if del := g.do(http.MethodDelete, "/api/workspaces/"+wid, token, nil); del.status != http.StatusNoContent {
		t.Fatalf("workspace delete retry = %d %s, want 204", del.status, del.body)
	}
}

func TestGatewayStoreMultiConnPragmas(t *testing.T) {
	st, err := OpenStore(t.TempDir() + "/gateway-pragmas.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	for range 4 {
		conn, err := st.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var timeout, fk int
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
			t.Fatalf("busy_timeout = %d, err = %v (want 5000 on every pooled conn)", timeout, err)
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
			t.Fatalf("foreign_keys = %d, err = %v (want 1 on every pooled conn)", fk, err)
		}
	}
}
