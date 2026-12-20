package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SandboxSkill is one skill package materialized into a sandbox config directory.
// Files maps a package-relative path to raw bytes (base64 on the wire).
type SandboxSkill struct {
	Slug  string            `json:"slug"`
	Files map[string][]byte `json:"files"`
}

// SandboxSpec asks the sandbox service for a running Mote workspace worker.
// Ensure is idempotent per key: a live worker with the same config hash is reused,
// a changed hash restarts the worker while preserving the workspace, and a dead
// worker is recreated from the same persistent workspace directory.
type SandboxSpec struct {
	Key            string            `json:"key"`
	ConfigHash     string            `json:"config_hash"`
	Config         map[string]any    `json:"config"`
	Skills         []SandboxSkill    `json:"skills,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	MaxUploadBytes int64             `json:"max_upload_bytes,omitempty"`
}

// SandboxInstance is the stable address of a running sandbox worker.
type SandboxInstance struct {
	ID        string `json:"id"`
	BaseURL   string `json:"base_url"`
	Token     string `json:"token"`
	Restarted bool   `json:"restarted,omitempty"`
}

// SandboxService is the boundary to an existing sandbox platform. The local
// implementation lives in sandboxd.go; production adapters implement this HTTP contract.
type SandboxService interface {
	Ensure(ctx context.Context, spec SandboxSpec) (SandboxInstance, error)
	Delete(ctx context.Context, key string) error
}

// HTTPSandboxClient calls the sandbox service REST contract:
//
//	POST   /v1/sandboxes/ensure
//	DELETE /v1/sandboxes/{key}
//
// The mock sandboxd and a real sandbox gateway can share this contract.
type HTTPSandboxClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewHTTPSandboxClient creates a client for a sandbox service.
func NewHTTPSandboxClient(baseURL, token string) *HTTPSandboxClient {
	return &HTTPSandboxClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		client: &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

func (c *HTTPSandboxClient) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return c.client.Do(req)
}

// Ensure creates, resumes, or reconfigures a sandbox worker.
func (c *HTTPSandboxClient) Ensure(ctx context.Context, spec SandboxSpec) (SandboxInstance, error) {
	resp, err := c.do(ctx, http.MethodPost, "/v1/sandboxes/ensure", spec)
	if err != nil {
		return SandboxInstance{}, fmt.Errorf("sandbox ensure: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SandboxInstance{}, fmt.Errorf("sandbox ensure failed: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var inst SandboxInstance
	if err := json.Unmarshal(data, &inst); err != nil || inst.BaseURL == "" || inst.Token == "" {
		return SandboxInstance{}, errors.New("sandbox ensure returned an invalid instance")
	}
	return inst, nil
}

// Delete stops and removes a sandbox workspace.
func (c *HTTPSandboxClient) Delete(ctx context.Context, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(key), nil)
	if err != nil {
		return fmt.Errorf("sandbox delete: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("sandbox delete failed: HTTP %d", resp.StatusCode)
}

func sandboxKeyForSession(sessionID string) string {
	return "session-" + sessionID
}
