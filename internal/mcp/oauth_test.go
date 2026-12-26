package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
)

type oauthMock struct {
	mu                 sync.Mutex
	srv                *httptest.Server
	resource           string
	issuer             string
	currentAccess      string
	currentRefresh     string
	tokenSeq           int
	code               string
	challenge          string
	authorizeState     string
	authorizeRedirect  string
	authorizeResource  string
	authorizeScope     string
	registeredRedirect string
	clientAuth         string
	refreshCount       int
	revokeCount        int
	revokedToken       string
	tamperState        bool
	wrongResource      bool
	hideWellKnown      bool
}

func newOAuthMock(t *testing.T) *oauthMock {
	t.Helper()
	m := &oauthMock{code: "code-1"}
	server := sdk.NewServer(&sdk.Implementation{Name: "oauth-mock", Version: "1"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "ping"}, func(context.Context, *sdk.CallToolRequest, map[string]any) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "pong"}}}, nil, nil
	})
	mcpHandler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, nil)

	mux := http.NewServeMux()
	prmHandler := func(w http.ResponseWriter, r *http.Request, allowHidden bool) {
		m.mu.Lock()
		res := m.resource
		wrong := m.wrongResource
		issuer := m.issuer
		hide := m.hideWellKnown
		m.mu.Unlock()
		if hide && !allowHidden {
			http.NotFound(w, r)
			return
		}
		if wrong {
			res = issuer + "/other"
		}
		writeTestJSON(w, 200, map[string]any{
			"resource":              res,
			"authorization_servers": []string{issuer},
			"scopes_supported":      []string{"mcp:tools"},
		})
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) { prmHandler(w, r, false) })
	mux.HandleFunc("GET /custom-prm", func(w http.ResponseWriter, r *http.Request) { prmHandler(w, r, true) })
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		base := m.srv.URL
		writeTestJSON(w, 200, map[string]any{
			"issuer":                                base,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"registration_endpoint":                 base + "/register",
			"revocation_endpoint":                   base + "/revoke",
			"scopes_supported":                      []string{"mcp:tools"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none", "client_secret_basic", "client_secret_post"},
		})
	})
	mux.HandleFunc("POST /register", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RedirectURIs []string `json:"redirect_uris"`
			GrantTypes   []string `json:"grant_types"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil || len(body.RedirectURIs) != 1 || !slices.Contains(body.GrantTypes, "refresh_token") {
			writeTestJSON(w, 400, map[string]any{"error": "invalid_client_metadata"})
			return
		}
		m.mu.Lock()
		m.registeredRedirect = body.RedirectURIs[0]
		m.mu.Unlock()
		writeTestJSON(w, 201, map[string]any{"client_id": "client-1", "token_endpoint_auth_method": "none"})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("response_type") != "code" || q.Get("client_id") != "client-1" || q.Get("code_challenge_method") != "S256" {
			writeTestJSON(w, 400, map[string]any{"error": "invalid_request"})
			return
		}
		m.mu.Lock()
		m.challenge = q.Get("code_challenge")
		m.authorizeState = q.Get("state")
		m.authorizeRedirect = q.Get("redirect_uri")
		m.authorizeResource = q.Get("resource")
		m.authorizeScope = q.Get("scope")
		state := m.authorizeState
		if m.tamperState {
			state = "tampered"
		}
		redirect := m.authorizeRedirect
		m.mu.Unlock()
		target, err := url.Parse(redirect)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		v := target.Query()
		v.Set("code", m.code)
		v.Set("state", state)
		target.RawQuery = v.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		m.mu.Lock()
		defer m.mu.Unlock()
		if id, secret, ok := r.BasicAuth(); ok {
			m.clientAuth = id + ":" + secret
		} else {
			m.clientAuth = r.PostForm.Get("client_secret")
		}
		if r.PostForm.Get("resource") != m.resource {
			writeTestJSON(w, 400, map[string]any{"error": "invalid_target", "error_description": "resource mismatch"})
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			challenge := base64.RawURLEncoding.EncodeToString(sum[:])
			clientID := r.PostForm.Get("client_id")
			if clientID == "" {
				clientID, _, _ = r.BasicAuth()
			}
			if r.PostForm.Get("code") != m.code || r.PostForm.Get("redirect_uri") != m.authorizeRedirect || challenge != m.challenge || clientID != "client-1" {
				writeTestJSON(w, 400, map[string]any{"error": "invalid_grant"})
				return
			}
		case "refresh_token":
			if r.PostForm.Get("refresh_token") != m.currentRefresh {
				writeTestJSON(w, 400, map[string]any{"error": "invalid_grant"})
				return
			}
			m.refreshCount++
		default:
			writeTestJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
			return
		}
		m.tokenSeq++
		m.currentAccess = fmt.Sprintf("access-%d", m.tokenSeq)
		m.currentRefresh = fmt.Sprintf("refresh-%d", m.tokenSeq)
		writeTestJSON(w, 200, map[string]any{
			"access_token":  m.currentAccess,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": m.currentRefresh,
			"scope":         "mcp:tools",
		})
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		m.mu.Lock()
		m.revokeCount++
		m.revokedToken = r.PostForm.Get("token")
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		want := "Bearer " + m.currentAccess
		m.mu.Unlock()
		if r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+m.srv.URL+`/custom-prm"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})
	m.srv = httptest.NewServer(mux)
	m.resource = m.srv.URL + "/mcp"
	m.issuer = m.srv.URL
	t.Cleanup(m.srv.Close)
	return m
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if data, err := json.Marshal(v); err == nil {
		_, _ = w.Write(data)
	}
}

func oauthServerConfig(m *oauthMock) config.MCPServerConfig {
	return config.MCPServerConfig{
		URL: m.resource, Transport: "http", Enabled: true,
		OAuth: &config.MCPOAuthConfig{Enabled: true},
	}
}

func loginWithMock(t *testing.T, m *oauthMock, store *OAuthStore, cfg config.MCPServerConfig) (OAuthCredential, error) {
	t.Helper()
	return Login(t.Context(), store, "remote", cfg, LoginOptions{
		OpenURL: func(raw string) error {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
			if err != nil {
				return err
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("browser authorization returned HTTP %d", resp.StatusCode)
			}
			return nil
		},
	})
}

func TestOAuthStoreWorkspaceIsolationAndPermissions(t *testing.T) {
	dataDir := t.TempDir()
	a := NewOAuthStore(dataDir, filepath.Join(t.TempDir(), "ws-a"))
	b := NewOAuthStore(dataDir, filepath.Join(t.TempDir(), "ws-b"))
	if a.Dir() == b.Dir() {
		t.Fatal("workspaces shared OAuth directory")
	}
	cred := OAuthCredential{Resource: "https://mcp.example.com/mcp", ClientID: "c", AccessToken: "secret-token", RefreshToken: "refresh-secret"}
	if err := a.Save("remote", cred); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := b.Load("remote", cred.Resource); err != nil || ok {
		t.Fatalf("workspace B read workspace A credential: ok=%v err=%v", ok, err)
	}
	got, ok, err := a.Load("remote", cred.Resource)
	if err != nil || !ok || got.AccessToken != cred.AccessToken {
		t.Fatalf("load = %+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, err := a.Load("remote", "https://other.example.com/mcp"); err != nil || ok {
		t.Fatal("credential matched a different resource")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(a.Dir())
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("dir mode = %v err=%v", info, err)
		}
		entries, _ := os.ReadDir(a.Dir())
		if len(entries) != 1 {
			t.Fatalf("entries = %v", entries)
		}
		info, err = os.Stat(filepath.Join(a.Dir(), entries[0].Name()))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("credential mode = %v err=%v", info, err)
		}
	}
	if err := a.Delete("remote", cred.Resource); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := a.Load("remote", cred.Resource); ok {
		t.Fatal("credential survived delete")
	}
}

func TestOAuthLoginDiscoveryPKCEResourceAndManager(t *testing.T) {
	m := newOAuthMock(t)
	store := NewOAuthStore(t.TempDir(), t.TempDir())
	cfg := oauthServerConfig(m)
	cred, err := loginWithMock(t, m, store, cfg)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if cred.Resource != m.resource || cred.Issuer != m.issuer || cred.AccessToken != "access-1" || cred.RefreshToken != "refresh-1" || cred.ClientID != "client-1" {
		t.Fatalf("credential = %+v", cred)
	}
	if !slices.Equal(cred.Scopes, []string{"mcp:tools"}) || cred.TokenEndpointAuthMethod != "none" {
		t.Fatalf("scopes/method = %v %q", cred.Scopes, cred.TokenEndpointAuthMethod)
	}
	m.mu.Lock()
	if m.registeredRedirect != m.authorizeRedirect || !strings.HasPrefix(m.authorizeRedirect, "http://127.0.0.1:") {
		t.Fatalf("redirect = %q registered %q", m.authorizeRedirect, m.registeredRedirect)
	}
	if m.authorizeResource != m.resource || m.authorizeScope != "mcp:tools" || m.challenge == "" {
		t.Fatalf("authorize params resource=%q scope=%q challenge=%q", m.authorizeResource, m.authorizeScope, m.challenge)
	}
	m.mu.Unlock()
	stored, ok, err := store.Load("remote", m.resource)
	if err != nil || !ok || stored.AccessToken != "access-1" {
		t.Fatalf("stored = %+v ok=%v err=%v", stored, ok, err)
	}

	// Connect through the manager, activate and call the tool.
	reg := tools.NewRegistry()
	mgr := NewManager(reg, nil, map[string]config.MCPServerConfig{"remote": cfg})
	mgr.SetOAuthStore(store)
	defer mgr.Close()
	statuses := mgr.ConnectAll(tools.WithScope(t.Context(), "s", nil))
	if len(statuses) != 1 || !statuses[0].Connected || !statuses[0].OAuth || statuses[0].ToolCount != 1 {
		t.Fatalf("statuses = %+v", statuses)
	}
	ctx := tools.WithScope(t.Context(), "s", nil)
	tool, ok := reg.Get("mcp__remote__ping")
	if !ok {
		t.Fatal("missing registered tool")
	}
	out, err := tool.Execute(ctx, map[string]any{})
	if err != nil || out != "pong" {
		t.Fatalf("tool = %q err=%v", out, err)
	}
}

func TestOAuthRefreshRevocationAndAuthRequired(t *testing.T) {
	m := newOAuthMock(t)
	store := NewOAuthStore(t.TempDir(), t.TempDir())
	cfg := oauthServerConfig(m)
	if _, err := loginWithMock(t, m, store, cfg); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	mgr := NewManager(reg, nil, map[string]config.MCPServerConfig{"remote": cfg})
	mgr.SetOAuthStore(store)
	defer mgr.Close()
	ctx := tools.WithScope(t.Context(), "s", nil)
	if st := mgr.ConnectAll(ctx); !st[0].Connected {
		t.Fatalf("connect = %+v", st)
	}
	tool, _ := reg.Get("mcp__remote__ping")

	// Expired access token refreshes transparently before the request.
	cred, _, _ := store.Load("remote", m.resource)
	cred.ExpiresAt = time.Now().Add(-time.Minute).UTC()
	if err := store.Save("remote", cred); err != nil {
		t.Fatal(err)
	}
	if out, err := tool.Execute(ctx, map[string]any{}); err != nil || out != "pong" {
		t.Fatalf("expired refresh call = %q %v", out, err)
	}
	refreshed, _, _ := store.Load("remote", m.resource)
	if refreshed.AccessToken != "access-2" || refreshed.RefreshToken != "refresh-2" || refreshed.ExpiresAt.Before(time.Now()) {
		t.Fatalf("refreshed credential = %+v", refreshed)
	}
	m.mu.Lock()
	refreshCount := m.refreshCount
	m.mu.Unlock()
	if refreshCount != 1 {
		t.Fatalf("refresh count = %d", refreshCount)
	}

	// A 401 forces one refresh and replays the request.
	m.mu.Lock()
	m.currentAccess = "server-only-token"
	m.mu.Unlock()
	if out, err := tool.Execute(ctx, map[string]any{}); err != nil || out != "pong" {
		t.Fatalf("401 retry call = %q %v", out, err)
	}
	retried, _, _ := store.Load("remote", m.resource)
	if retried.AccessToken != "access-3" || retried.RefreshToken != "refresh-3" {
		t.Fatalf("retried credential = %+v", retried)
	}
	m.mu.Lock()
	if m.refreshCount != 2 {
		t.Fatalf("refresh count after 401 = %d", m.refreshCount)
	}
	m.mu.Unlock()

	// Logout revokes the refresh token and removes the local credential.
	if err := Logout(t.Context(), store, "remote", cfg); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	m.mu.Lock()
	if m.revokeCount != 1 || m.revokedToken != "refresh-3" {
		t.Fatalf("revoke count=%d token=%q", m.revokeCount, m.revokedToken)
	}
	m.mu.Unlock()
	if _, ok, _ := store.Load("remote", m.resource); ok {
		t.Fatal("credential remained after logout")
	}

	// Reconnecting without a credential reports auth_required and a login hint.
	mgr2 := NewManager(tools.NewRegistry(), nil, map[string]config.MCPServerConfig{"remote": cfg})
	mgr2.SetOAuthStore(store)
	defer mgr2.Close()
	st := mgr2.ConnectAll(ctx)
	if len(st) != 1 || st[0].Connected || !st[0].AuthRequired || !strings.Contains(st[0].Error, "mote mcp login remote") {
		t.Fatalf("status after logout = %+v", st)
	}
}

func TestOAuthRejectsStateResourceMismatchAndMissingRefresh(t *testing.T) {
	t.Run("state_mismatch", func(t *testing.T) {
		m := newOAuthMock(t)
		m.tamperState = true
		store := NewOAuthStore(t.TempDir(), t.TempDir())
		if _, err := loginWithMock(t, m, store, oauthServerConfig(m)); err == nil || !strings.Contains(err.Error(), "state") {
			t.Fatalf("expected state mismatch, got %v", err)
		}
	})
	t.Run("resource_mismatch", func(t *testing.T) {
		m := newOAuthMock(t)
		m.wrongResource = true
		store := NewOAuthStore(t.TempDir(), t.TempDir())
		if _, err := loginWithMock(t, m, store, oauthServerConfig(m)); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("expected resource mismatch, got %v", err)
		}
	})
	t.Run("expired_without_refresh", func(t *testing.T) {
		m := newOAuthMock(t)
		store := NewOAuthStore(t.TempDir(), t.TempDir())
		cred := OAuthCredential{
			Resource: m.resource, Issuer: m.issuer, TokenEndpoint: m.srv.URL + "/token",
			ClientID: "client-1", AccessToken: "stale", ExpiresAt: time.Now().Add(-time.Minute).UTC(),
		}
		if err := store.Save("remote", cred); err != nil {
			t.Fatal(err)
		}
		mgr := NewManager(tools.NewRegistry(), nil, map[string]config.MCPServerConfig{"remote": oauthServerConfig(m)})
		mgr.SetOAuthStore(store)
		defer mgr.Close()
		st := mgr.ConnectAll(tools.WithScope(t.Context(), "s", nil))
		if len(st) != 1 || !st[0].AuthRequired {
			t.Fatalf("status = %+v", st)
		}
		if _, ok, _ := store.Load("remote", m.resource); ok {
			t.Fatal("stale credential should be removed")
		}
	})
	t.Run("www_authenticate_resource_metadata_fallback", func(t *testing.T) {
		m := newOAuthMock(t)
		m.hideWellKnown = true
		store := NewOAuthStore(t.TempDir(), t.TempDir())
		cred, err := loginWithMock(t, m, store, oauthServerConfig(m))
		if err != nil || cred.AccessToken != "access-1" {
			t.Fatalf("fallback login = %+v err=%v", cred, err)
		}
	})
	t.Run("configured_client_and_secret_auth", func(t *testing.T) {
		m := newOAuthMock(t)
		store := NewOAuthStore(t.TempDir(), t.TempDir())
		cfg := oauthServerConfig(m)
		cfg.OAuth.ClientID = "client-1"
		cfg.OAuth.ClientSecret = "top-secret"
		cred, err := loginWithMock(t, m, store, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if cred.TokenEndpointAuthMethod != "client_secret_basic" || cred.ClientSecret != "top-secret" {
			t.Fatalf("credential auth = %q", cred.TokenEndpointAuthMethod)
		}
		m.mu.Lock()
		auth := m.clientAuth
		m.mu.Unlock()
		if auth != "client-1:top-secret" {
			t.Fatalf("token endpoint auth = %q", auth)
		}
	})
	t.Run("query_params_normalize_oauth_resource", func(t *testing.T) {
		m := newOAuthMock(t)
		store := NewOAuthStore(t.TempDir(), t.TempDir())
		cfg := oauthServerConfig(m)
		cfg.URL = cfg.URL + "?tools=all&codemode=false"
		cred, err := loginWithMock(t, m, store, cfg)
		if err != nil {
			t.Fatalf("login with query params failed: %v", err)
		}
		if cred.Resource != m.srv.URL+"/mcp" {
			t.Fatalf("normalized resource = %q, want %q", cred.Resource, m.srv.URL+"/mcp")
		}
	})
	t.Run("rejects_ssrf_oauth_endpoints_for_remote_resource", func(t *testing.T) {
		if err := validateOAuthEndpointURL("http://169.254.169.254/latest/meta-data", false); err == nil {
			t.Fatal("expected IMDS endpoint rejected")
		}
		if err := validateOAuthEndpointURL("http://127.0.0.1:8080/token", false); err == nil {
			t.Fatal("expected loopback HTTP endpoint rejected for remote resource")
		}
		if err := validateOAuthEndpointURL("https://10.0.0.1/token", false); err == nil {
			t.Fatal("expected private IP endpoint rejected for remote resource")
		}
		if _, err := requestOAuthToken(t.Context(), oauthHTTPClient(nil), "http://169.254.169.254/token", "cid", "", "none", url.Values{}, false); err == nil {
			t.Fatal("expected requestOAuthToken to reject IMDS endpoint")
		}
		if err := revokeOAuthToken(t.Context(), oauthHTTPClient(nil), OAuthCredential{
			Resource:           "https://mcp.example.com/api",
			RevocationEndpoint: "http://127.0.0.1:8080/revoke",
		}, "tok", "access_token"); err == nil {
			t.Fatal("expected revokeOAuthToken to reject loopback HTTP for remote resource")
		}
	})
}
