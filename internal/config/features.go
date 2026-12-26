package config

import "strings"

// Nil flags use provider defaults. Compatible servers can override individual flags.
type ModelCapabilities struct {
	Vision      *bool `json:"vision,omitempty"`
	Tools       *bool `json:"tools,omitempty"`
	Structured  *bool `json:"structured_output,omitempty"`
	Reasoning   *bool `json:"reasoning,omitempty"`
	Temperature *bool `json:"temperature,omitempty"`
}

func (p ProviderProfile) Features(model string) ModelCapabilities {
	var c ModelCapabilities
	if p.Capabilities != nil {
		c = *p.Capabilities
	}
	if c.Vision == nil {
		c.Vision = new(p.Provider != ProviderDeepSeek)
	}
	if c.Tools == nil {
		c.Tools = new(true)
	}
	if c.Structured == nil {
		c.Structured = new(p.Provider == ProviderOpenAI || p.Provider == "responses" || p.Provider == "gemini" || p.Provider == "")
	}
	if c.Reasoning == nil {
		c.Reasoning = new(true)
	}
	if c.Temperature == nil {
		m := strings.ToLower(strings.TrimSpace(model))
		fixedTemp := strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") ||
			strings.HasPrefix(m, "o4") || strings.HasPrefix(m, "gpt-5") ||
			strings.HasPrefix(m, "gpt-6")
		c.Temperature = new(!fixedTemp)
	}
	return c
}
