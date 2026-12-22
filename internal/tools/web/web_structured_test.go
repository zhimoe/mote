package web

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
)

func TestWebFetchSelectCacheRaceAnd403Hint(t *testing.T) {
	var fastHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hot":
			fastHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"title":"One","heat":100},{"title":"Two","heat":90},{"title":"Three","heat":80}]}`))
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				w.WriteHeader(http.StatusOK)
			}
		case "/denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("forbidden"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	reg := tools.NewRegistry()
	Register(reg, config.WebToolsConfig{FetchEnabled: true, FetchTimeoutSec: 5}, true)
	fetch, ok := reg.Get("web_fetch")
	if !ok {
		t.Fatal("web_fetch not registered")
	}

	// 1. Race slow + fast + 403 -> returns fast 200 promptly and selects data[0:2].title
	ctx := tools.WithTurnScope(t.Context())
	start := time.Now()
	out, err := fetch.Execute(ctx, map[string]any{
		"urls":          []any{srv.URL + "/slow", srv.URL + "/denied", srv.URL + "/hot"},
		"response_type": "json",
		"select":        "data[0:2].title",
	})
	if err != nil {
		t.Fatalf("race fetch failed: %v", err)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("expected race to cancel slow endpoint, took %v", time.Since(start))
	}
	var env struct {
		Status    int      `json:"status"`
		Truncated bool     `json:"truncated"`
		Source    string   `json:"source"`
		FetchedAt string   `json:"fetched_at"`
		Data      []string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal structured output: %v\nraw: %s", err, out)
	}
	if env.Status != 200 || env.Truncated || len(env.Data) != 2 || env.Data[0] != "One" || env.Data[1] != "Two" {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	// 2. Second extraction on the same URL hits cache without another HTTP request
	out2, err := fetch.Execute(ctx, map[string]any{
		"url":    srv.URL + "/hot",
		"select": "data[0:2].heat",
	})
	if err != nil {
		t.Fatalf("cached fetch failed: %v", err)
	}
	if !strings.Contains(out2, "100") || !strings.Contains(out2, "90") {
		t.Fatalf("unexpected cached extraction: %s", out2)
	}
	if got := fastHits.Load(); got != 1 {
		t.Fatalf("expected 1 HTTP hit (cached second call), got %d", got)
	}

	if !strings.Contains(out2, `"cache_hit":true`) {
		t.Fatal(out2)
	}
	_, err = fetch.Execute(tools.WithTurnScope(t.Context()), map[string]any{"url": srv.URL + "/hot", "select": "data[0:2].heat"})
	if err != nil || fastHits.Load() != 2 {
		t.Fatalf("next turn must refetch: %v, hits %d", err, fastHits.Load())
	}
	// 3. HTTP 403 returns actionable hint
	_, err = fetch.Execute(t.Context(), map[string]any{"url": srv.URL + "/denied"})
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "[hint:") {
		t.Fatalf("expected 403 hint error, got: %v", err)
	}
}
