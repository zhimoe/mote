package config

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultModelsDevURL is the upstream open model registry used for online catalog sync.
const DefaultModelsDevURL = "https://models.dev/api.json"

//go:embed models_catalog.json
var embeddedCatalogJSON []byte

// WireCompat describes endpoint-level wire dialect quirks separately from model capabilities.
type WireCompat struct {
	MaxTokensField           string `json:"max_tokens_field,omitempty"`
	ThinkingFormat           string `json:"thinking_format,omitempty"`
	RequiresReasoningContent bool   `json:"requires_reasoning_content,omitzero"`
	SupportsStore            bool   `json:"supports_store,omitzero"`
	SupportsDeveloperRole    bool   `json:"supports_developer_role,omitzero"`
	SupportsReasoningEffort  bool   `json:"supports_reasoning_effort,omitzero"`
}

// ModelLimits bounds token input and output windows for a model.
type ModelLimits struct {
	Context int `json:"context,omitzero"`
	Output  int `json:"output,omitzero"`
}

// CatalogCapabilities declares per-model modality and feature support.
type CatalogCapabilities struct {
	Inputs           []string `json:"inputs,omitempty"`
	Tools            bool     `json:"tools,omitzero"`
	Reasoning        bool     `json:"reasoning,omitzero"`
	Efforts          []string `json:"efforts,omitempty"`
	Temperature      bool     `json:"temperature,omitzero"`
	StructuredOutput bool     `json:"structured_output,omitzero"`
}

// HasVision reports whether the model accepts image input.
func (c CatalogCapabilities) HasVision() bool {
	return slices.Contains(c.Inputs, "image")
}

// ModelSpec is the unified per-model capability, limit, pricing, and wire-compat record.
type ModelSpec struct {
	ID           string              `json:"id"`
	Name         string              `json:"name,omitempty"`
	Limits       ModelLimits         `json:"limits,omitzero"`
	Cost         Prices              `json:"cost,omitzero"`
	Capabilities CatalogCapabilities `json:"capabilities,omitzero"`
	Compat       *WireCompat         `json:"compat,omitempty"`
}

// CatalogProvider groups built-in or synced models under one provider key.
type CatalogProvider struct {
	Name         string      `json:"name,omitempty"`
	API          string      `json:"api,omitempty"`
	BaseURL      string      `json:"base_url,omitempty"`
	EnvVars      []string    `json:"env_vars,omitempty"`
	DefaultModel string      `json:"default_model,omitempty"`
	Compat       WireCompat  `json:"compat,omitzero"`
	Models       []ModelSpec `json:"models,omitempty"`
}

// ModelCatalog is the unified offline/online model specification registry.
type ModelCatalog struct {
	SchemaVersion int                        `json:"schema_version,omitzero"`
	Source        string                     `json:"source,omitempty"`
	UpdatedAt     string                     `json:"updated_at,omitempty"`
	Providers     map[string]CatalogProvider `json:"providers,omitempty"`
}

var embeddedCatalogOnce = sync.OnceValue(func() ModelCatalog {
	var cat ModelCatalog
	if err := json.Unmarshal(embeddedCatalogJSON, &cat); err != nil {
		return ModelCatalog{SchemaVersion: 1, Providers: map[string]CatalogProvider{}}
	}
	if cat.Providers == nil {
		cat.Providers = map[string]CatalogProvider{}
	}
	return cat
})

var (
	catalogCacheMu   sync.RWMutex
	catalogCachePath string
	catalogCacheMod  time.Time
	catalogCacheVal  ModelCatalog
	catalogCacheSet  bool
)

// EmbeddedCatalog returns the built-in offline curated catalog (OpenAI, Claude, DeepSeek, Qwen, Gemini).
func EmbeddedCatalog() ModelCatalog {
	return cloneCatalog(embeddedCatalogOnce())
}

// CatalogCachePath returns the user-scoped cached catalog path refreshed from models.dev.
func CatalogCachePath() string {
	return filepath.Join(ConfigDir(), "models-catalog.json")
}

// LoadCatalog merges the embedded offline catalog with the locally refreshed models.dev cache (if any).
func LoadCatalog() ModelCatalog {
	cachePath := CatalogCachePath()
	info, err := os.Stat(cachePath)
	if err != nil {
		return embeddedCatalogOnce()
	}

	catalogCacheMu.RLock()
	if catalogCacheSet && catalogCachePath == cachePath && catalogCacheMod.Equal(info.ModTime()) {
		cached := catalogCacheVal
		catalogCacheMu.RUnlock()
		return cached
	}
	catalogCacheMu.RUnlock()

	merged := EmbeddedCatalog()
	if data, readErr := os.ReadFile(cachePath); readErr == nil {
		var overlay ModelCatalog
		if unmarshalErr := json.Unmarshal(data, &overlay); unmarshalErr == nil {
			mergeCatalogInto(&merged, overlay)
		}
	}

	catalogCacheMu.Lock()
	catalogCachePath = cachePath
	catalogCacheMod = info.ModTime()
	catalogCacheVal = merged
	catalogCacheSet = true
	catalogCacheMu.Unlock()
	return merged
}

func invalidateCatalogCache() {
	catalogCacheMu.Lock()
	catalogCacheSet = false
	catalogCacheMu.Unlock()
}

func cloneCatalog(src ModelCatalog) ModelCatalog {
	out := ModelCatalog{
		SchemaVersion: src.SchemaVersion,
		Source:        src.Source,
		UpdatedAt:     src.UpdatedAt,
		Providers:     make(map[string]CatalogProvider, len(src.Providers)),
	}
	for pid, prov := range src.Providers {
		cp := prov
		cp.EnvVars = slices.Clone(prov.EnvVars)
		cp.Models = make([]ModelSpec, len(prov.Models))
		for i, m := range prov.Models {
			cm := m
			cm.Capabilities.Inputs = slices.Clone(m.Capabilities.Inputs)
			cm.Capabilities.Efforts = slices.Clone(m.Capabilities.Efforts)
			if m.Compat != nil {
				cc := *m.Compat
				cm.Compat = &cc
			}
			cp.Models[i] = cm
		}
		out.Providers[pid] = cp
	}
	return out
}

func mergeCatalogInto(base *ModelCatalog, overlay ModelCatalog) {
	if base.Providers == nil {
		base.Providers = map[string]CatalogProvider{}
	}
	for pid, oprov := range overlay.Providers {
		key := canonicalCatalogProvider(pid)
		bprov, exists := base.Providers[key]
		if !exists {
			base.Providers[key] = oprov
			continue
		}
		bprov.Name = cmp.Or(bprov.Name, oprov.Name)
		bprov.API = cmp.Or(bprov.API, oprov.API)
		bprov.BaseURL = cmp.Or(bprov.BaseURL, oprov.BaseURL)
		bprov.DefaultModel = cmp.Or(bprov.DefaultModel, oprov.DefaultModel)
		if len(bprov.EnvVars) == 0 {
			bprov.EnvVars = slices.Clone(oprov.EnvVars)
		}
		indexByID := make(map[string]int, len(bprov.Models))
		for i, m := range bprov.Models {
			indexByID[strings.ToLower(m.ID)] = i
		}
		for _, om := range oprov.Models {
			low := strings.ToLower(om.ID)
			if idx, ok := indexByID[low]; ok {
				// Preserve curated offline fields when upstream omits them; prefer fresher upstream limits/cost when non-zero.
				cur := bprov.Models[idx]
				if om.Limits.Context > 0 {
					cur.Limits.Context = om.Limits.Context
				}
				if om.Limits.Output > 0 {
					cur.Limits.Output = om.Limits.Output
				}
				if om.Cost.Input > 0 || om.Cost.Output > 0 {
					cur.Cost = om.Cost
				}
				if len(om.Capabilities.Inputs) > 0 {
					cur.Capabilities.Inputs = slices.Clone(om.Capabilities.Inputs)
				}
				if len(om.Capabilities.Efforts) > 0 {
					cur.Capabilities.Efforts = slices.Clone(om.Capabilities.Efforts)
				}
				bprov.Models[idx] = cur
			} else {
				indexByID[low] = len(bprov.Models)
				bprov.Models = append(bprov.Models, om)
			}
		}
		base.Providers[key] = bprov
	}
	if overlay.UpdatedAt != "" {
		base.UpdatedAt = overlay.UpdatedAt
	}
}

func canonicalCatalogProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "responses", "openai-responses", "openai-completions":
		return "openai"
	case "google", "google-generative-ai":
		return "gemini"
	case "dashscope", "alibaba", "alibaba-cn":
		return "qwen"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

func normalizeModelLookupID(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if before, _, ok := strings.Cut(m, "["); ok {
		m = strings.TrimSpace(before)
	}
	if _, after, ok := strings.Cut(m, "/"); ok && after != "" {
		m = strings.TrimSpace(after)
	}
	return m
}

func matchModelInProvider(prov CatalogProvider, normModel string) (ModelSpec, WireCompat, bool) {
	// 1. Exact ID match
	for _, m := range prov.Models {
		if strings.ToLower(m.ID) == normModel {
			compat := prov.Compat
			if m.Compat != nil {
				compat = *m.Compat
			}
			return m, compat, true
		}
	}
	// 2. Longest prefix match for dated/suffixed variants (e.g. "deepseek-flash-2026", "qwen3-coder-plus-latest")
	bestIdx := -1
	bestLen := 0
	for i, m := range prov.Models {
		id := strings.ToLower(m.ID)
		if len(id) > bestLen && strings.HasPrefix(normModel, id) {
			rest := normModel[len(id):]
			if rest == "" || rest[0] == '-' || rest[0] == ':' || rest[0] == '@' {
				bestIdx = i
				bestLen = len(id)
			}
		}
	}
	if bestIdx >= 0 {
		m := prov.Models[bestIdx]
		compat := prov.Compat
		if m.Compat != nil {
			compat = *m.Compat
		}
		return m, compat, true
	}
	return ModelSpec{}, WireCompat{}, false
}

// LookupModelSpec resolves per-model capabilities, limits, pricing, and wire-compat
// from the merged catalog (online cache overlaid on embedded offline catalog).
func LookupModelSpec(provider, model string) (ModelSpec, WireCompat, bool) {
	normModel := normalizeModelLookupID(model)
	if normModel == "" {
		return ModelSpec{}, WireCompat{}, false
	}
	cat := LoadCatalog()
	if provKey := canonicalCatalogProvider(provider); provKey != "" {
		if prov, ok := cat.Providers[provKey]; ok {
			if spec, compat, found := matchModelInProvider(prov, normModel); found {
				return spec, compat, true
			}
		}
	}
	// Cross-provider lookup for OpenAI-compatible gateways / proxies serving mainstream models.
	for _, pid := range []string{"deepseek", "openai", "anthropic", "qwen", "gemini"} {
		if prov, ok := cat.Providers[pid]; ok {
			if spec, compat, found := matchModelInProvider(prov, normModel); found {
				return spec, compat, true
			}
		}
	}
	for _, prov := range cat.Providers {
		if spec, compat, found := matchModelInProvider(prov, normModel); found {
			return spec, compat, true
		}
	}
	return ModelSpec{}, WireCompat{}, false
}

// ParseModelsDevCatalog converts a models.dev /api.json payload into the unified ModelCatalog format.
func ParseModelsDevCatalog(raw []byte) (ModelCatalog, int, error) {
	var upstream map[string]struct {
		Name   string   `json:"name"`
		API    string   `json:"api"`
		Env    []string `json:"env"`
		Models map[string]struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Reasoning   bool   `json:"reasoning"`
			ToolCall    bool   `json:"tool_call"`
			Temperature *bool  `json:"temperature"`
			Modalities  struct {
				Input []string `json:"input"`
			} `json:"modalities"`
			Limit struct {
				Context int `json:"context"`
				Output  int `json:"output"`
			} `json:"limit"`
			Cost struct {
				Input      float64 `json:"input"`
				Output     float64 `json:"output"`
				CacheRead  float64 `json:"cache_read"`
				CacheWrite float64 `json:"cache_write"`
			} `json:"cost"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &upstream); err != nil {
		return ModelCatalog{}, 0, fmt.Errorf("decode models.dev catalog: %w", err)
	}
	cat := ModelCatalog{
		SchemaVersion: 1,
		Source:        "models.dev",
		UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
		Providers:     make(map[string]CatalogProvider),
	}
	totalModels := 0
	for rawPID, up := range upstream {
		pid := canonicalCatalogProvider(rawPID)
		if pid == "" || len(up.Models) == 0 {
			continue
		}
		prov := cat.Providers[pid]
		prov.Name = cmp.Or(prov.Name, up.Name, pid)
		prov.BaseURL = cmp.Or(prov.BaseURL, up.API)
		if len(prov.EnvVars) == 0 {
			prov.EnvVars = slices.Clone(up.Env)
		}
		for mid, um := range up.Models {
			id := cmp.Or(strings.TrimSpace(um.ID), strings.TrimSpace(mid))
			if id == "" {
				continue
			}
			inputs := slices.Clone(um.Modalities.Input)
			if len(inputs) == 0 {
				inputs = []string{"text"}
			}
			temp := true
			if um.Temperature != nil {
				temp = *um.Temperature
			}
			prov.Models = append(prov.Models, ModelSpec{
				ID:   id,
				Name: cmp.Or(um.Name, id),
				Limits: ModelLimits{
					Context: um.Limit.Context,
					Output:  um.Limit.Output,
				},
				Cost: Prices{
					Input:      um.Cost.Input,
					Output:     um.Cost.Output,
					CacheRead:  um.Cost.CacheRead,
					CacheWrite: um.Cost.CacheWrite,
				},
				Capabilities: CatalogCapabilities{
					Inputs:           inputs,
					Tools:            um.ToolCall,
					Reasoning:        um.Reasoning,
					Temperature:      temp,
					StructuredOutput: pid == "openai" || pid == "gemini" || pid == "qwen",
				},
			})
			totalModels++
		}
		cat.Providers[pid] = prov
	}
	return cat, totalModels, nil
}

// RefreshModelCatalog fetches the upstream models.dev catalog, merges it over
// the curated offline catalog, and writes the result atomically to CatalogCachePath.
func RefreshModelCatalog(ctx context.Context, sourceURL string, client *http.Client) (int, error) {
	target := cmp.Or(strings.TrimSpace(sourceURL), DefaultModelsDevURL)
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fetch model catalog %s: %w", target, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("fetch model catalog %s: HTTP %d", target, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 0, err
	}
	parsed, count, err := ParseModelsDevCatalog(raw)
	if err != nil {
		return 0, err
	}
	merged := EmbeddedCatalog()
	mergeCatalogInto(&merged, parsed)
	merged.Source = "offline-curated+models.dev"
	merged.UpdatedAt = parsed.UpdatedAt

	encoded, err := json.Marshal(merged)
	if err != nil {
		return 0, err
	}
	cachePath := CatalogCachePath()
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		return 0, err
	}
	tmp := cachePath + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, cachePath); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	invalidateCatalogCache()
	return count, nil
}

// IsLoopbackURL reports whether rawURL targets localhost or a loopback IP.
func IsLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
