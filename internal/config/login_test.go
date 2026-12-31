package config

import (
	"os"
	"strings"
	"testing"
)

func TestSaveProviderLoginCustomKeyless(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	prof, err := SaveProviderLogin(LoginSpec{
		Provider:        "Local",
		Kind:            ProviderOpenAI,
		BaseURL:         "http://127.0.0.1:1234/v1",
		Model:           "qwen3",
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatal(err)
	}
	if prof.RequiresAPIKey == nil || *prof.RequiresAPIKey {
		t.Fatalf("profile = %+v", prof)
	}
	creds, err := LoadCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := creds.Providers["local"]; ok {
		t.Fatalf("keyless local provider should not store empty credential: %+v", creds.Providers["local"])
	}

	cfg, _, err := Load(t.TempDir(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultProvider != "local" {
		t.Fatalf("default provider = %q, want local", cfg.DefaultProvider)
	}
	loaded := cfg.Profiles["local"]
	if loaded.Provider != ProviderOpenAI || loaded.BaseURL != "http://127.0.0.1:1234/v1" || loaded.Model != "qwen3" || loaded.ReasoningEffort != "low" {
		t.Fatalf("profile = %+v", loaded)
	}
	if !loaded.Keyless() {
		t.Fatalf("expected keyless custom profile: %+v", loaded)
	}
}

func TestSaveProviderLoginCustomProtocolAndSeparation(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	_, err := SaveProviderLogin(LoginSpec{
		Provider:      "my-gateway",
		Kind:          ProviderResponses,
		BaseURL:       "https://gateway.example.com/v1",
		Model:         "custom-coder",
		APIKey:        "sk-custom-secret",
		ContextWindow: 256000,
		MaxTokens:     32768,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Secret lives only in credentials.json, never in config.json.
	rawCfg, err := os.ReadFile(GlobalConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), "sk-custom-secret") {
		t.Fatalf("config.json must not contain API key: %s", rawCfg)
	}
	if err := ValidateGlobalConfigFile(GlobalConfigPath()); err != nil {
		t.Fatalf("ValidateGlobalConfigFile failed: %v", err)
	}
	creds, err := LoadCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if creds.Providers["my-gateway"].APIKey != "sk-custom-secret" {
		t.Fatalf("credential = %+v", creds.Providers["my-gateway"])
	}
	cfg, _, err := Load(t.TempDir(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	prof := cfg.Profiles["my-gateway"]
	if prof.Provider != ProviderResponses || prof.ContextWindow != 256000 || prof.MaxTokens != 32768 {
		t.Fatalf("profile = %+v", prof)
	}
}

func TestSaveProviderLoginBuiltinKeyAndDefaults(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("DEEPSEEK_API_KEY", "env-key")
	if _, err := SaveProviderLogin(LoginSpec{Provider: "deepseek", Model: "deepseek-flash"}); err != nil {
		t.Fatal(err)
	}
	creds, err := LoadCredentials()
	if err != nil {
		t.Fatal(err)
	}
	entry := creds.Providers["deepseek"]
	if entry.APIKey != "env-key" {
		t.Fatalf("entry = %+v", entry)
	}
	cfg, _, err := Load(t.TempDir(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	prof := cfg.Profiles["deepseek"]
	if prof.Provider != ProviderDeepSeek || prof.Model != "deepseek-flash" || prof.ContextWindow != 1000000 {
		t.Fatalf("profile = %+v", prof)
	}
}

func TestPrimaryLoginProviders(t *testing.T) {
	got := PrimaryLoginProviders()
	if len(got) != 4 {
		t.Fatalf("len(PrimaryLoginProviders) = %d, want 4", len(got))
	}
	want := []ProviderType{ProviderDeepSeek, ProviderOpenAI, ProviderGemini, ProviderAnthropic}
	for i, w := range want {
		if got[i].ID != w {
			t.Fatalf("PrimaryLoginProviders[%d] = %q, want %q", i, got[i].ID, w)
		}
	}
}

func TestThinkingLevels(t *testing.T) {
	if got := ThinkingLevelsFor(ProviderDeepSeek, "deepseek-flash"); strings.Join(got, ",") != "off,low,high,max" {
		t.Fatalf("flash levels = %v", got)
	}
	if got := ThinkingLevelsFor(ProviderDeepSeek, "deepseek-v4-pro"); strings.Join(got, ",") != "off,high,max" {
		t.Fatalf("v4 levels = %v", got)
	}
	if got := ThinkingLevelsFor(ProviderDeepSeek, "deepseek-chat"); len(got) != 0 {
		t.Fatalf("legacy levels = %v", got)
	}
	if got := ThinkingLevelsFor(ProviderOpenAI, "gpt-4.1"); len(got) != 0 {
		t.Fatalf("gpt-4.1 levels = %v", got)
	}
	if got := ThinkingLevelsFor(ProviderOpenAI, "o4-mini"); strings.Join(got, ",") != "low,medium,high" {
		t.Fatalf("o4 levels = %v", got)
	}
	for raw, want := range map[string]string{" none ": "off", "HIGH": "high", "max": "max", "": ""} {
		if got := NormalizeThinkingLevel(raw); got != want {
			t.Fatalf("NormalizeThinkingLevel(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestClampThinkingLevel(t *testing.T) {
	cases := []struct {
		kind  ProviderType
		model string
		level string
		want  string
	}{
		{ProviderDeepSeek, "deepseek-v4-pro", "low", "high"},
		{ProviderDeepSeek, "deepseek-v4-pro", "max", "max"},
		{ProviderDeepSeek, "deepseek-flash", "medium", "high"},
		{ProviderOpenAI, "gpt-4.1", "high", ""},
		{ProviderOpenAI, "o4-mini", "high", "high"},
		{ProviderType("local"), "qwen3", "high", "high"},
		{ProviderType("local"), "qwen3", "", ""},
	}
	for _, tc := range cases {
		if got := ClampThinkingLevel(tc.kind, tc.model, tc.level); got != tc.want {
			t.Fatalf("ClampThinkingLevel(%s, %s, %s) = %q, want %q", tc.kind, tc.model, tc.level, got, tc.want)
		}
	}
}

func TestProviderLoginRejectsBadInput(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	cases := []LoginSpec{
		{Provider: "bad name", BaseURL: "https://example.com/v1", Model: "m", APIKey: "k"},
		{Provider: "custom", BaseURL: "ftp://example.com", Model: "m", APIKey: "k"},
		{Provider: "custom", BaseURL: "http://example.com/v1", Model: "m", APIKey: "k"},
		{Provider: "custom", BaseURL: "https://example.com/v1", Model: "", APIKey: "k"},
	}
	for _, spec := range cases {
		if _, err := SaveProviderLogin(spec); err == nil {
			t.Fatalf("accepted invalid spec %+v", spec)
		}
	}
	t.Setenv("DEEPSEEK_API_KEY", "")
	if _, err := SaveProviderLogin(LoginSpec{Provider: "deepseek", Model: "deepseek-flash"}); err == nil {
		t.Fatal("accepted builtin login without a key")
	}
}
