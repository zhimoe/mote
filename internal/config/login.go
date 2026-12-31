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
	"regexp"
	"slices"
	"strings"
)

var providerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// WireProtocolOption describes one supported wire protocol for custom providers.
type WireProtocolOption struct {
	Kind  ProviderType
	ID    string
	Label string
}

// WireProtocols lists the four supported wire protocols for custom providers.
var WireProtocols = []WireProtocolOption{
	{Kind: ProviderOpenAI, ID: "openai-completions", Label: "OpenAI Chat Completions"},
	{Kind: ProviderResponses, ID: "openai-responses", Label: "OpenAI Responses"},
	{Kind: ProviderAnthropic, ID: "anthropic-messages", Label: "Anthropic Messages"},
	{Kind: ProviderGemini, ID: "google-generative-ai", Label: "Google Gemini"},
}

// ParseWireProtocol normalizes a user-provided wire protocol identifier.
func ParseWireProtocol(raw string) (ProviderType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "1", "openai", "openai-completions", "openai_chat", "chat":
		return ProviderOpenAI, true
	case "2", "responses", "openai-responses", "openai_responses":
		return ProviderResponses, true
	case "3", "anthropic", "anthropic-messages":
		return ProviderAnthropic, true
	case "4", "gemini", "google", "google-generative-ai":
		return ProviderGemini, true
	default:
		return "", false
	}
}

// LoginSpec describes one provider login saved by `mote login` or the TUI
// `/login` wizard. Provider is the profile/credential key, Kind selects the
// wire adapter, and ReasoningEffort is normalized to a thinking level.
type LoginSpec struct {
	Provider        string
	Kind            ProviderType
	BaseURL         string
	Model           string
	APIKey          string
	ReasoningEffort string
	ContextWindow   int
	MaxTokens       int
	Vision          *bool
	Reasoning       *bool
	Keyless         bool
}

// Normalize fills defaults and validates a login specification. Built-in
// providers use the catalog base URL and model; custom providers must supply
// provider name, wire protocol (kind), base URL, model ID, and API key (unless
// targeting a local loopback endpoint or explicitly marked Keyless).
func (s *LoginSpec) Normalize() error {
	s.Provider = strings.ToLower(cleanField(s.Provider))
	s.BaseURL = cleanField(s.BaseURL)
	s.Model = cleanField(s.Model)
	s.APIKey = cleanField(s.APIKey)
	s.ReasoningEffort = NormalizeThinkingLevel(s.ReasoningEffort)

	if s.Provider == "" {
		return fmt.Errorf("provider name is required")
	}
	if !providerNamePattern.MatchString(s.Provider) {
		return fmt.Errorf("provider %q must use lowercase letters, digits, dot, dash, or underscore", s.Provider)
	}
	info, builtin := ProviderInfo(ProviderType(s.Provider))
	if builtin {
		s.Kind = info.ID
		s.BaseURL = cmp.Or(s.BaseURL, info.DefaultURL)
		s.Model = cmp.Or(s.Model, info.DefaultModel)
		if s.APIKey == "" {
			s.APIKey = strings.TrimSpace(os.Getenv(info.EnvVar))
		}
		if s.APIKey == "" {
			return fmt.Errorf("API key is required for %s (or set %s)", info.DisplayName, info.EnvVar)
		}
	} else {
		if s.Kind == "" || s.Kind == ProviderType(s.Provider) {
			s.Kind = ProviderOpenAI
		} else if parsed, ok := ParseWireProtocol(string(s.Kind)); ok {
			s.Kind = parsed
		} else {
			return fmt.Errorf("unsupported wire protocol %q (use openai, responses, anthropic, or gemini)", s.Kind)
		}
	}
	if s.Model == "" {
		return fmt.Errorf("model id is required")
	}
	if s.BaseURL == "" {
		return fmt.Errorf("base URL is required")
	}
	u, err := url.Parse(s.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("base URL %q must be an http(s) URL", s.BaseURL)
	}
	if !builtin {
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !IsLoopbackURL(s.BaseURL)) {
			return fmt.Errorf("base URL %q must use HTTPS or loopback HTTP without credentials, query, or fragment", s.BaseURL)
		}
		if s.APIKey == "" && !s.Keyless && !IsLoopbackURL(s.BaseURL) {
			return fmt.Errorf("API key is required for remote custom provider %q (set keyless=true or use localhost for keyless endpoints)", s.Provider)
		}
	}
	if s.ContextWindow < 0 {
		return fmt.Errorf("context_window must be non-negative")
	}
	if s.MaxTokens < 0 {
		return fmt.Errorf("max_tokens must be non-negative")
	}
	if spec, _, ok := LookupModelSpec(string(s.Kind), s.Model); ok {
		if s.ContextWindow == 0 && spec.Limits.Context > 0 {
			s.ContextWindow = spec.Limits.Context
		}
		if s.MaxTokens == 0 && spec.Limits.Output > 0 {
			s.MaxTokens = spec.Limits.Output
		}
	}
	if s.Kind == ProviderAnthropic && s.ReasoningEffort != "" {
		return fmt.Errorf("Anthropic uses thinking_budget; reasoning_effort is not supported")
	}
	return nil
}

// BuildProfile constructs the persisted ProviderProfile for a normalized LoginSpec.
func (s LoginSpec) BuildProfile(existing *ProviderProfile) ProviderProfile {
	var prof ProviderProfile
	if existing != nil {
		prof = *existing
	}
	prof.Provider = s.Kind
	prof.BaseURL = s.BaseURL
	prof.Model = s.Model
	prof.ReasoningEffort = s.ReasoningEffort

	info, builtin := ProviderInfo(ProviderType(s.Provider))
	if builtin {
		prof.APIKeyEnv = info.EnvVar
		prof.RequiresAPIKey = nil
	} else if s.APIKey == "" && (s.Keyless || IsLoopbackURL(s.BaseURL)) {
		prof.RequiresAPIKey = new(false)
	} else {
		prof.RequiresAPIKey = nil
	}

	if s.ContextWindow > 0 {
		prof.ContextWindow = s.ContextWindow
	}
	if s.MaxTokens > 0 {
		prof.MaxTokens = s.MaxTokens
	}
	if s.Vision != nil || s.Reasoning != nil {
		var caps ModelCapabilities
		if prof.Capabilities != nil {
			caps = *prof.Capabilities
		}
		if s.Vision != nil {
			caps.Vision = new(*s.Vision)
		}
		if s.Reasoning != nil {
			caps.Reasoning = new(*s.Reasoning)
		}
		prof.Capabilities = &caps
	}
	if catalogSpec, _, ok := LookupModelSpec(string(s.Kind), s.Model); ok {
		if prof.ContextWindow <= 0 && catalogSpec.Limits.Context > 0 {
			prof.ContextWindow = catalogSpec.Limits.Context
		}
		if prof.MaxTokens <= 0 && catalogSpec.Limits.Output > 0 {
			prof.MaxTokens = catalogSpec.Limits.Output
		}
	}
	if prof.MaxTokens <= 0 {
		if builtin && info.ID == ProviderDeepSeek {
			prof.MaxTokens = 65536
		} else {
			prof.MaxTokens = 16384
		}
	}
	if prof.ContextWindow <= 0 {
		prof.ContextWindow = 128000
	}
	if !builtin {
		if prof.Capabilities == nil {
			prof.Capabilities = &ModelCapabilities{
				Vision:    new(true),
				Reasoning: new(false),
			}
		}
		if prof.Prices == nil {
			prof.Prices = &Prices{}
		}
	}
	return prof
}

// SaveGlobalProviderProfile atomically updates profiles[provider] (and optionally
// default_provider) inside ~/.config/mote/config.json while preserving all other fields.
func SaveGlobalProviderProfile(provider string, prof ProviderProfile, setDefault bool) error {
	path := GlobalConfigPath()
	root, err := loadRawGlobalConfig(path)
	if err != nil {
		return err
	}
	profiles := map[string]ProviderProfile{}
	if rawProfs, ok := root["profiles"]; ok {
		if err := json.Unmarshal(rawProfs, &profiles); err != nil {
			return fmt.Errorf("parse profiles in %s: %w", path, err)
		}
	}
	profiles[provider] = prof
	encodedProfs, err := json.Marshal(profiles)
	if err != nil {
		return fmt.Errorf("marshal profiles: %w", err)
	}
	root["profiles"] = encodedProfs
	if setDefault {
		encodedDef, err := json.Marshal(provider)
		if err != nil {
			return fmt.Errorf("marshal default_provider: %w", err)
		}
		root["default_provider"] = encodedDef
	}
	return writeRawGlobalConfig(path, root)
}

// SaveGlobalDefaultProvider atomically updates default_provider in ~/.config/mote/config.json.
func SaveGlobalDefaultProvider(provider ProviderType) error {
	path := GlobalConfigPath()
	root, err := loadRawGlobalConfig(path)
	if err != nil {
		return err
	}
	if provider == "" {
		delete(root, "default_provider")
	} else {
		encodedDef, err := json.Marshal(string(provider))
		if err != nil {
			return fmt.Errorf("marshal default_provider: %w", err)
		}
		root["default_provider"] = encodedDef
	}
	return writeRawGlobalConfig(path, root)
}

func loadRawGlobalConfig(path string) (map[string]jsontext.Value, error) {
	root := make(map[string]jsontext.Value)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return root, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return root, nil
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return root, nil
}

func writeRawGlobalConfig(path string, root map[string]jsontext.Value) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	data, err := json.Marshal(root, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	cleanup = false
	return nil
}

// SaveProviderLogin normalizes spec, writes the provider profile & default_provider
// into ~/.config/mote/config.json, and stores only the API key (when present) into
// ~/.config/mote/credentials.json (0600).
func SaveProviderLogin(spec LoginSpec) (*ProviderProfile, error) {
	if err := spec.Normalize(); err != nil {
		return nil, err
	}

	var existing *ProviderProfile
	if rawRoot, err := loadRawGlobalConfig(GlobalConfigPath()); err == nil {
		if rawProfs, ok := rawRoot["profiles"]; ok {
			var profs map[string]ProviderProfile
			if json.Unmarshal(rawProfs, &profs) == nil {
				if p, ok := profs[spec.Provider]; ok {
					existing = &p
				}
			}
		}
	}
	prof := spec.BuildProfile(existing)
	if err := SaveGlobalProviderProfile(spec.Provider, prof, true); err != nil {
		return nil, err
	}

	creds, err := LoadCredentials()
	if err != nil {
		return nil, err
	}
	if spec.APIKey != "" {
		creds.Providers[spec.Provider] = ProviderCredential{APIKey: spec.APIKey}
		if err := SaveCredentials(creds); err != nil {
			return nil, err
		}
	} else if _, ok := creds.Providers[spec.Provider]; ok {
		delete(creds.Providers, spec.Provider)
		if err := SaveCredentials(creds); err != nil {
			return nil, err
		}
	}
	return &prof, nil
}

// ApplyLogin updates the in-memory config so a freshly saved login takes
// effect without a restart.
func (c *Config) ApplyLogin(spec LoginSpec, prof ProviderProfile) {
	if c.Profiles == nil {
		c.Profiles = make(map[string]ProviderProfile)
	}
	c.Profiles[spec.Provider] = prof
	c.DefaultProvider = ProviderType(spec.Provider)
}

// ThinkingLevelsFor lists the reasoning levels meaningful for a provider/model.
// An empty result means the model has no adjustable thinking level.
func ThinkingLevelsFor(kind ProviderType, model string) []string {
	if spec, _, ok := LookupModelSpec(string(kind), model); ok {
		if len(spec.Capabilities.Efforts) > 0 {
			return slices.Clone(spec.Capabilities.Efforts)
		}
		// Explicitly known catalog model with no request-level efforts (e.g. deepseek-chat, gpt-4.1, claude-*).
		return nil
	}
	m := strings.ToLower(model)
	switch kind {
	case ProviderDeepSeek:
		switch {
		case strings.Contains(m, "v4-pro"):
			return []string{"off", "high", "max"}
		case strings.Contains(m, "flash"):
			return []string{"off", "low", "high", "max"}
		default:
			return nil
		}
	case ProviderOpenAI, ProviderResponses:
		if strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") ||
			strings.HasPrefix(m, "o4") || strings.HasPrefix(m, "gpt-5") ||
			strings.HasPrefix(m, "gpt-6") {
			return []string{"low", "medium", "high"}
		}
		return nil
	default:
		return nil
	}
}

// NormalizeThinkingLevel canonicalizes a thinking level.
func NormalizeThinkingLevel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "default":
		return ""
	case "none", "off", "disabled":
		return "off"
	case "minimal", "min":
		return "minimal"
	case "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// ClampThinkingLevel moves level to the nearest supported level for
// kind/model. An empty level stays empty (provider default); a model with no
// adjustable level also clears it.
func ClampThinkingLevel(kind ProviderType, model, level string) string {
	level = NormalizeThinkingLevel(level)
	if level == "" {
		return ""
	}
	levels := ThinkingLevelsFor(kind, model)
	if len(levels) == 0 {
		switch kind {
		case ProviderDeepSeek, ProviderOpenAI, ProviderAnthropic, ProviderResponses, ProviderGemini:
			return ""
		default:
			// Custom OpenAI-compatible endpoints may expose their own
			// reasoning models; keep the explicit effort.
			return level
		}
	}
	for _, candidate := range levels {
		if candidate == level {
			return level
		}
	}
	order := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	start := slices.Index(order, level)
	if start < 0 {
		return levels[0]
	}
	for i := start; i < len(order); i++ {
		if slices.Contains(levels, order[i]) {
			return order[i]
		}
	}
	for i := start - 1; i >= 0; i-- {
		if slices.Contains(levels, order[i]) {
			return order[i]
		}
	}
	return levels[0]
}

// ValidThinkingLevel reports whether level is selectable for kind/model.
func ValidThinkingLevel(kind ProviderType, model, level string) bool {
	level = NormalizeThinkingLevel(level)
	if level == "" {
		return true
	}
	return slices.Contains(ThinkingLevelsFor(kind, model), level)
}

func cleanField(s string) string {
	s = strings.TrimSpace(s)
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}
