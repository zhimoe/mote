package runtime

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/version"
	"github.com/zhimoe/mote/internal/workspace"
)

// ProtocolVersion is the Desktop Host API contract version.
const ProtocolVersion = 1

// CapabilitySurface identifies the transport surface whose capabilities are reported.
type CapabilitySurface string

const (
	CapabilitySurfaceHTTP CapabilitySurface = "http"
	CapabilitySurfaceRPC  CapabilitySurface = "rpc"
)

// CapabilitiesLimits exposes key server/runtime bounds for host clients.
type CapabilitiesLimits struct {
	MaxImages           int `json:"max_images"`
	MaxUploadBytes      int `json:"max_upload_bytes"`
	MaxSessionArtifacts int `json:"max_session_artifacts"`
	MaxFileBytes        int `json:"max_file_bytes"`
	EventRingSize       int `json:"event_ring_size"`
	EventPersistLimit   int `json:"event_persist_limit"`
}

// CapabilitiesReport describes the live runtime capabilities for host negotiation.
type CapabilitiesReport struct {
	ProtocolVersion  int                `json:"protocol_version"`
	Name             string             `json:"name"`
	Version          string             `json:"version"`
	Workspace        string             `json:"workspace"`
	TrustedWorkspace bool               `json:"trusted_workspace"`
	Provider         string             `json:"provider"`
	Model            string             `json:"model"`
	ThinkingLevel    string             `json:"thinking_level,omitempty"`
	ApprovalMode     string             `json:"approval_mode"`
	Sandbox          sandbox.Status     `json:"sandbox"`
	Features         []string           `json:"features"`
	Limits           CapabilitiesLimits `json:"limits"`
}

// ModelInfo describes one selectable model without exposing credentials.
type ModelInfo struct {
	Capabilities   config.ModelCapabilities `json:"capabilities"`
	ID             string                   `json:"id"`
	ContextWindow  int                      `json:"context_window,omitzero"`
	ThinkingLevels []string                 `json:"thinking_levels,omitempty"`
	Prices         *config.Prices           `json:"prices_per_million,omitempty"`
}

// ProviderCatalogItem describes one configured or built-in provider (redacted).
type ProviderCatalogItem struct {
	ID           string      `json:"id"`
	DisplayName  string      `json:"display_name,omitempty"`
	Kind         string      `json:"kind"`
	BaseURL      string      `json:"base_url,omitempty"`
	Configured   bool        `json:"configured"`
	Keyless      bool        `json:"keyless,omitzero"`
	DefaultModel string      `json:"default_model,omitempty"`
	Models       []ModelInfo `json:"models"`
}

// ActiveModelInfo summarizes the active provider, model, and thinking level.
type ActiveModelInfo struct {
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	ThinkingLevel string `json:"thinking_level,omitempty"`
}

// ModelsReport lists active selection and all available providers/models without secrets.
type ModelsReport struct {
	Active    ActiveModelInfo       `json:"active"`
	Providers []ProviderCatalogItem `json:"providers"`
}

// Capabilities returns the runtime's versioned capabilities for desktop hosts.
// Features are scoped to surface because capabilities such as audit.stream are
// provided by the transport rather than the runtime.
func (r *Runtime) Capabilities(surface CapabilitySurface) CapabilitiesReport {
	r.mu.RLock()
	cfg := r.Config
	trusted := r.Trusted
	r.mu.RUnlock()

	prov, model := r.engine.ActiveModel()
	features := []string{
		"streaming",
		"thinking",
		"approvals",
		"ask.structured",
		"plan",
		"goal",
		"goal.recovery",
		"interactions.pending",
		"steer",
		"followup",
		"queue",
		"compact",
		"fork",
		"rewind",
		"rewind.preview",
		"diff.session",
		"sessions.search",
		"sessions.rename",
		"sessions.delete",
		"sessions.export",
		"models.list",
		"usage",
	}
	if surface == CapabilitySurfaceRPC {
		features = append(features, "audit.stream")
	}
	features = append(features,
		"images",
		"mcp",
		"skills",
		"plugins",
		"subagents",
	)
	if r.filesEnabled {
		features = append(features, "files.artifacts")
	}

	return CapabilitiesReport{
		ProtocolVersion:  ProtocolVersion,
		Name:             "mote",
		Version:          version.Version,
		Workspace:        cfg.Workspace,
		TrustedWorkspace: trusted,
		Provider:         prov,
		Model:            model,
		ThinkingLevel:    r.ThinkingLevel(""),
		ApprovalMode:     r.Policy.Mode(),
		Sandbox:          r.Sandbox.Probe(),
		Features:         features,
		Limits: CapabilitiesLimits{
			MaxImages:           4,
			MaxUploadBytes:      cfg.Files.MaxUploadBytes,
			MaxSessionArtifacts: cfg.Files.MaxSessionArtifacts,
			MaxFileBytes:        workspace.MaxFileBytes,
			EventRingSize:       512,
			EventPersistLimit:   8192,
		},
	}
}

// ThinkingLevel returns the effective reasoning effort for sessionID (or active default).
func (r *Runtime) ThinkingLevel(sessionID string) string {
	prov, model := r.engine.SessionModel(sessionID)
	r.mu.RLock()
	prof := r.Config.Profiles[prov]
	r.mu.RUnlock()
	kind := prof.Provider
	if kind == "" {
		kind = config.ProviderType(prov)
	}
	level := r.engine.SessionThinkingLevel(sessionID)
	if level == "" {
		level = prof.ReasoningEffort
	}
	return config.ClampThinkingLevel(kind, model, level)
}

// ModelsCatalog returns redacted provider/model metadata for model pickers.
func (r *Runtime) ModelsCatalog(sessionID string) ModelsReport {
	r.mu.RLock()
	cfg := r.Config
	cfg.Profiles = maps.Clone(r.Config.Profiles)
	var creds *config.Credentials
	if r.Credentials != nil {
		creds = &config.Credentials{
			DefaultProvider: r.Credentials.DefaultProvider,
			Providers:       maps.Clone(r.Credentials.Providers),
		}
	}
	r.mu.RUnlock()

	activeProv, activeModel := r.engine.SessionModel(sessionID)
	names := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		names = append(names, name)
	}
	slices.Sort(names)

	providers := make([]ProviderCatalogItem, 0, len(names))
	for _, name := range names {
		prof := cfg.Profiles[name]
		kind := prof.Provider
		if kind == "" {
			kind = config.ProviderType(name)
		}
		info, isBuiltin := config.ProviderInfo(kind)
		modelIDs := make([]string, 0, len(info.Models)+1)
		if prof.Model != "" {
			modelIDs = append(modelIDs, prof.Model)
		}
		if isBuiltin {
			for _, m := range info.Models {
				if !slices.Contains(modelIDs, m) {
					modelIDs = append(modelIDs, m)
				}
			}
		}
		models := make([]ModelInfo, 0, len(modelIDs))
		for _, mid := range modelIDs {
			levels := config.ThinkingLevelsFor(kind, mid)
			var pricesCopy *config.Prices
			if prof.Prices != nil {
				p := *prof.Prices
				pricesCopy = &p
			}
			models = append(models, ModelInfo{
				ID: mid, Capabilities: prof.Features(mid),
				ContextWindow:  prof.ContextWindow,
				ThinkingLevels: levels,
				Prices:         pricesCopy,
			})
		}
		keyless := prof.Keyless()
		configured := keyless || cfg.ResolveAPIKey(creds, name) != ""
		displayName := name
		if isBuiltin && info.DisplayName != "" {
			displayName = info.DisplayName
		}
		providers = append(providers, ProviderCatalogItem{
			ID:           name,
			DisplayName:  displayName,
			Kind:         string(kind),
			BaseURL:      prof.BaseURL,
			Configured:   configured,
			Keyless:      keyless,
			DefaultModel: cmp.Or(prof.Model, info.DefaultModel),
			Models:       models,
		})
	}

	return ModelsReport{
		Active: ActiveModelInfo{
			Provider:      activeProv,
			Model:         activeModel,
			ThinkingLevel: r.ThinkingLevel(sessionID),
		},
		Providers: providers,
	}
}

// ListSessionsFiltered lists workspace sessions, optionally excluding spawned subagents.
func (r *Runtime) ListSessionsFiltered(ctx context.Context, limit int, includeSubagents bool) ([]protocol.Session, error) {
	all, err := r.Store.ListSessions(ctx, 0)
	if err != nil {
		return nil, err
	}
	out := make([]protocol.Session, 0, len(all))
	for _, s := range all {
		if !sameWorkspacePath(s.Workspace, r.Config.Workspace) {
			continue
		}
		if !includeSubagents && strings.TrimSpace(s.AgentProfile) != "" {
			continue
		}
		out = append(out, s)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ListAllSessionsFiltered lists sessions across all workspaces, optionally excluding spawned subagents.
func (r *Runtime) ListAllSessionsFiltered(ctx context.Context, limit int, includeSubagents bool) ([]protocol.Session, error) {
	type allSessionsLister interface {
		ListAllSessions(ctx context.Context, limit int) ([]protocol.Session, error)
	}
	var (
		all []protocol.Session
		err error
	)
	if lister, ok := r.Store.(allSessionsLister); ok {
		all, err = lister.ListAllSessions(ctx, 0)
	} else {
		all, err = r.Store.ListSessions(ctx, 0)
	}
	if err != nil {
		return nil, err
	}
	out := make([]protocol.Session, 0, len(all))
	for _, s := range all {
		if !includeSubagents && strings.TrimSpace(s.AgentProfile) != "" {
			continue
		}
		out = append(out, s)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ExportSession renders a redacted session transcript in markdown or json format.
func (r *Runtime) ExportSession(ctx context.Context, sessionID, format string) (string, error) {
	sess, err := r.Store.GetSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return "", store.ErrNotFound
	}
	msgs, err := r.Store.ListBranch(ctx, sessionID, "")
	if err != nil {
		return "", err
	}
	format = strings.ToLower(strings.TrimSpace(cmp.Or(format, "markdown")))
	var raw string
	switch format {
	case "json":
		// Strip inline base64 image payloads from exports.
		sanitized := make([]protocol.Message, len(msgs))
		for i, m := range msgs {
			m.Images = nil
			if m.ToolRes != nil && len(m.ToolRes.Images) > 0 {
				cp := *m.ToolRes
				cp.Images = nil
				m.ToolRes = &cp
			}
			sanitized[i] = m
		}
		b, err := json.Marshal(map[string]any{"session": sess, "messages": sanitized})
		if err != nil {
			return "", err
		}
		raw = string(b)
	case "markdown", "md":
		var b strings.Builder
		fmt.Fprintf(&b, "# %s\n\n- Session: `%s`\n- Model: `%s/%s`\n- Mode: `%s`\n\n",
			cmp.Or(sess.Title, sess.ID), sess.ID, sess.Provider, sess.Model, cmp.Or(sess.PermissionMode, r.Policy.SessionMode(sess.ID)))
		for _, m := range msgs {
			fmt.Fprintf(&b, "## %s (`%s`)\n\n", m.Role, m.ID)
			if m.Thinking != "" {
				fmt.Fprintf(&b, "<details><summary>Thinking</summary>\n\n%s\n\n</details>\n\n", m.Thinking)
			}
			if m.Content != "" {
				b.WriteString(m.Content + "\n\n")
			}
			if m.ToolRes != nil {
				fmt.Fprintf(&b, "**Tool Result (`%s`)**:\n\n```\n%s\n```\n\n", m.ToolRes.Name, m.ToolRes.Content)
			}
		}
		raw = b.String()
	default:
		return "", fmt.Errorf("unsupported export format %q (valid: markdown, json)", format)
	}
	if r.Redactor != nil {
		raw, _ = r.Redactor.RedactString(raw)
	}
	return raw, nil
}
