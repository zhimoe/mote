package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
