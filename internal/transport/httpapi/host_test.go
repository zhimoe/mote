package httpapi

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/zhimoe/mote/internal/core/runtime"
)

func TestHTTPCapabilitiesMatchTransport(t *testing.T) {
	rt := queueRuntime(t, true, echoProvider{})
	srv := NewServer(rt, "secret", false)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/capabilities", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/capabilities: status=%d body=%s", rec.Code, rec.Body.String())
	}

	var report runtime.CapabilitiesReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if slices.Contains(report.Features, "audit.stream") {
		t.Fatalf("HTTP capabilities must not advertise RPC-only audit.stream: %+v", report.Features)
	}
	if !slices.Contains(report.Features, "streaming") || !slices.Contains(report.Features, "goal") {
		t.Fatalf("HTTP capabilities missing common features: %+v", report.Features)
	}
}
