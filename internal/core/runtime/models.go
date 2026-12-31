package runtime

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

// SwitchModel switches the active provider and/or model at runtime.
func (r *Runtime) SwitchModel(providerName, model string) error {
	return r.switchModel("", providerName, model)
}
func (r *Runtime) SwitchSessionModel(id, providerName, model string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("session_id required")
	}
	return r.switchModel(id, providerName, model)
}
func (r *Runtime) switchModel(id, providerName, model string) error {
	if id != "" {
		return r.switchSessionModel(id, providerName, model)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	curProv, _ := r.engine.SessionModel("")
	name, prof := r.Config.ActiveProfile(cmp.Or(providerName, curProv))
	if model != "" {
		prof.Model = model
	}
	prof.ReasoningEffort = config.ClampThinkingLevel(prof.Provider, prof.Model, prof.ReasoningEffort)
	apiKey := r.Config.ResolveAPIKey(r.Credentials, name)
	if apiKey == "" && !prof.Keyless() {
		return fmt.Errorf("no API key configured for provider %q (run `mote login`)", name)
	}
	var fallbackKey string
	if prof.Fallback != nil {
		fallbackKey = prof.Fallback.ResolveKey(r.Credentials)
	}
	prov, err := llm.NewProvider(prof, apiKey, r.httpClient, fallbackKey)
	if err != nil {
		return err
	}
	if r.Config.Profiles == nil {
		r.Config.Profiles = make(map[string]config.ProviderProfile)
	}
	r.Config.Profiles[name] = prof
	if r.Redactor != nil {
		r.Redactor.AddSecrets(apiKey, fallbackKey)
	}
	r.engine.SetProfile(name, prof)
	r.engine.SetProvider(name, prof.Model, prov)
	r.recordModelSwitch(name + "/" + prof.Model)
	return nil
}

func (r *Runtime) switchSessionModel(id, providerName, model string) error {
	ctx := context.Background()
	r.settingsMu.Lock()
	defer r.settingsMu.Unlock()
	sess, err := r.Store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return store.ErrNotFound
	}
	r.mu.RLock()
	curProv := cmp.Or(providerName, sess.Provider)
	if curProv == "" {
		curProv, _ = r.engine.SessionModel(id)
	}
	name, prof := r.Config.ActiveProfile(curProv)
	if (providerName == "" || name == sess.Provider) && sess.Model != "" {
		prof.Model = sess.Model
	}
	if model != "" {
		prof.Model = model
	}
	apiKey := r.Config.ResolveAPIKey(r.Credentials, name)
	var fallbackKey string
	if prof.Fallback != nil {
		fallbackKey = prof.Fallback.ResolveKey(r.Credentials)
	}
	httpClient := r.httpClient
	r.mu.RUnlock()

	if apiKey == "" && !prof.Keyless() {
		return fmt.Errorf("no API key configured for provider %q (run `mote login`)", name)
	}
	prov, err := llm.NewProvider(prof, apiKey, httpClient, fallbackKey)
	if err != nil {
		return err
	}
	kind := prof.Provider
	if kind == "" {
		kind = config.ProviderType(name)
	}
	settings := sess.Settings.Clone()
	settings.ThinkingLevel = config.ClampThinkingLevel(kind, prof.Model, settings.ThinkingLevel)
	if err := r.Store.UpdateSessionSettings(ctx, r.Config.Workspace, id, name, prof.Model, settings); err != nil {
		return err
	}
	if r.Redactor != nil {
		r.Redactor.AddSecrets(apiKey, fallbackKey)
	}
	r.engine.SetSessionModel(id, engine.ModelChoice{
		Provider: prov, Name: name, Model: prof.Model, ThinkingLevel: settings.ThinkingLevel,
	})
	r.recordModelSwitch(name + "/" + prof.Model)
	return nil
}

func (r *Runtime) recordModelSwitch(target string) {
	if r.Auditor == nil {
		return
	}
	r.Auditor.Observe(context.Background(), protocol.AuditEvent{
		Category: "auth",
		Action:   "switch_model",
		Outcome:  "ok",
		Actor:    "user",
		Target:   target,
	})
}

// LoginProvider saves a provider credential, applies it to the live config and
// engine, and switches the requested session (and new sessions) to it.
func (r *Runtime) LoginProvider(ctx context.Context, sessionID string, spec config.LoginSpec) error {
	if err := spec.Normalize(); err != nil {
		return err
	}
	prof, err := config.SaveProviderLogin(spec)
	if err != nil {
		return err
	}
	creds, err := config.LoadCredentials()
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.Credentials = creds
	r.Redactor.AddSecrets(creds.AllSecretValues()...)
	r.Config.ApplyLogin(spec, *prof)
	r.mu.Unlock()

	if err := r.switchModel(sessionID, spec.Provider, spec.Model); err != nil {
		return err
	}
	if sessionID != "" {
		// Keep the default for sessions created later (forks, new TUI sessions).
		return r.SwitchModel(spec.Provider, spec.Model)
	}
	return nil
}

// ReloadProviderProfiles reloads provider definitions from global config.json and credentials.json
// and updates the active session provider when it exists.
func (r *Runtime) ReloadProviderProfiles(sessionID string) error {
	r.mu.RLock()
	ws := r.Config.Workspace
	trusted := r.Trusted
	r.mu.RUnlock()

	loaded, creds, err := config.Load(ws, "", trusted)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.Config.Profiles = loaded.Profiles
	r.Config.DefaultProvider = loaded.DefaultProvider
	r.Credentials = creds
	if r.Redactor != nil {
		r.Redactor.AddSecrets(creds.AllSecretValues()...)
	}
	r.mu.Unlock()

	activeProv, activeModel := r.engine.SessionModel(sessionID)
	if activeProv != "" {
		if prof, ok := loaded.Profiles[activeProv]; ok {
			model := cmp.Or(prof.Model, activeModel)
			_ = r.switchModel(sessionID, activeProv, model)
		}
	}
	return nil
}

// SetThinkingLevel changes the reasoning effort for sessionID. An empty
// session ID updates the process-wide provider default for compatibility.
func (r *Runtime) SetThinkingLevel(sessionID, level string) (string, error) {
	if strings.TrimSpace(sessionID) != "" {
		return r.setSessionThinkingLevel(sessionID, level)
	}
	return r.setDefaultThinkingLevel(level)
}

func (r *Runtime) setSessionThinkingLevel(sessionID, level string) (string, error) {
	ctx := context.Background()
	r.settingsMu.Lock()
	defer r.settingsMu.Unlock()
	sess, err := r.Store.GetSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return "", store.ErrNotFound
	}
	engProv, engModel := r.engine.SessionModel(sessionID)
	provName := cmp.Or(sess.Provider, engProv)
	model := cmp.Or(sess.Model, engModel)
	r.mu.RLock()
	prof := r.Config.Profiles[provName]
	r.mu.RUnlock()
	kind := prof.Provider
	if kind == "" {
		kind = config.ProviderType(provName)
	}
	level = config.NormalizeThinkingLevel(level)
	if !config.ValidThinkingLevel(kind, model, level) {
		levels := config.ThinkingLevelsFor(kind, model)
		if len(levels) == 0 {
			return "", fmt.Errorf("model %s has no adjustable thinking level", model)
		}
		return "", fmt.Errorf("invalid thinking level %q for %s (valid: %s)", level, model, strings.Join(levels, ", "))
	}
	settings := sess.Settings.Clone()
	settings.ThinkingLevel = level
	if err := r.Store.UpdateSessionSettings(ctx, r.Config.Workspace, sessionID, provName, model, settings); err != nil {
		return "", err
	}
	sess.Provider = provName
	sess.Model = model
	sess.Settings = settings
	if err := r.hydrateSession(ctx, sess); err != nil {
		return "", err
	}
	return level, nil
}

func (r *Runtime) setDefaultThinkingLevel(level string) (string, error) {
	provName, model := r.engine.SessionModel("")
	r.mu.RLock()
	prof := r.Config.Profiles[provName]
	r.mu.RUnlock()
	kind := prof.Provider
	if kind == "" {
		kind = config.ProviderType(provName)
	}
	level = config.NormalizeThinkingLevel(level)
	if !config.ValidThinkingLevel(kind, model, level) {
		levels := config.ThinkingLevelsFor(kind, model)
		if len(levels) == 0 {
			return "", fmt.Errorf("model %s has no adjustable thinking level", model)
		}
		return "", fmt.Errorf("invalid thinking level %q for %s (valid: %s)", level, model, strings.Join(levels, ", "))
	}

	prof.ReasoningEffort = level
	r.mu.Lock()
	r.Config.Profiles[provName] = prof
	r.mu.Unlock()
	if err := config.SaveGlobalProviderProfile(provName, prof, false); err != nil {
		return "", err
	}
	r.engine.SetProfile(provName, prof)
	return level, nil
}
