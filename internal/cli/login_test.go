package cli

import (
	"bufio"
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
)

func TestLoginNonInteractiveDeepSeek(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	var out, fail bytes.Buffer
	err := runLogin([]string{
		"-provider", "deepseek",
		"-api-key", "sk-test",
		"-model", "deepseek-flash",
		"-thinking", "high",
	}, strings.NewReader(""), &out, &fail)
	if err != nil {
		t.Fatalf("runLogin: %v (%s)", err, fail.String())
	}
	creds, err := config.LoadCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if creds.Providers["deepseek"].APIKey != "sk-test" {
		t.Fatalf("credential = %+v", creds.Providers["deepseek"])
	}
	cfg, _, err := config.Load(t.TempDir(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	prof := cfg.Profiles["deepseek"]
	if cfg.DefaultProvider != "deepseek" || prof.Model != "deepseek-flash" || prof.ReasoningEffort != "high" {
		t.Fatalf("profile = %+v default=%s", prof, cfg.DefaultProvider)
	}
}

func TestLoginNonInteractiveCustomKeyless(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	var out, fail bytes.Buffer
	err := runLogin([]string{
		"-provider", "local",
		"-api", "responses",
		"-base-url", "http://127.0.0.1:1234/v1",
		"-model", "qwen3",
	}, strings.NewReader(""), &out, &fail)
	if err != nil {
		t.Fatalf("runLogin: %v (%s)", err, fail.String())
	}
	cfg, _, err := config.Load(t.TempDir(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	prof := cfg.Profiles["local"]
	if !prof.Keyless() || prof.Provider != config.ProviderResponses || prof.BaseURL != "http://127.0.0.1:1234/v1" || prof.Model != "qwen3" {
		t.Fatalf("profile = %+v", prof)
	}
}

func TestEditGlobalConfigValidationRollback(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	if _, err := config.SaveProviderLogin(config.LoginSpec{
		Provider: "my-proxy",
		Kind:     config.ProviderOpenAI,
		BaseURL:  "https://proxy.example.com/v1",
		Model:    "coder",
		APIKey:   "sk-test",
	}); err != nil {
		t.Fatal(err)
	}
	origEditor := openLoginConfigEditor
	defer func() { openLoginConfigEditor = origEditor }()
	openLoginConfigEditor = func(path string) error {
		return os.WriteFile(path, []byte("{invalid json"), 0o600)
	}
	var out bytes.Buffer
	err := editGlobalConfigWithValidation(config.GlobalConfigPath(), bufio.NewReader(strings.NewReader("d\n")), &out)
	if err != nil {
		t.Fatalf("editGlobalConfigWithValidation: %v", err)
	}
	if err := config.ValidateGlobalConfigFile(config.GlobalConfigPath()); err != nil {
		t.Fatalf("expected restored valid config, got: %v", err)
	}
}
