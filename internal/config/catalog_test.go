package config

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOfflineCatalogCoversMainstreamProviders(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	invalidateCatalogCache()

	for _, tc := range []struct {
		provider  string
		model     string
		vision    bool
		reasoning bool
		minCtx    int
	}{
		{"deepseek", "deepseek-flash", true, true, 1000000},
		{"deepseek", "deepseek-v4-pro", true, true, 1000000},
		{"deepseek", "deepseek-chat", false, false, 128000},
		{"openai", "gpt-6.3-astra", true, true, 1000000},
		{"openai", "gpt-4.1", true, false, 1000000},
		{"anthropic", "claude-opus-5-5", true, true, 1000000},
		{"anthropic", "claude-sonnet-4-5", true, true, 200000},
		{"qwen", "qwen3-coder-plus", false, true, 1000000},
		{"qwen", "qwen3.5-plus", true, true, 1000000},
		{"qwen", "qwen-vl-max", true, false, 131072},
	} {
		spec, compat, ok := LookupModelSpec(tc.provider, tc.model)
		if !ok {
			t.Fatalf("missing offline catalog spec for %s/%s", tc.provider, tc.model)
		}
		if spec.Capabilities.HasVision() != tc.vision {
			t.Fatalf("%s/%s vision = %v, want %v", tc.provider, tc.model, spec.Capabilities.HasVision(), tc.vision)
		}
		if spec.Capabilities.Reasoning != tc.reasoning {
			t.Fatalf("%s/%s reasoning = %v, want %v", tc.provider, tc.model, spec.Capabilities.Reasoning, tc.reasoning)
		}
		if spec.Limits.Context < tc.minCtx {
			t.Fatalf("%s/%s context = %d, want >= %d", tc.provider, tc.model, spec.Limits.Context, tc.minCtx)
		}
		if compat.MaxTokensField == "" {
			t.Fatalf("%s/%s missing WireCompat.MaxTokensField", tc.provider, tc.model)
		}
	}
}

func TestUnknownModelUsesPermissiveVisionPassThrough(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	invalidateCatalogCache()

	prof := ProviderProfile{Provider: "custom-gateway", BaseURL: "https://gateway.example.com/v1"}
	feat := prof.Features("brand-new-v9-model")
	if !*feat.Vision {
		t.Fatal("unknown model should pass through vision instead of hard-blocking locally")
	}
}

func TestRefreshModelCatalogFromModelsDevOverlay(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	invalidateCatalogCache()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"qwen": {
				"name": "Qwen",
				"api": "https://dashscope.aliyuncs.com/compatible-mode/v1",
				"models": {
					"qwen3-next-preview": {
						"id": "qwen3-next-preview",
						"name": "Qwen3 Next Preview",
						"reasoning": true,
						"tool_call": true,
						"modalities": {"input": ["text", "image"]},
						"limit": {"context": 524288, "output": 32768},
						"cost": {"input": 0.5, "output": 1.5, "cache_read": 0.1}
					}
				}
			}
		}`))
	}))
	defer srv.Close()

	count, err := RefreshModelCatalog(t.Context(), srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("RefreshModelCatalog failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("synced count = %d, want 1", count)
	}
	spec, _, ok := LookupModelSpec("qwen", "qwen3-next-preview")
	if !ok || !spec.Capabilities.HasVision() || spec.Limits.Context != 524288 {
		t.Fatalf("refreshed model not found or mismatched: ok=%v spec=%+v", ok, spec)
	}
	// Offline curated model must remain intact after merge.
	if _, _, ok := LookupModelSpec("deepseek", "deepseek-flash"); !ok {
		t.Fatal("offline curated deepseek-flash lost after models.dev refresh")
	}
}

func TestCustomProviderRequiredParameters(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	invalidateCatalogCache()

	// Remote custom provider without API key (and not keyless) must fail.
	remote := LoginSpec{
		Provider: "my-proxy",
		BaseURL:  "https://proxy.example.com/v1",
		Model:    "qwen3-coder-plus",
	}
	if err := remote.Normalize(); err == nil || !strings.Contains(err.Error(), "API key is required") {
		t.Fatalf("expected missing API key error for remote custom provider, got %v", err)
	}

	// Localhost custom provider may omit API key and auto-fills catalog limits.
	local := LoginSpec{
		Provider: "local-vllm",
		BaseURL:  "http://127.0.0.1:8000/v1",
		Model:    "qwen3-coder-plus",
	}
	if err := local.Normalize(); err != nil {
		t.Fatalf("expected localhost custom provider valid, got %v", err)
	}
	if local.ContextWindow != 1000000 || local.MaxTokens != 65536 {
		t.Fatalf("expected catalog auto-fill for qwen3-coder-plus, got ctx=%d max=%d", local.ContextWindow, local.MaxTokens)
	}
}
