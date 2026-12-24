package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
)

func TestSSRFBlockedIPsAndHosts(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1/",
		"http://[::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/",
		"http://100.100.100.200/latest/meta-data/",
		"http://224.0.0.1/",
		"http://240.0.0.1/",
		"http://[64:ff9b::7f00:1]/",
		"http://localhost./",
		"http://sub.localhost/",
		"http://2130706433/",
		"http://0x7f000001/",
		"http://127.1/",
	}
	for _, raw := range blocked {
		if _, err := ValidateURLWithPolicy(raw, false, nil); err == nil {
			t.Errorf("ValidateURLWithPolicy(%q, allowPrivate=false) succeeded, want error", raw)
		}
	}
}

func TestSafeHTTPClientBlocksRedirectToLoopback(t *testing.T) {
	canaryHits := 0
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		canaryHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer canary.Close()

	client := newSafeHTTPClient(2*time.Second, false, nil)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, canary.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(req); err == nil {
		t.Fatal("safe HTTP client allowed loopback dial with allowPrivate=false")
	}
	if canaryHits != 0 {
		t.Fatalf("canaryHits = %d, want 0", canaryHits)
	}
}

func TestWebSearchAndFetchTaintEgressFlags(t *testing.T) {
	reg := tools.NewRegistry()
	Register(reg, config.WebToolsConfig{FetchEnabled: true}, false)

	searchTool, ok := reg.Get("web_search")
	if !ok {
		t.Fatal("web_search not registered")
	}
	if !searchTool.Tainted() {
		t.Fatal("web_search must remain tainted")
	}
	if et, ok := searchTool.(tools.EgressTool); ok && et.Egress() {
		t.Fatal("web_search should not be marked as egress to avoid redundant taint_reapproval")
	}

	fetchTool, ok := reg.Get("web_fetch")
	if !ok {
		t.Fatal("web_fetch not registered")
	}
	if !fetchTool.Tainted() {
		t.Fatal("web_fetch must remain tainted")
	}
	et, ok := fetchTool.(tools.EgressTool)
	if !ok || !et.Egress() {
		t.Fatal("web_fetch must remain marked as egress")
	}
}
