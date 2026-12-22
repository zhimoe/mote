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

func TestWebFetchMultiFieldAutoContentTypeAndSelectorFallback(t *testing.T) {
	var jsonHits atomic.Int32
	largeItems := make([]map[string]any, 200)
	for i := range largeItems {
		largeItems[i] = map[string]any{
			"id":    i + 1,
			"title": strings.Repeat("item-title-", 6),
			"meta":  map[string]any{"rank": i + 1},
		}
	}
	largeBody, err := json.Marshal(map[string]any{"items": largeItems, "total": len(largeItems)})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/small-json":
			jsonHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"meta":{"version":2},"items":[{"title":"Alpha","score":10,"author":{"name":"Ada"}},{"title":"Beta","score":20,"author":{"name":"Lin"}}]}`))
		case "/large-json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(largeBody)
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><h1>Hello World</h1><p>Body text</p></body></html>`))
		case "/feed":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<rss><channel><item><title>Entry 1</title></item></channel></rss>`))
		case "/plain":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("plain text line"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	reg := tools.NewRegistry()
	Register(reg, config.WebToolsConfig{FetchEnabled: true, FetchTimeoutSec: 5}, true)
	fetch, _ := reg.Get("web_fetch")

	ctx := tools.WithTurnScope(t.Context())

	// 1. Multi-field aliased projection via select
	out, err := fetch.Execute(ctx, map[string]any{
		"url":    srv.URL + "/small-json",
		"select": "items[0:2].{name:title, by:author.name}",
	})
	if err != nil {
		t.Fatalf("aliased projection failed: %v", err)
	}
	var projEnv struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &projEnv); err != nil {
		t.Fatalf("unmarshal projection: %v\nraw: %s", err, out)
	}
	if len(projEnv.Data) != 2 || projEnv.Data[0]["name"] != "Alpha" || projEnv.Data[0]["by"] != "Ada" {
		t.Fatalf("unexpected projection data: %+v", projEnv.Data)
	}

	// 2. Bracket list projection hits same-turn cache
	outBracket, err := fetch.Execute(ctx, map[string]any{
		"url":    srv.URL + "/small-json",
		"select": "items[0:2].[title, score]",
	})
	if err != nil {
		t.Fatalf("bracket projection failed: %v", err)
	}
	if !strings.Contains(outBracket, `"cache_hit":true`) || !strings.Contains(outBracket, `"Alpha"`) || !strings.Contains(outBracket, `20`) {
		t.Fatalf("unexpected bracket projection output: %s", outBracket)
	}
	if got := jsonHits.Load(); got != 1 {
		t.Fatalf("expected 1 HTTP hit, got %d", got)
	}

	// 3. Selector miss on small HTTP 200 JSON returns helpful fallback (not an error) with data + structure + hint
	missSmall, err := fetch.Execute(ctx, map[string]any{
		"url":    srv.URL + "/small-json",
		"select": "nonexistent.path",
	})
	if err != nil {
		t.Fatalf("expected helpful fallback on selector miss, got error: %v", err)
	}
	var smallFallback map[string]any
	if err := json.Unmarshal([]byte(missSmall), &smallFallback); err != nil {
		t.Fatalf("fallback should be valid JSON: %v\nraw: %s", err, missSmall)
	}
	if smallFallback["select_error"] == nil || smallFallback["selector_hint"] == nil || smallFallback["structure"] == nil || smallFallback["data"] == nil {
		t.Fatalf("expected select_error, selector_hint, structure, and inline data in small fallback: %+v", smallFallback)
	}

	// 4. Selector miss on large HTTP 200 JSON returns structure + bounded preview without discarding response
	missLarge, err := fetch.Execute(ctx, map[string]any{
		"url":    srv.URL + "/large-json",
		"select": "wrong_key[0:3]",
	})
	if err != nil {
		t.Fatalf("expected helpful fallback on large selector miss, got error: %v", err)
	}
	var largeFallback map[string]any
	if err := json.Unmarshal([]byte(missLarge), &largeFallback); err != nil {
		t.Fatalf("large fallback should be valid JSON: %v\nraw: %s", err, missLarge)
	}
	if largeFallback["truncated"] != true || largeFallback["preview"] == nil || largeFallback["structure"] == nil {
		t.Fatalf("expected truncated=true, preview, and structure in large fallback: %+v", largeFallback)
	}

	// 5. Auto-detect Content-Type: HTML, XML, and plain text are not forced through JSON parsing
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/page", "Hello World"},
		{"/feed", "Entry 1"},
		{"/plain", "plain text line"},
	} {
		got, err := fetch.Execute(ctx, map[string]any{"url": srv.URL + tc.path})
		if err != nil {
			t.Fatalf("auto fetch %s failed: %v", tc.path, err)
		}
		if !strings.Contains(got, tc.want) {
			t.Fatalf("auto fetch %s missing %q in: %s", tc.path, tc.want, got)
		}
		// Even if select is passed with response_type omitted (auto), do not discard valid non-JSON HTTP 200
		gotWithSel, err := fetch.Execute(ctx, map[string]any{"url": srv.URL + tc.path, "select": "items[0:2]"})
		if err != nil {
			t.Fatalf("auto fetch %s with select should not discard 200 response: %v", tc.path, err)
		}
		if !strings.Contains(gotWithSel, tc.want) || !strings.Contains(gotWithSel, "ignored select") {
			t.Fatalf("expected content + ignored-select note for %s, got: %s", tc.path, gotWithSel)
		}
	}

	// 6. Explicit response_type="json" on non-JSON still returns an error
	if _, err := fetch.Execute(ctx, map[string]any{"url": srv.URL + "/page", "response_type": "json"}); err == nil {
		t.Fatal("expected error when explicit response_type=json receives HTML")
	}
}

func TestWebFetchPrefersSelectorMatchAndNoGlobalEmptyListHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fast-miss":
			_, _ = w.Write([]byte(`{"error":"mirror missing items"}`))
		case "/slower-match":
			time.Sleep(35 * time.Millisecond)
			_, _ = w.Write([]byte(`{"items":[{"title":"Matched Mirror"}]}`))
		case "/empty-array":
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	reg := tools.NewRegistry()
	Register(reg, config.WebToolsConfig{FetchEnabled: true, FetchTimeoutSec: 5}, true)
	fetch, _ := reg.Get("web_fetch")

	// 1. urls fallback prefers 2xx with selector_matched==true over faster 2xx with selector_matched==false!
	out, err := fetch.Execute(tools.WithTurnScope(t.Context()), map[string]any{
		"urls":   []any{srv.URL + "/fast-miss", srv.URL + "/slower-match"},
		"select": "items[0].title",
	})
	if err != nil {
		t.Fatalf("urls race failed: %v", err)
	}
	if !strings.Contains(out, `"Matched Mirror"`) || strings.Contains(out, "select_error") {
		t.Fatalf("expected selector-matched candidate to win over faster selector-miss 200, got: %s", out)
	}

	// 2. Ordinary empty JSON array [] does NOT inject noisy "does not prove absence" global hint.
	emptyOut, err := fetch.Execute(tools.WithTurnScope(t.Context()), map[string]any{
		"url": srv.URL + "/empty-array",
	})
	if err != nil {
		t.Fatalf("empty array fetch failed: %v", err)
	}
	if strings.Contains(emptyOut, "proof of absence") || strings.Contains(emptyOut, `"hint"`) {
		t.Fatalf("ordinary empty JSON array should not include global absence hint: %s", emptyOut)
	}
	if !isGitHubReleasesAPI("https://api.github.com/repos/zhimoe/mote/releases") || isGitHubReleasesAPI("https://api.example.com/items") {
		t.Fatal("unexpected isGitHubReleasesAPI classification")
	}

	// 3. Default allowPrivate=false blocks loopback/RFC1918/metadata SSRF on web_fetch.
	strictReg := tools.NewRegistry()
	Register(strictReg, config.WebToolsConfig{FetchEnabled: true, FetchTimeoutSec: 5}, false)
	strictFetch, _ := strictReg.Get("web_fetch")
	for _, blockedURL := range []string{
		srv.URL + "/empty-array",
		"http://localhost:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/",
	} {
		if _, err := strictFetch.Execute(t.Context(), map[string]any{"url": blockedURL}); err == nil {
			t.Fatalf("expected SSRF protection to block %q when allowPrivate=false", blockedURL)
		}
	}
}
