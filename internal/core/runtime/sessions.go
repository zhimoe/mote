package runtime

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

// RenameSession updates a session title in the current workspace.
func (r *Runtime) RenameSession(ctx context.Context, id, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return errors.New("title required")
	}
	sess, err := r.Store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return store.ErrNotFound
	}
	sess.Title = title
	sess.UpdatedAt = time.Now().UTC()
	return r.Store.UpdateSession(ctx, sess)
}

// EnsureSession returns an existing session or creates one and restores its
// persisted provider, model, thinking level, and permission mode.
func (r *Runtime) EnsureSession(ctx context.Context, sessionID, title, parentSession, agentProfile string) (protocol.Session, error) {
	if !r.HasEngine() {
		return protocol.Session{}, ErrEngineUnavailable
	}
	sess, err := r.engine.EnsureSession(ctx, sessionID, title, parentSession, agentProfile)
	if err != nil {
		return protocol.Session{}, err
	}
	if err := r.hydrateSession(ctx, sess); err != nil {
		return protocol.Session{}, err
	}
	return sess, nil
}

// HydrateSession loads a stored session's settings into the live engine.
func (r *Runtime) HydrateSession(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	sess, err := r.Store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return store.ErrNotFound
	}
	return r.hydrateSession(ctx, sess)
}

func (r *Runtime) hydrateSession(_ context.Context, sess protocol.Session) error {
	if sess.PermissionMode != "" {
		if err := r.Policy.SetSessionMode(sess.ID, sess.PermissionMode); err != nil {
			return err
		}
	}
	if strings.TrimSpace(sess.Provider) == "" {
		return nil
	}
	r.mu.RLock()
	name, prof := r.Config.ActiveProfile(sess.Provider)
	model := cmp.Or(strings.TrimSpace(sess.Model), prof.Model)
	prof.Model = model
	apiKey := r.Config.ResolveAPIKey(r.Credentials, name)
	httpClient := r.httpClient
	custom := r.customProvider
	r.mu.RUnlock()

	var provider llm.Provider
	fallback := r.engine.DefaultChoice()
	if custom && fallback.Provider != nil && fallback.Name == name {
		provider = fallback.Provider
	} else if apiKey != "" || prof.Keyless() {
		p, err := llm.NewProvider(prof, apiKey, httpClient)
		if err != nil {
			return err
		}
		provider = p
		if apiKey != "" && r.Redactor != nil {
			r.Redactor.AddSecrets(apiKey)
		}
	}
	kind := prof.Provider
	if kind == "" {
		kind = config.ProviderType(name)
	}
	level := config.ClampThinkingLevel(kind, model, sess.Settings.ThinkingLevel)
	r.engine.SetSessionModel(sess.ID, engine.ModelChoice{
		Provider: provider, Name: name, Model: model, ThinkingLevel: level,
	})
	return nil
}

// NewSession creates a fresh session using the currently active provider/model.
func (r *Runtime) NewSession(ctx context.Context, title string) (protocol.Session, error) {
	return r.EnsureSession(ctx, "", strings.TrimSpace(title), "", "")
}

// LoadSession loads a session and its active branch, and restores its model when possible.
func (r *Runtime) LoadSession(ctx context.Context, id string) (protocol.Session, []protocol.Message, error) {
	sess, err := r.Store.GetSession(ctx, id)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return protocol.Session{}, nil, store.ErrNotFound
	}
	msgs, err := r.Store.ListBranch(ctx, id, "")
	if err != nil {
		return protocol.Session{}, nil, err
	}
	if err := r.hydrateSession(ctx, sess); err != nil {
		return protocol.Session{}, nil, err
	}
	return sess, msgs, nil
}

// SessionSettings returns the persisted settings for a session.
func (r *Runtime) SessionSettings(ctx context.Context, id string) (protocol.SessionSettings, error) {
	sess, err := r.Store.GetSession(ctx, strings.TrimSpace(id))
	if err != nil {
		return protocol.SessionSettings{}, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return protocol.SessionSettings{}, store.ErrNotFound
	}
	return sess.Settings.Clone(), nil
}

// UpdateSessionSettings atomically mutates and persists session-scoped settings.
func (r *Runtime) UpdateSessionSettings(ctx context.Context, id string, mutate func(*protocol.SessionSettings) error) (protocol.SessionSettings, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return protocol.SessionSettings{}, errors.New("session id required")
	}
	r.settingsMu.Lock()
	defer r.settingsMu.Unlock()
	sess, err := r.Store.GetSession(ctx, id)
	if err != nil {
		return protocol.SessionSettings{}, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return protocol.SessionSettings{}, store.ErrNotFound
	}
	if mutate != nil {
		if err := mutate(&sess.Settings); err != nil {
			return sess.Settings.Clone(), err
		}
	}
	sess.Settings = normalizeSessionSettings(sess.Settings)
	if err := r.Store.UpdateSessionSettings(ctx, r.Config.Workspace, id, sess.Provider, sess.Model, sess.Settings); err != nil {
		return protocol.SessionSettings{}, err
	}
	r.engine.SetSessionThinkingLevel(id, sess.Settings.ThinkingLevel)
	return sess.Settings.Clone(), nil
}

// SetSessionDisabledTools replaces the persisted disabled tool list for a session.
func (r *Runtime) SetSessionDisabledTools(ctx context.Context, id string, disabled []string) error {
	_, err := r.UpdateSessionSettings(ctx, id, func(settings *protocol.SessionSettings) error {
		settings.DisabledTools = slices.Clone(disabled)
		return nil
	})
	return err
}

func normalizeSessionSettings(settings protocol.SessionSettings) protocol.SessionSettings {
	settings = settings.Clone()
	if len(settings.DisabledTools) > 0 {
		slices.Sort(settings.DisabledTools)
		settings.DisabledTools = slices.Compact(settings.DisabledTools)
	}
	if settings.AgentAllowedSet {
		if settings.AgentAllowedTools == nil {
			settings.AgentAllowedTools = []string{}
		}
		slices.Sort(settings.AgentAllowedTools)
		settings.AgentAllowedTools = slices.Compact(settings.AgentAllowedTools)
	} else {
		settings.AgentAllowedTools = nil
	}
	return settings
}

func (r *Runtime) allowedToolsForSession(settings protocol.SessionSettings, base []string) []string {
	if len(settings.DisabledTools) == 0 {
		return base
	}
	disabled := make(map[string]bool, len(settings.DisabledTools))
	for _, name := range settings.DisabledTools {
		disabled[name] = true
	}
	if base == nil {
		active, deferred := r.Registry.ListNames()
		names := make([]string, 0, len(active)+len(deferred))
		names = append(names, active...)
		names = append(names, deferred...)
		out := make([]string, 0, len(names))
		for _, name := range names {
			if !disabled[name] {
				out = append(out, name)
			}
		}
		return out
	}
	out := make([]string, 0, len(base))
	for _, name := range base {
		if !disabled[name] {
			out = append(out, name)
		}
	}
	return out
}

// SetSessionMode updates the policy and persists the canonical mode on the session.
func (r *Runtime) SetSessionMode(ctx context.Context, id, mode string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("session id required")
	}
	normalized, err := config.ParsePermissionMode(mode)
	if err != nil {
		return "", err
	}
	r.modeMu.Lock()
	defer r.modeMu.Unlock()
	if err := r.Store.UpdateSessionMode(ctx, r.Config.Workspace, id, normalized); err != nil {
		return "", err
	}
	if err := r.Policy.SetSessionMode(id, normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

// SessionUsage sums persisted turn traces for a session.
func (r *Runtime) SessionUsage(ctx context.Context, id string) (protocol.Usage, int, error) {
	traces, err := r.Store.ListTraces(ctx, id, 1000)
	if err != nil {
		return protocol.Usage{}, 0, err
	}
	var usage protocol.Usage
	for _, tr := range traces {
		usage.Add(tr.Usage)
	}
	return usage, len(traces), nil
}
