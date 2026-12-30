package config

import "strings"

// Nil flags use catalog/provider defaults. Compatible servers can override individual flags.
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
	spec, _, found := LookupModelSpec(string(p.Provider), model)

	if c.Vision == nil {
		if found {
			c.Vision = new(spec.Capabilities.HasVision())
		} else {
			// Tri-state permissive pass-through for unknown/new models: never hard-block locally.
			c.Vision = new(true)
		}
	}
	if c.Tools == nil {
		if found {
			c.Tools = new(spec.Capabilities.Tools)
		} else {
			c.Tools = new(true)
		}
	}
	if c.Structured == nil {
		if found {
			c.Structured = new(spec.Capabilities.StructuredOutput)
		} else {
			c.Structured = new(p.Provider == ProviderOpenAI || p.Provider == ProviderResponses || p.Provider == ProviderGemini || p.Provider == ProviderQwen || p.Provider == "")
		}
	}
	if c.Reasoning == nil {
		if found {
			c.Reasoning = new(spec.Capabilities.Reasoning)
		} else {
			c.Reasoning = new(true)
		}
	}
	if c.Temperature == nil {
		if found {
			c.Temperature = new(spec.Capabilities.Temperature)
		} else {
			m := strings.ToLower(strings.TrimSpace(model))
			fixedTemp := strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") ||
				strings.HasPrefix(m, "o4") || strings.HasPrefix(m, "gpt-5") ||
				strings.HasPrefix(m, "gpt-6")
			c.Temperature = new(!fixedTemp)
		}
	}
	return c
}

// WireCompatFor resolves the endpoint wire dialect for model from the unified catalog.
func (p ProviderProfile) WireCompatFor(model string) WireCompat {
	if _, compat, ok := LookupModelSpec(string(p.Provider), model); ok {
		return compat
	}
	if prov, ok := LoadCatalog().Providers[canonicalCatalogProvider(string(p.Provider))]; ok {
		return prov.Compat
	}
	return WireCompat{MaxTokensField: "max_tokens"}
}
