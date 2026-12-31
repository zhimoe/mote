package runtime

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
)

// LogoutResult describes the effect of removing a persisted provider credential.
type LogoutResult struct {
	Provider       string
	Removed        bool
	SwitchedTo     string
	EnvKeyStillSet bool
}

// LogoutProvider removes a stored provider credential and, when necessary,
// switches the active session away from it. Environment keys are never deleted.
func (r *Runtime) LogoutProvider(_ context.Context, sessionID, provider string) (LogoutResult, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		provider, _ = r.engine.SessionModel(sessionID)
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return LogoutResult{}, fmt.Errorf("no active provider")
	}

	removed, err := config.RemoveProviderLogin(provider)
	if err != nil {
		return LogoutResult{}, err
	}
	creds, err := config.LoadCredentials()
	if err != nil {
		return LogoutResult{}, err
	}

	r.mu.Lock()
	r.Credentials = creds
	next := nextUsableProvider(r.Config.Profiles, creds)
	if string(r.Config.DefaultProvider) == provider {
		r.Config.DefaultProvider = config.ProviderType(next)
		_ = config.SaveGlobalDefaultProvider(r.Config.DefaultProvider)
	}
	envKey := ""
	if prof, ok := r.Config.Profiles[provider]; ok {
		envKey = prof.APIKeyEnv
	}
	if envKey == "" {
		if info, ok := config.ProviderInfo(config.ProviderType(provider)); ok {
			envKey = info.EnvVar
		}
	}
	if r.Redactor != nil {
		r.Redactor.AddSecrets(creds.AllSecretValues()...)
	}
	r.mu.Unlock()

	out := LogoutResult{
		Provider:       provider,
		Removed:        removed,
		EnvKeyStillSet: envKey != "" && strings.TrimSpace(os.Getenv(envKey)) != "",
	}
	if !removed {
		return out, nil
	}

	active, _ := r.engine.SessionModel(sessionID)
	if !strings.EqualFold(active, provider) {
		return out, nil
	}

	if next == "" {
		r.engine.SetProvider("", "", nil)
		if sessionID != "" {
			r.engine.SetSessionModel(sessionID, engine.ModelChoice{})
		}
		return out, nil
	}
	if err := r.switchModel(sessionID, next, ""); err != nil {
		return out, err
	}
	out.SwitchedTo = next
	return out, nil
}

func nextUsableProvider(profiles map[string]config.ProviderProfile, creds *config.Credentials) string {
	if creds != nil && len(creds.Providers) > 0 {
		names := make([]string, 0, len(creds.Providers))
		for name := range creds.Providers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if strings.TrimSpace(creds.Providers[name].APIKey) != "" {
				return name
			}
		}
	}
	if len(profiles) > 0 {
		names := make([]string, 0, len(profiles))
		for name := range profiles {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if profiles[name].Keyless() {
				return name
			}
		}
	}
	return ""
}
