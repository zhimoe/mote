package config

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ProviderCredential holds the secret API key stored in credentials.json.
// Provider definitions (wire protocol, base_url, model, limits, capabilities)
// live in config.json so secrets stay strictly separated from configuration.
type ProviderCredential struct {
	APIKey string `json:"api_key"`
}

// Credentials is persisted at ~/.config/mote/credentials.json with 0600 permissions.
type Credentials struct {
	Providers map[string]ProviderCredential `json:"providers"`
}

// CredentialsPath returns the path to the credentials file.
func CredentialsPath() string {
	return filepath.Join(ConfigDir(), "credentials.json")
}

// LoadCredentials reads credentials.json if present, or returns an empty Credentials object.
func LoadCredentials() (*Credentials, error) {
	creds := &Credentials{Providers: make(map[string]ProviderCredential)}
	data, err := os.ReadFile(CredentialsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return creds, nil
		}
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return creds, nil
	}
	if err := json.Unmarshal(data, creds); err != nil {
		return nil, fmt.Errorf("parse credentials: %w", err)
	}
	if creds.Providers == nil {
		creds.Providers = make(map[string]ProviderCredential)
	}
	return creds, nil
}

// SaveCredentials atomically writes credentials.json with 0600 permissions.
func SaveCredentials(creds *Credentials) error {
	path := CredentialsPath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	data, err := json.Marshal(creds)
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp credentials: %w", err)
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
		return fmt.Errorf("rename credentials: %w", err)
	}
	cleanup = false
	return nil
}

// RemoveProviderLogin deletes a stored provider API key from credentials.json.
func RemoveProviderLogin(provider string) (bool, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return false, fmt.Errorf("provider name is required")
	}
	creds, err := LoadCredentials()
	if err != nil {
		return false, err
	}
	if _, ok := creds.Providers[provider]; !ok {
		return false, nil
	}
	delete(creds.Providers, provider)
	if err := SaveCredentials(creds); err != nil {
		return false, err
	}
	return true, nil
}

// AllSecretValues returns all stored API keys so the redactor can scrub them.
func (c *Credentials) AllSecretValues() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.Providers))
	for _, p := range c.Providers {
		if k := strings.TrimSpace(p.APIKey); len(k) >= 8 {
			out = append(out, k)
		}
	}
	return out
}
