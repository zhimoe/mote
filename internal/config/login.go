package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

var providerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// LoginSpec describes one provider credential saved by `mote login` or the TUI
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
	if s.Kind == "" {
		s.Kind = ProviderType(s.Provider)
	}
	_, builtin := ProviderInfo(ProviderType(s.Provider))
	if info, ok := ProviderInfo(ProviderType(s.Provider)); ok {
		s.Kind = info.ID
		s.BaseURL = cmpOr(s.BaseURL, info.DefaultURL)
		s.Model = cmpOr(s.Model, info.DefaultModel)
		if s.APIKey == "" {
			s.APIKey = strings.TrimSpace(os.Getenv(info.EnvVar))
		}
		if s.APIKey == "" {
			return fmt.Errorf("API key is required for %s (or set %s)", info.DisplayName, info.EnvVar)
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
	if !builtin && s.APIKey == "" && !s.Keyless && !IsLoopbackURL(s.BaseURL) {
		return fmt.Errorf("API key is required for remote custom provider %q (set keyless=true or use localhost for keyless endpoints)", s.Provider)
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

// SaveProviderLogin normalizes spec, atomically stores it in credentials.json,
// and makes it the default provider.
func SaveProviderLogin(spec LoginSpec) (*ProviderCredential, error) {
	if err := spec.Normalize(); err != nil {
		return nil, err
	}
	creds, err := LoadCredentials()
	if err != nil {
		return nil, err
	}
	entry := ProviderCredential{
		APIKey:          spec.APIKey,
		BaseURL:         spec.BaseURL,
		Model:           spec.Model,
		ReasoningEffort: spec.ReasoningEffort,
	}
	if _, builtin := ProviderInfo(ProviderType(spec.Provider)); !builtin && spec.APIKey == "" {
		noKey := false
		entry.RequiresAPIKey = &noKey
	}
	creds.Providers[spec.Provider] = entry
	creds.DefaultProvider = ProviderType(spec.Provider)
	if err := SaveCredentials(creds); err != nil {
		return nil, err
	}
	return &entry, nil
}

// ApplyLogin updates the in-memory config so a freshly saved credential takes
// effect without a restart.
func (c *Config) ApplyLogin(spec LoginSpec, entry ProviderCredential) {
	prof := c.Profiles[spec.Provider]
	prof.Provider = spec.Kind
	prof.BaseURL = spec.BaseURL
	prof.Model = spec.Model
	prof.ReasoningEffort = spec.ReasoningEffort
	prof.RequiresAPIKey = entry.RequiresAPIKey
	if info, ok := ProviderInfo(ProviderType(spec.Provider)); ok {
		prof.APIKeyEnv = info.EnvVar
		prof.RequiresAPIKey = nil
	}
	if spec.ContextWindow > 0 {
		prof.ContextWindow = spec.ContextWindow
	}
	if spec.MaxTokens > 0 {
		prof.MaxTokens = spec.MaxTokens
	}
	if spec.Vision != nil || spec.Reasoning != nil {
		var caps ModelCapabilities
		if prof.Capabilities != nil {
			caps = *prof.Capabilities
		}
		if spec.Vision != nil {
			caps.Vision = new(*spec.Vision)
		}
		if spec.Reasoning != nil {
			caps.Reasoning = new(*spec.Reasoning)
		}
		prof.Capabilities = &caps
	}
	if catalogSpec, _, ok := LookupModelSpec(string(spec.Kind), spec.Model); ok {
		if prof.ContextWindow <= 0 && catalogSpec.Limits.Context > 0 {
			prof.ContextWindow = catalogSpec.Limits.Context
		}
		if prof.MaxTokens <= 0 && catalogSpec.Limits.Output > 0 {
			prof.MaxTokens = catalogSpec.Limits.Output
		}
	}
	if prof.MaxTokens <= 0 {
		prof.MaxTokens = 16384
	}
	if prof.ContextWindow <= 0 {
		prof.ContextWindow = 128000
	}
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
	start := -1
	for i, candidate := range order {
		if candidate == level {
			start = i
			break
		}
	}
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
	for _, candidate := range ThinkingLevelsFor(kind, model) {
		if candidate == level {
			return true
		}
	}
	return false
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

func cmpOr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
