package config

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestConfigValidateBoundsAndModes(t *testing.T) {
	// Zero MaxParallelTools is valid (falls back to default at runtime).
	cfg := Default()
	cfg.Agent.MaxParallelTools = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected zero MaxParallelTools valid, got %v", err)
	}

	// Negative MaxParallelTools must fail naming the field.
	cfg = Default()
	cfg.Agent.MaxParallelTools = -2
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "agent.max_parallel_tools") {
		t.Fatalf("expected error mentioning agent.max_parallel_tools, got %v", err)
	}

	// Canonical modes succeed (case-insensitive); aliases do not.
	for _, m := range []string{"", "auto", "plan", "yolo", "YOLO"} {
		cfg = Default()
		cfg.Permissions.Mode = m
		if err := cfg.Validate(); err != nil {
			t.Fatalf("expected mode %q valid, got %v", m, err)
		}
	}
	for _, m := range []string{"auto-edit", "read-only", "full-auto", "turbo-mode"} {
		cfg = Default()
		cfg.Permissions.Mode = m
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "permissions.mode") {
			t.Fatalf("expected %q to be rejected", m)
		}
	}
}

func TestDefaultProfileMaxTokens(t *testing.T) {
	cfg := Default()
	for name, profile := range cfg.Profiles {
		want := 32768
		if name == string(ProviderDeepSeek) {
			want = 65536
		}
		if profile.MaxTokens != want {
			t.Fatalf("profile %q MaxTokens = %d, want %d", name, profile.MaxTokens, want)
		}
	}
	cfg = Default()
	delete(cfg.Profiles, string(ProviderDeepSeek))
	_, prof := cfg.ActiveProfile("deepseek")
	if prof.MaxTokens != 65536 {
		t.Fatalf("ActiveProfile fallback MaxTokens = %d, want 65536", prof.MaxTokens)
	}
}

func TestPermissionModeCatalog(t *testing.T) {
	if got, want := PermissionModeNames(), []string{"auto", "plan", "yolo"}; !slices.Equal(got, want) {
		t.Fatalf("PermissionModeNames = %v, want %v", got, want)
	}
	if got, want := ApprovalModeNames(), []string{"auto", "yolo"}; !slices.Equal(got, want) {
		t.Fatalf("ApprovalModeNames = %v, want %v", got, want)
	}
	if got, err := ParsePermissionMode(""); err != nil || got != "auto" {
		t.Fatalf("ParsePermissionMode(\"\") = %q, %v; want auto", got, err)
	}
	if !IsReadOnlyMode("plan") {
		t.Fatal("plan must be read-only")
	}
	if IsReadOnlyMode("auto") || IsReadOnlyMode("yolo") {
		t.Fatal("only plan is read-only")
	}
	for _, mode := range []string{"auto", "plan", "yolo"} {
		if PermissionModeDescription(mode) == "" {
			t.Fatalf("missing description for %q", mode)
		}
		if got, err := ParsePermissionMode(mode); err != nil || got != mode {
			t.Fatalf("ParsePermissionMode(%q) = %q, %v", mode, got, err)
		}
	}
	for _, old := range []string{"auto-edit", "read-only", "full-auto"} {
		if _, err := ParsePermissionMode(old); err == nil {
			t.Fatalf("legacy mode %q must be rejected", old)
		}
	}
}

func TestConfigCannotRedirectWorkspace(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", dir)
	cfg, _, err := Load(root, filepath.Join("..", "..", "config.example.json"), false)
	if err != nil || cfg.Workspace != root || cfg.Sandbox.Mode != "workspace-write" {
		t.Fatalf("example: %q, %v", cfg.Workspace, err)
	}
	project := filepath.Join(root, ".mote")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{dir, project} {
		file := filepath.Join(base, "config.json")
		for _, bad := range []string{`{"workspace":"../other"}`, `{"agent":{"max_truns":2}}`, `{"sandbox":{"mode":"typo"}}`} {
			if err := os.WriteFile(file, []byte(bad), 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Load(root, "", true); err == nil {
				t.Fatalf("%s accepted %s", file, bad)
			}
		}
		if err := os.WriteFile(file, []byte(`{"workspace":"."}`), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, _, err = Load(root, "", true)
		if err != nil || cfg.Workspace != root {
			t.Fatalf("workspace changed: %q %v", cfg.Workspace, err)
		}
	}
}

func TestDocumentedDefaults(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	def := Default()
	if err := def.Validate(); err != nil {
		t.Fatalf("Default().Validate(): %v", err)
	}
	if def.Agent.MaxTurns != 0 {
		t.Fatalf("Default.Agent.MaxTurns = %d, want 0 (unlimited)", def.Agent.MaxTurns)
	}
	if def.Agent.TurnTimeoutSec != 0 {
		t.Fatalf("Default.Agent.TurnTimeoutSec = %d, want 0 (unlimited)", def.Agent.TurnTimeoutSec)
	}
	if def.Files != (FileLimits{MaxUploadBytes: 8 << 20, MaxSessionArtifacts: 32}) {
		t.Fatalf("Default.Files = %+v, want 8MiB / 32 artifacts", def.Files)
	}
	for _, path := range []string{"", filepath.Join("..", "..", "config.example.json")} {
		ws := t.TempDir()
		cfg, _, err := Load(ws, path, false)
		if err != nil {
			t.Fatal(err)
		}
		want := def
		want.Workspace = cfg.Workspace
		want.DataDir = cfg.DataDir
		want.SessionDB = cfg.SessionDB
		if path != "" {
			// config.example.json documents illustrative permission rules, a disabled
			// example MCP server, and macOS/Windows headed browser boolean.
			want.Permissions.Allow = []string{"run_command(git status)", "run_command(git diff)"}
			want.Permissions.Deny = []string{"write_file(.env*)"}
			want.Web.BrowserHeaded = true
			want.Agent.OpenAPIFiles = []string{}
			want.Agent.compactThresholdSet = true
			want.Web.AllowedDomains = []string{}
			want.Web.DeniedDomains = []string{}
			want.MCPServers = map[string]MCPServerConfig{
				"example-stdio": {
					Enabled:                false,
					Transport:              "stdio",
					Command:                "npx",
					Args:                   []string{"-y", "@modelcontextprotocol/server-everything"},
					RequireConfirmation:    true,
					Deferred:               true,
					requireConfirmationSet: true,
					deferredSet:            true,
				},
			}
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Errorf("%q drifted from config.Default():\n got=%#v\nwant=%#v", path, cfg, want)
		}
	}
}

func TestPrivateNetDefaultAndOptOut(t *testing.T) {
	if Default().Permissions.AllowPrivateNet {
		t.Fatal("allow_private_net must default to false for SSRF protection")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"permissions":{"mode":"auto"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load(t.TempDir(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Permissions.AllowPrivateNet {
		t.Fatal("allow_private_net should default to false when omitted")
	}
	if err := os.WriteFile(path, []byte(`{"permissions":{"mode":"auto","allow_private_net":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err = Load(t.TempDir(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Permissions.AllowPrivateNet {
		t.Fatal("explicit allow_private_net=true must be respected")
	}
	if err := os.WriteFile(path, []byte(`{"permissions":{"mode":"auto","allow_private_net":false}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err = Load(t.TempDir(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Permissions.AllowPrivateNet {
		t.Fatal("explicit allow_private_net=false must be respected")
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	restored := Default()
	restored.Permissions.AllowPrivateNet = true
	if err := json.Unmarshal(data, &restored); err != nil || restored.Permissions.AllowPrivateNet {
		t.Fatalf("lost opt-out: %v", err)
	}
}

func TestMCPServerConfigExplicitFieldTracking(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{
		"mcp_servers": {
			"default_srv": {"enabled": false, "transport": "stdio", "command": "npx"},
			"trusted_ro": {"enabled": false, "transport": "stdio", "command": "npx", "require_confirmation": false, "deferred": false},
			"strict_srv": {"enabled": false, "transport": "stdio", "command": "npx", "require_confirmation": true, "deferred": true}
		}
	}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load(t.TempDir(), path, false)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defSrv := cfg.MCPServers["default_srv"]
	if defSrv.SkipConfirmationOptIn() {
		t.Fatal("omitted require_confirmation must not opt into skipping confirmation")
	}
	if _, set := defSrv.ExplicitDeferred(); set {
		t.Fatal("omitted deferred must report set=false")
	}

	trusted := cfg.MCPServers["trusted_ro"]
	if !trusted.SkipConfirmationOptIn() {
		t.Fatal("explicit require_confirmation=false must report SkipConfirmationOptIn()=true")
	}
	if val, set := trusted.ExplicitDeferred(); !set || val {
		t.Fatalf("explicit deferred=false: val=%v set=%v", val, set)
	}

	strict := cfg.MCPServers["strict_srv"]
	if strict.SkipConfirmationOptIn() {
		t.Fatal("explicit require_confirmation=true must not skip confirmation")
	}
	if val, set := strict.ExplicitDeferred(); !set || !val {
		t.Fatalf("explicit deferred=true: val=%v set=%v", val, set)
	}
}

func TestBrowserPersistenceAndDisabledSkillsConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{"web":{"browser_enabled":true,"browser_headed":true,"browser_persist_profile":false,"browser_profile_dir":"~/custom-prof"},"disabled_skills":["skill-a","skill-b"]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load(t.TempDir(), path, false)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Web.BrowserHeaded || cfg.Web.BrowserPersistProfile {
		t.Fatalf("unexpected browser config: %+v", cfg.Web)
	}
	if !strings.HasSuffix(cfg.Web.BrowserProfileDir, "custom-prof") {
		t.Fatalf("BrowserProfileDir = %q", cfg.Web.BrowserProfileDir)
	}
	if !slices.Equal(cfg.DisabledSkills, []string{"skill-a", "skill-b"}) {
		t.Fatalf("DisabledSkills = %v", cfg.DisabledSkills)
	}
}

func TestExplicitCompactThresholdAndStreamIdleTimeoutValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	// Omitted compact_threshold stays implicit and preserves AgentConfig defaults.
	if err := os.WriteFile(path, []byte(`{"agent":{"max_turns":10}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load(t.TempDir(), path, false)
	if err != nil {
		t.Fatalf("Load omitted compact_threshold: %v", err)
	}
	if cfg.Agent.ExplicitCompactThreshold() {
		t.Fatal("omitted compact_threshold must report ExplicitCompactThreshold()=false")
	}
	if cfg.Agent.CompactThreshold != 100000 || cfg.Agent.MaxToolOutputBytes != 65536 {
		t.Fatalf("defaults lost during AgentConfig unmarshal: %+v", cfg.Agent)
	}

	// Explicit compact_threshold=100000 is tracked as explicit.
	if err := os.WriteFile(path, []byte(`{"agent":{"compact_threshold":100000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err = Load(t.TempDir(), path, false)
	if err != nil {
		t.Fatalf("Load explicit compact_threshold: %v", err)
	}
	if !cfg.Agent.ExplicitCompactThreshold() {
		t.Fatal("explicit compact_threshold=100000 must report ExplicitCompactThreshold()=true")
	}

	// Profile stream_idle_timeout_sec accepts positive and rejects negative.
	if err := os.WriteFile(path, []byte(`{"profiles":{"openai":{"provider":"openai","model":"o3-pro","stream_idle_timeout_sec":900}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err = Load(t.TempDir(), path, false)
	if err != nil || cfg.Profiles["openai"].StreamIdleTimeoutSec != 900 {
		t.Fatalf("valid stream_idle_timeout_sec: cfg=%+v err=%v", cfg.Profiles["openai"], err)
	}
	if err := os.WriteFile(path, []byte(`{"profiles":{"openai":{"provider":"openai","model":"o3-pro","stream_idle_timeout_sec":-5}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(t.TempDir(), path, false); err == nil || !strings.Contains(err.Error(), "stream_idle_timeout_sec") {
		t.Fatalf("expected negative stream_idle_timeout_sec rejection, got %v", err)
	}
}
