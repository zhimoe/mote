package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
