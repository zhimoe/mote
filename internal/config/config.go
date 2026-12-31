package config

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// ProviderType identifies a wire API adapter.
type ProviderType string

const (
	ProviderResponses ProviderType = "responses"
	ProviderGemini    ProviderType = "gemini"
	ProviderDeepSeek  ProviderType = "deepseek"
	ProviderOpenAI    ProviderType = "openai"
	ProviderAnthropic ProviderType = "anthropic"
	ProviderQwen      ProviderType = "qwen"
)

// BuiltinProviderInfo describes a first-class supported provider for `mote login`.
type BuiltinProviderInfo struct {
	ID           ProviderType
	DisplayName  string
	DefaultURL   string
	DefaultModel string
	Models       []string
	EnvVar       string
}

// BuiltinProviders lists the built-in providers supported out of the box.
var BuiltinProviders = []BuiltinProviderInfo{
	{
		ID:           ProviderDeepSeek,
		DisplayName:  "DeepSeek",
		DefaultURL:   "https://api.deepseek.com/v1",
		DefaultModel: "deepseek-flash",
		Models:       []string{"deepseek-flash", "deepseek-v4-pro", "deepseek-chat", "deepseek-reasoner"},
		EnvVar:       "DEEPSEEK_API_KEY",
	},
	{
		ID:           ProviderOpenAI,
		DisplayName:  "OpenAI",
		DefaultURL:   "https://api.openai.com/v1",
		DefaultModel: "gpt-4.1",
		Models:       []string{"gpt-4.1", "gpt-4.1-mini", "gpt-4.1-nano", "o4-mini", "gpt-4o"},
		EnvVar:       "OPENAI_API_KEY",
	},
	{
		ID:           ProviderGemini,
		DisplayName:  "Gemini",
		DefaultURL:   "https://generativelanguage.googleapis.com/v1beta",
		DefaultModel: "gemini-4-neon",
		Models:       []string{"gemini-4-neon", "gemini-2.5-pro", "gemini-2.5-flash"},
		EnvVar:       "GEMINI_API_KEY",
	},
	{
		ID:           ProviderAnthropic,
		DisplayName:  "Anthropic",
		DefaultURL:   "https://api.anthropic.com",
		DefaultModel: "claude-sonnet-4-20250514",
		Models:       []string{"claude-opus-5-5", "claude-sonnet-4-5", "claude-sonnet-4-20250514", "claude-opus-4-20250514", "claude-3-5-haiku-20241022"},
		EnvVar:       "ANTHROPIC_API_KEY",
	},
	{
		ID:           ProviderQwen,
		DisplayName:  "Qwen",
		DefaultURL:   "https://dashscope.aliyuncs.com/compatible-mode/v1",
		DefaultModel: "qwen3-coder-plus",
		Models:       []string{"qwen3-coder-plus", "qwen3.5-plus", "qwen3-max", "qwen-vl-max", "qwen-plus", "qwen-turbo"},
		EnvVar:       "DASHSCOPE_API_KEY",
	},
}

// PrimaryLoginProviderIDs defines the four primary providers shown in the
// top-level interactive login menu (followed by Other).
var PrimaryLoginProviderIDs = []ProviderType{
	ProviderDeepSeek,
	ProviderOpenAI,
	ProviderGemini,
	ProviderAnthropic,
}

// PrimaryLoginProviders returns the ordered four primary providers for login menus.
func PrimaryLoginProviders() []BuiltinProviderInfo {
	out := make([]BuiltinProviderInfo, 0, len(PrimaryLoginProviderIDs))
	for _, id := range PrimaryLoginProviderIDs {
		if info, ok := ProviderInfo(id); ok {
			out = append(out, info)
		}
	}
	return out
}

// GlobalConfigPath returns the path to the global config.json file.
func GlobalConfigPath() string {
	return filepath.Join(ConfigDir(), "config.json")
}

// ProviderInfo looks up a built-in provider by ID.
func ProviderInfo(id ProviderType) (BuiltinProviderInfo, bool) {
	for _, p := range BuiltinProviders {
		if p.ID == id {
			return p, true
		}
	}
	return BuiltinProviderInfo{}, false
}

// ProviderProfile defines connection settings for one LLM provider profile.
type Prices struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}
type ProviderProfile struct {
	Capabilities         *ModelCapabilities `json:"capabilities,omitempty"`
	Fallback             *ProviderProfile   `json:"fallback,omitempty"`
	RequiresAPIKey       *bool              `json:"requires_api_key,omitempty"`
	ThinkingBudget       int                `json:"thinking_budget,omitzero"`
	ReasoningEffort      string             `json:"reasoning_effort,omitempty"`
	Prices               *Prices            `json:"prices_per_million,omitempty"`
	Provider             ProviderType       `json:"provider"`
	BaseURL              string             `json:"base_url,omitempty"`
	Model                string             `json:"model"`
	APIKeyEnv            string             `json:"api_key_env,omitempty"`
	Headers              map[string]string  `json:"headers,omitempty"`
	MaxTokens            int                `json:"max_tokens,omitzero"`
	ContextWindow        int                `json:"context_window,omitzero"`
	StreamIdleTimeoutSec int                `json:"stream_idle_timeout_sec,omitzero"`
	Temperature          *float64           `json:"temperature,omitempty"`
}

// MCPOAuthConfig configures OAuth 2.1 authorization for a remote MCP server.
// Discovery, dynamic client registration, PKCE, resource binding, refresh and
// revocation are handled by the MCP manager; tokens are stored per workspace.
type MCPOAuthConfig struct {
	Enabled             bool     `json:"enabled,omitzero"`
	ClientID            string   `json:"client_id,omitempty"`
	ClientSecret        string   `json:"client_secret,omitempty"`
	Scopes              []string `json:"scopes,omitempty"`
	RedirectURL         string   `json:"redirect_url,omitempty"`
	AuthorizationServer string   `json:"authorization_server,omitempty"`
}

// MCPServerConfig configures a single MCP server connection.
type MCPServerConfig struct {
	Required            bool              `json:"required,omitzero"`
	Enabled             bool              `json:"enabled"`
	Transport           string            `json:"transport"` // "stdio" | "http" | "sse"
	Command             string            `json:"command,omitempty"`
	Args                []string          `json:"args,omitempty"`
	Env                 map[string]string `json:"env,omitempty"`
	URL                 string            `json:"url,omitempty"`
	Headers             map[string]string `json:"headers,omitempty"`
	RequireConfirmation bool              `json:"require_confirmation,omitzero"`
	DisabledTools       []string          `json:"disabled_tools,omitempty"`
	Deferred            bool              `json:"deferred,omitzero"`
	TimeoutSec          int               `json:"timeout_sec,omitzero"`
	OAuth               *MCPOAuthConfig   `json:"oauth,omitempty"`

	requireConfirmationSet bool
	deferredSet            bool
}

// UnmarshalJSONFrom decodes MCPServerConfig while tracking whether
// require_confirmation and deferred were explicitly set in JSON.
func (c *MCPServerConfig) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	type plain MCPServerConfig
	var p plain
	if err := json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err == nil {
		_, p.requireConfirmationSet = fields["require_confirmation"]
		_, p.deferredSet = fields["deferred"]
	}
	*c = MCPServerConfig(p)
	return nil
}

// SkipConfirmationOptIn reports whether the configuration explicitly set
// "require_confirmation": false to opt out of confirmation for read-only tools.
func (c MCPServerConfig) SkipConfirmationOptIn() bool {
	return c.requireConfirmationSet && !c.RequireConfirmation
}

// WithExplicitRequireConfirmation sets RequireConfirmation and marks it as
// explicitly configured (useful for programmatic configurations and tests).
func (c MCPServerConfig) WithExplicitRequireConfirmation(v bool) MCPServerConfig {
	c.RequireConfirmation = v
	c.requireConfirmationSet = true
	return c
}

// ExplicitDeferred returns the configured Deferred flag and whether it was
// explicitly specified in JSON (or set to true in struct literals).
func (c MCPServerConfig) ExplicitDeferred() (val bool, set bool) {
	if c.Deferred {
		return true, true
	}
	return c.Deferred, c.deferredSet
}

// WithExplicitDeferred sets Deferred and marks it as explicitly configured.
func (c MCPServerConfig) WithExplicitDeferred(v bool) MCPServerConfig {
	c.Deferred = v
	c.deferredSet = true
	return c
}

// PermissionsConfig controls tool approval policy.
type PermissionsConfig struct {
	Mode            string   `json:"mode"` // "auto" | "plan" | "yolo"
	Allow           []string `json:"allow,omitempty"`
	Ask             []string `json:"ask,omitempty"`
	Deny            []string `json:"deny,omitempty"`
	ProtectedPaths  []string `json:"protected_paths,omitempty"`
	AllowPrivateNet bool     `json:"allow_private_net"`
}

// SandboxConfig configures OS-level process sandboxing.
type SandboxConfig struct {
	Mode       string   `json:"mode"` // "off" | "workspace-write" | "read-only"
	Require    bool     `json:"require,omitzero"`
	NoNetwork  bool     `json:"no_network,omitzero"`
	WriteRoots []string `json:"write_roots,omitempty"`
}

// AgentConfig configures loop limits and compaction.
type AgentConfig struct {
	LSP            bool     `json:"lsp,omitzero"`
	ShellSnapshots bool     `json:"shell_snapshots,omitzero"`
	OpenAPIFiles   []string `json:"openapi_files,omitempty"`

	MaxTurns               int     `json:"max_turns,omitzero"`        // 0 = unlimited (default); positive caps model steps per turn
	TurnTimeoutSec         int     `json:"turn_timeout_sec,omitzero"` // 0 = unlimited (default); positive caps wall-clock seconds per turn
	MaxCostUSD             float64 `json:"max_cost_usd,omitzero"`
	CompactThreshold       int     `json:"compact_threshold,omitzero"`
	CompactMaxTokens       int     `json:"compact_max_tokens,omitzero"`
	CompactInputChars      int     `json:"compact_input_chars,omitzero"`
	CompactMaxFailures     int     `json:"compact_max_failures,omitzero"`
	MaxOutputContinuations int     `json:"max_output_continuations,omitzero"`
	MaxOutputTokensBoost   int     `json:"max_output_tokens_boost,omitzero"`
	MaxToolOutputBytes     int     `json:"max_tool_output_bytes,omitzero"`
	ToolResultBudgetTokens int     `json:"tool_result_budget_tokens,omitzero"`
	SystemPromptFile       string  `json:"system_prompt_file,omitempty"`
	MaxParallelAgents      int     `json:"max_parallel_agents,omitzero"`
	MaxSubagentDepth       int     `json:"max_subagent_depth,omitzero"`
	MaxParallelTools       int     `json:"max_parallel_tools,omitzero"`

	compactThresholdSet bool
}

// UnmarshalJSONFrom decodes AgentConfig while tracking whether
// compact_threshold was explicitly configured in JSON.
func (c *AgentConfig) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	type plain AgentConfig
	p := plain(*c)
	if err := json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err == nil {
		if _, ok := fields["compact_threshold"]; ok {
			p.compactThresholdSet = true
		}
	}
	*c = AgentConfig(p)
	return nil
}

// ExplicitCompactThreshold reports whether compact_threshold was explicitly
// specified in JSON config rather than inherited from Default().
func (c AgentConfig) ExplicitCompactThreshold() bool {
	return c.compactThresholdSet
}

// WebToolsConfig configures web_fetch, web_search, and agent-browser.
type WebToolsConfig struct {
	FetchEnabled          bool     `json:"fetch_enabled"`
	FetchMaxBytes         int64    `json:"fetch_max_bytes,omitzero"`
	FetchTimeoutSec       int      `json:"fetch_timeout_sec,omitzero"`
	SearchProvider        string   `json:"search_provider,omitempty"` // "duckduckgo" | "tavily" | "brave" | "searxng"
	SearchURL             string   `json:"search_url,omitempty"`
	SearchKeyEnv          string   `json:"search_key_env,omitempty"`
	BrowserEgressIsolated bool     `json:"browser_egress_isolated,omitzero"`
	BrowserMaxSessions    int      `json:"browser_max_sessions"`
	BrowserEnabled        bool     `json:"browser_enabled"`
	BrowserBinary         string   `json:"browser_binary,omitempty"` // defaults to "agent-browser"
	BrowserProvider       string   `json:"browser_provider,omitempty"`
	BrowserHeaded         bool     `json:"browser_headed"`
	BrowserPersistProfile bool     `json:"browser_persist_profile"`
	BrowserProfileDir     string   `json:"browser_profile_dir,omitempty"`
	BrowserAutoConnect    bool     `json:"browser_auto_connect,omitzero"`
	BrowserCDP            string   `json:"browser_cdp,omitempty"`
	AllowedDomains        []string `json:"allowed_domains,omitempty"`
	DeniedDomains         []string `json:"denied_domains,omitempty"`
}

// NormalizeDomainRule validates and canonicalizes one egress domain rule.
// Rules are exact lower-case hosts or wildcard subdomains such as "*.example.com".
func NormalizeDomainRule(raw string) (string, error) {
	rule := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if rule == "" {
		return "", errors.New("empty domain rule")
	}
	base := rule
	if rest, ok := strings.CutPrefix(rule, "*."); ok {
		if rest == "" {
			return "", fmt.Errorf("invalid domain rule %q", raw)
		}
		base = rest
	}
	if base == "*" || strings.ContainsAny(base, "*/:@ \t\r\n") || strings.HasPrefix(base, ".") {
		return "", fmt.Errorf("invalid domain rule %q", raw)
	}
	for label := range strings.SplitSeq(base, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("invalid domain rule %q", raw)
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' {
				return "", fmt.Errorf("invalid domain rule %q", raw)
			}
		}
	}
	return rule, nil
}

func normalizeDomainRules(rules []string) ([]string, error) {
	out := make([]string, 0, len(rules))
	for _, raw := range rules {
		rule, err := NormalizeDomainRule(raw)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, rule) {
			out = append(out, rule)
		}
	}
	return out, nil
}

// PluginsConfig configures the MoeJS sandboxed plugin runtime.
type PluginsConfig struct {
	Enabled       bool     `json:"enabled"`
	Dirs          []string `json:"dirs,omitempty"`
	MemoryLimitMB int64    `json:"memory_limit_mb,omitzero"`
	TimeoutSec    int      `json:"timeout_sec,omitzero"`
}

// ServerConfig configures `mote serve` HTTP/SSE/WS server.
type ServerConfig struct {
	Host        string `json:"host,omitempty"`
	Port        int    `json:"port,omitzero"`
	BearerToken string `json:"bearer_token,omitempty"`
	EnableWebUI bool   `json:"enable_web_ui"`
}

type FileLimits struct {
	MaxUploadBytes      int `json:"max_upload_bytes"`
	MaxSessionArtifacts int `json:"max_session_artifacts"`
}

// Config is the root configuration object for Mote.
type Config struct {
	Files           FileLimits                 `json:"files"`
	DefaultProvider ProviderType               `json:"default_provider"`
	Workspace       string                     `json:"workspace,omitempty"`
	DataDir         string                     `json:"data_dir,omitempty"`
	SessionDB       string                     `json:"session_db,omitempty"`
	Profiles        map[string]ProviderProfile `json:"profiles"`
	Agent           AgentConfig                `json:"agent"`
	Permissions     PermissionsConfig          `json:"permissions"`
	Sandbox         SandboxConfig              `json:"sandbox"`
	Web             WebToolsConfig             `json:"web"`
	Plugins         PluginsConfig              `json:"plugins"`
	Server          ServerConfig               `json:"server"`
	MCPServers      map[string]MCPServerConfig `json:"mcp_servers,omitempty"`
	SkillsDirs      []string                   `json:"skills_dirs,omitempty"`
	DisabledSkills  []string                   `json:"disabled_skills,omitempty"`
	ShowThoughts    bool                       `json:"show_thoughts"`
}

// ConfigDir returns ~/.config/mote (or $MOTE_CONFIG_DIR).
func ConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("MOTE_CONFIG_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mote"
	}
	return filepath.Join(home, ".config", "mote")
}

// DefaultDataDir returns ~/.local/share/mote (or $MOTE_DATA_DIR).
func DefaultDataDir() string {
	if v := strings.TrimSpace(os.Getenv("MOTE_DATA_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mote-data"
	}
	return filepath.Join(home, ".local", "share", "mote")
}

// BrowserProfileDirForOS computes the default persistent Chrome profile path
// for the given OS and environment directories.
func BrowserProfileDirForOS(goos, dataDir, localAppData, home string) string {
	sep := "/"
	if goos == "windows" {
		sep = `\`
	}
	join := func(parts ...string) string {
		if goos == "windows" {
			var cleaned []string
			for i, p := range parts {
				p = strings.ReplaceAll(p, "/", `\`)
				if i > 0 {
					p = strings.TrimLeft(p, `\`)
				}
				if i < len(parts)-1 {
					p = strings.TrimRight(p, `\`)
				}
				if p != "" {
					cleaned = append(cleaned, p)
				}
			}
			return strings.Join(cleaned, sep)
		}
		return filepath.Join(parts...)
	}
	if d := strings.TrimSpace(dataDir); d != "" {
		return join(d, "browser-profile")
	}
	if goos == "windows" && strings.TrimSpace(localAppData) != "" {
		return join(localAppData, "Mote", "browser-profile")
	}
	if h := strings.TrimSpace(home); h != "" {
		return join(h, ".local", "share", "mote", "browser-profile")
	}
	return join(".mote-data", "browser-profile")
}

// Default returns a fully populated default Config.
func Default() Config {
	dataDir := DefaultDataDir()
	profiles := make(map[string]ProviderProfile, len(BuiltinProviders))
	for _, p := range BuiltinProviders {
		cw := 128000
		switch p.ID {
		case ProviderAnthropic:
			cw = 200000
		case ProviderDeepSeek, ProviderQwen:
			cw = 1000000
		case ProviderGemini:
			cw = 1048576
		}
		maxTokens := 32768
		if p.ID == ProviderDeepSeek {
			// High-reasoning DeepSeek tasks can spend most of the output
			// budget on reasoning tokens before emitting tool calls.
			maxTokens = 65536
		}
		profiles[string(p.ID)] = ProviderProfile{
			Provider:      p.ID,
			BaseURL:       p.DefaultURL,
			Model:         p.DefaultModel,
			APIKeyEnv:     p.EnvVar,
			MaxTokens:     maxTokens,
			ContextWindow: cw,
		}
	}
	return Config{
		Files: FileLimits{
			MaxUploadBytes:      8 << 20,
			MaxSessionArtifacts: 32,
		},
		DefaultProvider: ProviderDeepSeek,
		Workspace:       ".",
		DataDir:         dataDir,
		SessionDB:       filepath.Join(dataDir, "mote.db"),
		Profiles:        profiles,
		Agent: AgentConfig{
			MaxTurns:               0,
			TurnTimeoutSec:         0,
			CompactThreshold:       100000,
			CompactMaxTokens:       8192,
			CompactInputChars:      48000,
			CompactMaxFailures:     3,
			MaxOutputContinuations: 2,
			MaxOutputTokensBoost:   8192,
			MaxToolOutputBytes:     65536,
			MaxSubagentDepth:       1,
			MaxParallelAgents:      4,
			MaxParallelTools:       8,
		},
		Permissions: PermissionsConfig{
			Mode:            "auto",
			AllowPrivateNet: false,
			ProtectedPaths: []string{
				"~/.ssh/**",
				"~/.aws/**",
				"~/.gnupg/**",
				"~/.config/mote/credentials.json",
				".git/hooks/**",
			},
		},
		Sandbox: SandboxConfig{
			Mode: "workspace-write", Require: true,
		},
		Web: WebToolsConfig{
			FetchEnabled:          true,
			FetchMaxBytes:         1 << 20,
			FetchTimeoutSec:       30,
			SearchProvider:        "duckduckgo",
			BrowserMaxSessions:    8,
			BrowserEnabled:        true,
			BrowserBinary:         "agent-browser",
			BrowserHeaded:         runtime.GOOS == "darwin" || runtime.GOOS == "windows",
			BrowserPersistProfile: true,
		},
		Plugins: PluginsConfig{
			Enabled:       true,
			MemoryLimitMB: 64,
			TimeoutSec:    30,
		},
		Server: ServerConfig{
			Host:        "127.0.0.1",
			Port:        4096,
			EnableWebUI: true,
		},
		ShowThoughts: true,
	}
}

// Load reads global config (~/.config/mote/config.json), credentials, and optional
// project config (.mote/config.json when trustProject is true).
func Load(workspace string, configPath string, trustProject bool) (Config, *Credentials, error) {
	cfg := Default()
	root, err := filepath.Abs(workspace)
	if err != nil {
		return cfg, nil, fmt.Errorf("resolve workspace: %w", err)
	}
	cfg.Workspace = root
	globalPath := cmp.Or(configPath, filepath.Join(ConfigDir(), "config.json"))
	if err := mergeConfigFile(&cfg, globalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, nil, fmt.Errorf("load config %s: %w", globalPath, err)
	}

	if err := checkWorkspace(cfg.Workspace, root, globalPath); err != nil {
		return cfg, nil, err
	}
	cfg.Workspace = root
	if trustProject {
		projPath := filepath.Join(cfg.Workspace, ".mote", "config.json")
		if err := mergeConfigFile(&cfg, projPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return cfg, nil, fmt.Errorf("load project config %s: %w", projPath, err)
		}
		if err := checkWorkspace(cfg.Workspace, root, projPath); err != nil {
			return cfg, nil, err
		}
		cfg.Workspace = root
	}

	creds, err := LoadCredentials()
	if err != nil {
		return cfg, nil, err
	}
	if cfg.Profiles == nil {
		cfg.Profiles = make(map[string]ProviderProfile)
	}
	for name, prof := range cfg.Profiles {
		if prof.Provider == "" {
			prof.Provider = ProviderType(name)
		}
		if prof.MaxTokens <= 0 {
			prof.MaxTokens = 32768
		}
		if prof.ContextWindow <= 0 {
			prof.ContextWindow = 128000
		}
		cfg.Profiles[name] = prof
	}

	cfg.DataDir = ExpandHome(cfg.DataDir)
	cfg.SessionDB = ExpandHome(cfg.SessionDB)
	cfg.Web.BrowserProfileDir = ExpandHome(strings.TrimSpace(cfg.Web.BrowserProfileDir))
	if err := cfg.Validate(); err != nil {
		return cfg, nil, err
	}
	return cfg, creds, nil
}

// PermissionModeSpec describes one canonical permission mode.
type PermissionModeSpec struct {
	Name        string
	ReadOnly    bool
	Description string
}

// PermissionModes is the single source of truth for accepted permission modes.
// There are deliberately no aliases: names such as auto-edit, read-only, and
// full-auto are rejected. Approval modes are auto (default) and yolo; plan is
// the read-only plan/review boundary.
var PermissionModes = []PermissionModeSpec{
	{Name: "auto", Description: "Auto-approve workspace reads, writes, and ordinary commands; prompt for outside-workspace or sensitive paths, destructive commands, and explicit ask rules."},
	{Name: "plan", ReadOnly: true, Description: "Read-only planning and review; writes and command execution are blocked."},
	{Name: "yolo", Description: "Unrestricted full-host access (equivalent to --dangerously-skip-permissions): auto-approve all file, shell, credential, and browser operations without OS sandbox confinement unless explicit user deny/ask rules apply."},
}

// ParsePermissionMode validates a canonical permission mode string.
// Empty defaults to "auto". Aliases are intentionally not accepted.
func ParsePermissionMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return "auto", nil
	}
	for _, spec := range PermissionModes {
		if spec.Name == m {
			return m, nil
		}
	}
	return "", fmt.Errorf("invalid permissions.mode %q (valid: %s)", raw, strings.Join(PermissionModeNames(), ", "))
}

// IsReadOnlyMode reports whether mode is the canonical read-only mode.
func IsReadOnlyMode(mode string) bool {
	m, err := ParsePermissionMode(mode)
	if err != nil {
		return false
	}
	for _, spec := range PermissionModes {
		if spec.Name == m {
			return spec.ReadOnly
		}
	}
	return false
}

// PermissionModeDescription returns the user/model-facing description for mode.
func PermissionModeDescription(mode string) string {
	m, err := ParsePermissionMode(mode)
	if err != nil {
		return ""
	}
	for _, spec := range PermissionModes {
		if spec.Name == m {
			return spec.Description
		}
	}
	return ""
}

// PermissionModeNames returns the canonical mode names in display order.
func PermissionModeNames() []string {
	names := make([]string, 0, len(PermissionModes))
	for _, spec := range PermissionModes {
		names = append(names, spec.Name)
	}
	return names
}

// ApprovalModeNames returns the writable approval modes that users cycle
// between (auto and yolo). The read-only plan boundary is handled by /plan.
func ApprovalModeNames() []string {
	names := make([]string, 0, len(PermissionModes))
	for _, spec := range PermissionModes {
		if !spec.ReadOnly {
			names = append(names, spec.Name)
		}
	}
	return names
}

// Validate checks configuration bounds and normalizes enum fields.
func (c *Config) Validate() error {
	if c.Web.BrowserMaxSessions < 0 {
		return errors.New("web.browser_max_sessions must be non-negative")
	}
	for name, server := range c.MCPServers {
		if server.Required && !server.Enabled {
			return fmt.Errorf("required MCP server %q must be enabled", name)
		}
		if server.OAuth != nil && server.OAuth.Enabled {
			switch strings.ToLower(cmp.Or(server.Transport, "stdio")) {
			case "http", "streamable-http", "sse":
			default:
				return fmt.Errorf("MCP server %q: oauth requires an http or sse transport", name)
			}
			urlStr := strings.TrimSpace(server.URL)
			u, err := url.Parse(urlStr)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("MCP server %q: oauth requires a valid http(s) url", name)
			}
			if server.OAuth.RedirectURL != "" {
				r, err := url.Parse(server.OAuth.RedirectURL)
				if err != nil || r.Scheme != "http" || r.Host == "" || (r.Hostname() != "127.0.0.1" && r.Hostname() != "localhost" && r.Hostname() != "::1") {
					return fmt.Errorf("MCP server %q: oauth.redirect_url must be a loopback http URL", name)
				}
			}
			if server.OAuth.AuthorizationServer != "" {
				a, err := url.Parse(server.OAuth.AuthorizationServer)
				if err != nil || (a.Scheme != "http" && a.Scheme != "https") || a.Host == "" {
					return fmt.Errorf("MCP server %q: invalid oauth.authorization_server", name)
				}
			}
		}
	}
	if c.Files.MaxUploadBytes < 0 || c.Files.MaxUploadBytes > 1<<30 || c.Files.MaxSessionArtifacts < 0 {
		return errors.New("files: max_upload_bytes must be between 0 and 1 GiB and max_session_artifacts must be nonnegative")
	}
	c.Files.MaxUploadBytes = cmp.Or(c.Files.MaxUploadBytes, 8<<20)
	c.Files.MaxSessionArtifacts = cmp.Or(c.Files.MaxSessionArtifacts, 32)
	allowed, err := normalizeDomainRules(c.Web.AllowedDomains)
	if err != nil {
		return fmt.Errorf("web.allowed_domains: %w", err)
	}
	denied, err := normalizeDomainRules(c.Web.DeniedDomains)
	if err != nil {
		return fmt.Errorf("web.denied_domains: %w", err)
	}
	c.Web.AllowedDomains, c.Web.DeniedDomains = allowed, denied
	mode, err := ParsePermissionMode(c.Permissions.Mode)
	if err != nil {
		return err
	}
	c.Permissions.Mode = mode
	for name, p := range c.Profiles {
		if err := validateProviderProfile(name, &p); err != nil {
			return err
		}
		if f := p.Fallback; f != nil {
			if f.Model == "" || f.Fallback != nil || (!f.Keyless() && f.APIKeyEnv == "") {
				return fmt.Errorf("profile %q needs one fallback with model and separate api_key_env or keyless endpoint", name)
			}
			if err := validateProviderProfile(name+".fallback", f); err != nil {
				return err
			}
		}
		if p.StreamIdleTimeoutSec < 0 {
			return fmt.Errorf("invalid profile %q stream_idle_timeout_sec %d: must be >= 0", name, p.StreamIdleTimeoutSec)
		}
		if p.Fallback != nil && p.Fallback.StreamIdleTimeoutSec < 0 {
			return fmt.Errorf("invalid profile %q fallback stream_idle_timeout_sec %d: must be >= 0", name, p.Fallback.StreamIdleTimeoutSec)
		}
		c.Profiles[name] = p
	}
	switch c.Sandbox.Mode {
	case "", "off", "read-only", "workspace-write":
	default:
		return fmt.Errorf("invalid sandbox.mode %q", c.Sandbox.Mode)
	}
	if c.Server.Port < 0 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server.port %d", c.Server.Port)
	}
	if c.Agent.MaxCostUSD < 0 {
		return fmt.Errorf("invalid agent.max_cost_usd %v", c.Agent.MaxCostUSD)
	}
	if c.Agent.MaxParallelAgents < 0 {
		return fmt.Errorf("invalid agent.max_parallel_agents %d: must be >= 0", c.Agent.MaxParallelAgents)
	}
	if c.Agent.MaxParallelTools < 0 {
		return fmt.Errorf("invalid agent.max_parallel_tools %d: must be >= 0", c.Agent.MaxParallelTools)
	}
	if c.Agent.MaxTurns < 0 {
		return fmt.Errorf("invalid agent.max_turns %d: must be >= 0 (0 = unlimited)", c.Agent.MaxTurns)
	}
	if c.Agent.TurnTimeoutSec < 0 {
		return fmt.Errorf("invalid agent.turn_timeout_sec %d: must be >= 0", c.Agent.TurnTimeoutSec)
	}
	if c.Agent.CompactMaxTokens < 0 || c.Agent.CompactInputChars < 0 || c.Agent.CompactMaxFailures < 0 {
		return errors.New("agent compaction budgets must be >= 0")
	}
	if c.Agent.MaxOutputContinuations < 0 || c.Agent.MaxOutputTokensBoost < 0 {
		return errors.New("agent max_output_* settings must be >= 0")
	}
	if c.Agent.MaxToolOutputBytes < 0 || c.Agent.ToolResultBudgetTokens < 0 {
		return errors.New("agent tool output budgets must be >= 0")
	}
	if c.Agent.MaxSubagentDepth < 0 {
		return fmt.Errorf("invalid agent.max_subagent_depth %d: must be >= 0", c.Agent.MaxSubagentDepth)
	}
	if c.Agent.CompactThreshold < 0 {
		return fmt.Errorf("invalid agent.compact_threshold %d: must be >= 0", c.Agent.CompactThreshold)
	}
	if c.Web.FetchMaxBytes < 0 || c.Web.FetchTimeoutSec < 0 {
		return errors.New("web fetch limits must be >= 0")
	}
	if c.Plugins.MemoryLimitMB < 0 || c.Plugins.TimeoutSec < 0 {
		return errors.New("plugin resource limits must be >= 0")
	}
	return nil
}

// Trust is resolved before reading project settings. Neither configuration layer
// may redirect tools to a different root after that decision.
func checkWorkspace(value, root, source string) error {
	if value == "" || value == "." {
		return nil
	}
	abs, err := filepath.Abs(value)
	same := abs == root
	if runtime.GOOS == "windows" {
		same = strings.EqualFold(abs, root)
	}
	if err != nil || !same {
		return fmt.Errorf("%s: workspace %q conflicts with %q; select the root with --workspace", source, value, root)
	}
	return nil
}

// GlobalBrowserSettings avoids loading provider credentials and project
// overrides for desktop profile management and read-only previews.
func GlobalBrowserSettings() (Config, error) {
	cfg := Default()
	err := mergeConfigFile(&cfg, filepath.Join(ConfigDir(), "config.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Config{}, err
	}
	cfg.DataDir = ExpandHome(cfg.DataDir)
	cfg.Web.BrowserProfileDir = ExpandHome(strings.TrimSpace(cfg.Web.BrowserProfileDir))
	return cfg, nil
}

// ValidateGlobalConfigFile parses and validates a user config.json file strictly.
func ValidateGlobalConfigFile(path string) error {
	cfg := Default()
	if err := mergeConfigFile(&cfg, path); err != nil {
		return err
	}
	return cfg.Validate()
}

func mergeConfigFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	return json.Unmarshal(data, cfg, json.RejectUnknownMembers(true))
}

// ResolveKey resolves an API key for this standalone profile (such as a Fallback
// profile) from saved credentials, explicit APIKeyEnv, or default provider env vars.
func (p ProviderProfile) ResolveKey(creds *Credentials) string {
	if p.Keyless() {
		return ""
	}
	if p.APIKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(p.APIKeyEnv)); v != "" {
			return v
		}
	}
	prov := string(p.Provider)
	if creds != nil && prov != "" {
		if entry, ok := creds.Providers[prov]; ok && strings.TrimSpace(entry.APIKey) != "" {
			return strings.TrimSpace(entry.APIKey)
		}
	}
	if info, ok := ProviderInfo(p.Provider); ok && info.EnvVar != "" {
		if v := strings.TrimSpace(os.Getenv(info.EnvVar)); v != "" {
			return v
		}
	}
	switch p.Provider {
	case ProviderResponses, ProviderOpenAI:
		return strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	case ProviderGemini:
		return strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	case ProviderAnthropic:
		return strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	case ProviderDeepSeek:
		return strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))
	}
	return ""
}

// ResolveAPIKey finds the API key for a provider from credentials, env, or profile env.
func (c *Config) ResolveAPIKey(creds *Credentials, providerName string) string {
	if creds != nil {
		if entry, ok := creds.Providers[providerName]; ok && strings.TrimSpace(entry.APIKey) != "" {
			return strings.TrimSpace(entry.APIKey)
		}
	}
	if prof, ok := c.Profiles[providerName]; ok {
		if v := prof.ResolveKey(creds); v != "" {
			return v
		}
	}
	if info, ok := ProviderInfo(ProviderType(providerName)); ok {
		if v := strings.TrimSpace(os.Getenv(info.EnvVar)); v != "" {
			return v
		}
	}
	switch ProviderType(providerName) {
	case ProviderResponses:
		return strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	case ProviderGemini:
		return strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	}
	return ""
}

// ActiveProfile returns the profile for providerName (or DefaultProvider if empty).
func (c *Config) ActiveProfile(providerName string) (string, ProviderProfile) {
	name := cmp.Or(providerName, string(c.DefaultProvider), string(ProviderDeepSeek))
	if prof, ok := c.Profiles[name]; ok {
		if prof.Provider == "" {
			prof.Provider = ProviderType(name)
		}
		if info, ok := ProviderInfo(prof.Provider); ok {
			prof.BaseURL = cmp.Or(prof.BaseURL, info.DefaultURL)
			prof.Model = cmp.Or(prof.Model, info.DefaultModel)
		}
		return name, prof
	}
	if info, ok := ProviderInfo(ProviderType(name)); ok {
		maxTokens := 32768
		if info.ID == ProviderDeepSeek {
			maxTokens = 65536
		}
		return name, ProviderProfile{
			Provider:      info.ID,
			BaseURL:       info.DefaultURL,
			Model:         info.DefaultModel,
			APIKeyEnv:     info.EnvVar,
			MaxTokens:     maxTokens,
			ContextWindow: 128000,
		}
	}
	switch ProviderType(name) {
	case ProviderResponses:
		return name, ProviderProfile{
			Provider:      ProviderResponses,
			BaseURL:       "https://api.openai.com/v1",
			Model:         "gpt-4.1",
			APIKeyEnv:     "OPENAI_API_KEY",
			MaxTokens:     32768,
			ContextWindow: 128000,
		}
	case ProviderGemini:
		return name, ProviderProfile{
			Provider:      ProviderGemini,
			BaseURL:       "https://generativelanguage.googleapis.com/v1beta",
			Model:         "gemini-2.5-pro",
			APIKeyEnv:     "GEMINI_API_KEY",
			MaxTokens:     32768,
			ContextWindow: 1000000,
		}
	}
	return name, ProviderProfile{
		Provider:      ProviderOpenAI,
		Model:         name,
		MaxTokens:     32768,
		ContextWindow: 128000,
	}
}

func validateProviderProfile(name string, p *ProviderProfile) error {
	if v := p.Prices; v != nil && min(v.Input, v.Output, v.CacheRead, v.CacheWrite) < 0 {
		return fmt.Errorf("negative token price in profile %q", name)
	}
	if p.ThinkingBudget != 0 && (p.ThinkingBudget < 1024 || p.ThinkingBudget >= cmp.Or(p.MaxTokens, 32768)) {
		return fmt.Errorf("invalid thinking_budget in %q", name)
	}
	if _, builtin := ProviderInfo(ProviderType(name)); builtin || ProviderType(name) == ProviderResponses {
		p.ReasoningEffort = ClampThinkingLevel(p.Provider, p.Model, p.ReasoningEffort)
	} else {
		p.ReasoningEffort = NormalizeThinkingLevel(p.ReasoningEffort)
	}
	return nil
}

// ExpandHome replaces a leading "~/" or "~\" with the user's home directory.
func ExpandHome(p string) string {
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return p
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, rest)
		}
	}
	if rest, ok := strings.CutPrefix(p, `~\`); ok {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, rest)
		}
	}
	return p
}

func (p ProviderProfile) Keyless() bool {
	return p.RequiresAPIKey != nil && !*p.RequiresAPIKey && p.BaseURL != "" && p.Provider != ProviderAnthropic && p.Provider != ProviderDeepSeek
}
