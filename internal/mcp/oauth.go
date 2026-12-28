package mcp

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/security"
)

// ErrOAuthRequired indicates that a remote MCP server needs fresh human authorization.
var ErrOAuthRequired = errors.New("OAuth authorization required")

const oauthRefreshSkew = 30 * time.Second

// OAuthCredential is the workspace-scoped authorization state for one MCP server.
// Files are stored under the data directory with 0600 permissions.
type OAuthCredential struct {
	Resource                string    `json:"resource"`
	Issuer                  string    `json:"issuer,omitempty"`
	AuthorizationEndpoint   string    `json:"authorization_endpoint,omitempty"`
	TokenEndpoint           string    `json:"token_endpoint,omitempty"`
	RevocationEndpoint      string    `json:"revocation_endpoint,omitempty"`
	RegistrationEndpoint    string    `json:"registration_endpoint,omitempty"`
	ClientID                string    `json:"client_id"`
	ClientSecret            string    `json:"client_secret,omitempty"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method,omitempty"`
	AccessToken             string    `json:"access_token"`
	TokenType               string    `json:"token_type,omitempty"`
	RefreshToken            string    `json:"refresh_token,omitempty"`
	Scopes                  []string  `json:"scopes,omitempty"`
	ExpiresAt               time.Time `json:"expires_at,omitzero"`
}

// OAuthStore persists credentials scoped by workspace and MCP server resource.
type OAuthStore struct {
	dir string
}

// NewOAuthStore creates a credential store rooted under dataDir for workspace.
func NewOAuthStore(dataDir, workspace string) *OAuthStore {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		abs = workspace
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return &OAuthStore{dir: filepath.Join(dataDir, "mcp-oauth", hex.EncodeToString(sum[:12]))}
}

func (s *OAuthStore) file(name, resource string) string {
	sum := sha256.Sum256([]byte(name + "\x00" + resource))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16])+".json")
}

// Dir returns the workspace-specific credential directory for diagnostics.
func (s *OAuthStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Load returns the stored credential for name and resource, if present.
func (s *OAuthStore) Load(name, resource string) (OAuthCredential, bool, error) {
	if s == nil {
		return OAuthCredential{}, false, nil
	}
	data, err := os.ReadFile(s.file(name, resource))
	if errors.Is(err, os.ErrNotExist) {
		return OAuthCredential{}, false, nil
	}
	if err != nil {
		return OAuthCredential{}, false, err
	}
	var cred OAuthCredential
	if err := json.Unmarshal(data, &cred); err != nil {
		return OAuthCredential{}, false, fmt.Errorf("decode MCP OAuth credential: %w", err)
	}
	if cred.Resource != resource || cred.AccessToken == "" {
		return OAuthCredential{}, false, nil
	}
	return cred, true, nil
}

// Save atomically writes a credential with owner-only permissions.
func (s *OAuthStore) Save(name string, cred OAuthCredential) error {
	if s == nil {
		return errors.New("MCP OAuth credential store unavailable")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".oauth-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	_, writeErr := tmp.Write(data)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(tmpPath, s.file(name, cred.Resource))
}

// Delete removes the stored credential for name and resource.
func (s *OAuthStore) Delete(name, resource string) error {
	if s == nil {
		return nil
	}
	err := os.Remove(s.file(name, resource))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func canonicalResource(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid MCP server URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("MCP OAuth requires an http(s) server URL")
	}
	if u.User != nil {
		return "", fmt.Errorf("MCP server URL must not contain credentials")
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

type protectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

type authServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	RevocationEndpoint                string   `json:"revocation_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

type oauthDiscovery struct {
	Resource                string
	Scopes                  []string
	meta                    authServerMetadata
	TokenEndpointAuthMethod string
}

// LoginOptions controls the interactive OAuth login flow.
type LoginOptions struct {
	// OpenURL launches or simulates the authorization URL. When nil, Mote prints
	// the URL to Progress and waits for the loopback callback.
	OpenURL  func(string) error
	Progress io.Writer
	Client   *http.Client
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func validateOAuthEndpointURL(rawURL string, allowLoopbackHTTP bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid OAuth URL %q: %w", rawURL, err)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("OAuth URL %q missing host", rawURL)
	}
	loopback := isLoopbackHost(host)
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !loopback || !allowLoopbackHTTP {
			return fmt.Errorf("OAuth endpoint %q must use https", rawURL)
		}
	default:
		return fmt.Errorf("OAuth endpoint %q uses unsupported scheme %q", rawURL, u.Scheme)
	}
	if ip := net.ParseIP(host); ip != nil {
		if allowLoopbackHTTP && ip.IsLoopback() {
			return nil
		}
		if security.IsBlockedIP(ip) {
			return fmt.Errorf("OAuth endpoint %q targets blocked IP %s", rawURL, ip)
		}
	}
	return nil
}

func oauthHTTPClient(c *http.Client) *http.Client {
	return oauthHTTPClientWithPolicy(c, false)
}

func oauthHTTPClientWithPolicy(c *http.Client, allowPrivate bool) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{
		Timeout:   20 * time.Second,
		Transport: security.NewSafeTransport(allowPrivate, true, nil),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			allowLoop := len(via) > 0 && isLoopbackHost(via[0].URL.Hostname())
			if err := validateOAuthEndpointURL(req.URL.String(), allowLoop); err != nil {
				return err
			}
			if len(via) > 0 && originFromParsed(req.URL) != originFromParsed(via[0].URL) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

func fetchOAuthJSON(ctx context.Context, client *http.Client, method, rawURL string, body []byte, allowLoopbackHTTP bool) (int, http.Header, []byte, error) {
	if err := validateOAuthEndpointURL(rawURL, allowLoopbackHTTP); err != nil {
		return 0, nil, nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, data, nil
}

func discoverOAuth(ctx context.Context, client *http.Client, resource string, cfg config.MCPOAuthConfig) (oauthDiscovery, error) {
	allowLoop := isLoopbackURL(resource)
	var prm protectedResourceMetadata
	issuer := strings.TrimSpace(cfg.AuthorizationServer)
	if issuer == "" {
		var err error
		prm, err = discoverProtectedResource(ctx, client, resource, allowLoop)
		if err != nil {
			return oauthDiscovery{}, err
		}
		if len(prm.AuthorizationServers) == 0 {
			return oauthDiscovery{}, errors.New("OAuth protected resource metadata has no authorization_servers")
		}
		issuer = strings.TrimSpace(prm.AuthorizationServers[0])
	}
	meta, err := discoverAuthorizationServer(ctx, client, issuer, allowLoop)
	if err != nil {
		return oauthDiscovery{}, err
	}
	scopes := slices.Clone(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = prm.ScopesSupported
	}
	if len(scopes) == 0 {
		scopes = meta.ScopesSupported
	}
	return oauthDiscovery{Resource: resource, Scopes: scopes, meta: meta}, nil
}

func discoverProtectedResource(ctx context.Context, client *http.Client, resource string, allowLoopbackHTTP bool) (protectedResourceMetadata, error) {
	candidates := make([]string, 0, 3)
	if p, err := url.Parse(resource); err == nil {
		// RFC 9728 inserts the well-known segment before the resource path.
		candidates = append(candidates, originFromParsed(p)+"/.well-known/oauth-protected-resource"+strings.TrimSuffix(p.EscapedPath(), "/"))
		candidates = append(candidates, originFromParsed(p)+"/.well-known/oauth-protected-resource")
	}
	for _, candidate := range candidates {
		status, _, data, err := fetchOAuthJSON(ctx, client, http.MethodGet, candidate, nil, allowLoopbackHTTP)
		if err != nil || status != http.StatusOK {
			continue
		}
		var prm protectedResourceMetadata
		if err := json.Unmarshal(data, &prm); err != nil {
			continue
		}
		if prm.Resource != "" {
			got, err := canonicalResource(prm.Resource)
			if err != nil || got != resource {
				return protectedResourceMetadata{}, fmt.Errorf("OAuth protected resource metadata %q does not match server %q", prm.Resource, resource)
			}
		}
		return prm, nil
	}
	// Fallback: probe the resource for WWW-Authenticate resource_metadata.
	if err := validateOAuthEndpointURL(resource, allowLoopbackHTTP); err != nil {
		return protectedResourceMetadata{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resource, nil)
	if err == nil {
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err == nil {
			header := resp.Header.Get("WWW-Authenticate")
			_ = resp.Body.Close()
			if metadataURL := resourceMetadataFromHeader(header); metadataURL != "" {
				status, _, data, err := fetchOAuthJSON(ctx, client, http.MethodGet, metadataURL, nil, allowLoopbackHTTP)
				if err == nil && status == http.StatusOK {
					var prm protectedResourceMetadata
					if err := json.Unmarshal(data, &prm); err == nil {
						if prm.Resource != "" {
							got, err := canonicalResource(prm.Resource)
							if err != nil || got != resource {
								return protectedResourceMetadata{}, fmt.Errorf("OAuth protected resource metadata %q does not match server %q", prm.Resource, resource)
							}
						}
						return prm, nil
					}
				}
			}
		}
	}
	return protectedResourceMetadata{}, errors.New("OAuth protected resource metadata not found")
}

func originFromParsed(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if scheme == "" || host == "" {
		return ""
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]"
	}
	return scheme + "://" + host
}

func resourceMetadataFromHeader(header string) string {
	lower := strings.ToLower(header)
	idx := strings.Index(lower, "resource_metadata=")
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(header[idx+len("resource_metadata="):])
	if strings.HasPrefix(rest, `"`) {
		if end := strings.Index(rest[1:], `"`); end >= 0 {
			return rest[1 : 1+end]
		}
		return ""
	}
	if end := strings.IndexAny(rest, ", "); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func discoverAuthorizationServer(ctx context.Context, client *http.Client, issuer string, allowLoopbackHTTP bool) (authServerMetadata, error) {
	issuer = strings.TrimSpace(issuer)
	if issuer == "" {
		return authServerMetadata{}, errors.New("empty OAuth authorization server")
	}
	if err := validateOAuthEndpointURL(issuer, allowLoopbackHTTP); err != nil {
		return authServerMetadata{}, fmt.Errorf("invalid OAuth authorization server %q: %w", issuer, err)
	}
	u, err := url.Parse(issuer)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return authServerMetadata{}, fmt.Errorf("invalid OAuth authorization server %q", issuer)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return authServerMetadata{}, fmt.Errorf("OAuth authorization server %q must not have query or fragment", issuer)
	}
	var candidates []string
	path := strings.TrimSuffix(u.Path, "/")
	origin := originFromParsed(u)
	if path == "" {
		candidates = append(candidates, origin+"/.well-known/oauth-authorization-server")
	} else {
		candidates = append(candidates, origin+"/.well-known/oauth-authorization-server"+path)
		candidates = append(candidates, origin+"/.well-known/oauth-authorization-server")
	}
	candidates = append(candidates, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration")
	var lastErr error
	for _, candidate := range candidates {
		status, _, data, err := fetchOAuthJSON(ctx, client, http.MethodGet, candidate, nil, allowLoopbackHTTP)
		if err != nil {
			lastErr = err
			continue
		}
		if status != http.StatusOK {
			lastErr = fmt.Errorf("authorization server metadata returned HTTP %d", status)
			continue
		}
		var meta authServerMetadata
		if err := json.Unmarshal(data, &meta); err != nil {
			lastErr = fmt.Errorf("decode authorization server metadata: %w", err)
			continue
		}
		if strings.TrimSuffix(meta.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
			return authServerMetadata{}, fmt.Errorf("authorization server metadata issuer %q does not match %q", meta.Issuer, issuer)
		}
		if err := validateOAuthEndpointURL(meta.AuthorizationEndpoint, allowLoopbackHTTP); err != nil {
			return authServerMetadata{}, fmt.Errorf("invalid authorization_endpoint: %w", err)
		}
		if err := validateOAuthEndpointURL(meta.TokenEndpoint, allowLoopbackHTTP); err != nil {
			return authServerMetadata{}, fmt.Errorf("invalid token_endpoint: %w", err)
		}
		if meta.RegistrationEndpoint != "" {
			if err := validateOAuthEndpointURL(meta.RegistrationEndpoint, allowLoopbackHTTP); err != nil {
				return authServerMetadata{}, fmt.Errorf("invalid registration_endpoint: %w", err)
			}
		}
		if meta.RevocationEndpoint != "" {
			if err := validateOAuthEndpointURL(meta.RevocationEndpoint, allowLoopbackHTTP); err != nil {
				return authServerMetadata{}, fmt.Errorf("invalid revocation_endpoint: %w", err)
			}
		}
		if len(meta.CodeChallengeMethodsSupported) > 0 && !slices.Contains(meta.CodeChallengeMethodsSupported, "S256") {
			return authServerMetadata{}, errors.New("authorization server does not support PKCE S256")
		}
		return meta, nil
	}
	if lastErr == nil {
		lastErr = errors.New("authorization server metadata not found")
	}
	return authServerMetadata{}, lastErr
}

func chooseAuthMethod(requested, secret string, supported []string) string {
	if requested != "" {
		return requested
	}
	if secret == "" {
		return "none"
	}
	if len(supported) == 0 || slices.Contains(supported, "client_secret_basic") {
		return "client_secret_basic"
	}
	if slices.Contains(supported, "client_secret_post") {
		return "client_secret_post"
	}
	return "client_secret_basic"
}

func registerOAuthClient(ctx context.Context, client *http.Client, disc oauthDiscovery, redirectURI, clientSecret string) (clientID, secret, method string, err error) {
	if disc.meta.RegistrationEndpoint == "" {
		return "", "", "", errors.New("authorization server does not support dynamic client registration; configure mcp_servers.<name>.oauth.client_id")
	}
	reqBody := map[string]any{
		"client_name":                "Mote",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if len(disc.Scopes) > 0 {
		reqBody["scope"] = strings.Join(disc.Scopes, " ")
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", "", err
	}
	status, _, data, err := fetchOAuthJSON(ctx, client, http.MethodPost, disc.meta.RegistrationEndpoint, raw, isLoopbackURL(disc.Resource))
	if err != nil {
		return "", "", "", err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", "", "", fmt.Errorf("dynamic client registration failed with HTTP %d", status)
	}
	var reg struct {
		ClientID                string `json:"client_id"`
		ClientSecret            string `json:"client_secret"`
		TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		return "", "", "", fmt.Errorf("decode client registration: %w", err)
	}
	if reg.ClientID == "" {
		return "", "", "", errors.New("client registration returned no client_id")
	}
	secret = reg.ClientSecret
	if secret == "" {
		secret = clientSecret
	}
	method = reg.TokenEndpointAuthMethod
	if method == "" {
		method = chooseAuthMethod("", secret, disc.meta.TokenEndpointAuthMethodsSupported)
	}
	if method == "none" && secret != "" {
		method = chooseAuthMethod("", secret, disc.meta.TokenEndpointAuthMethodsSupported)
	}
	return reg.ClientID, secret, method, nil
}

type oauthTokenError struct {
	Status      int
	Code        string
	Description string
}

func (e *oauthTokenError) Error() string {
	msg := cmp.Or(e.Description, e.Code)
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", e.Status)
	}
	if e.Code != "" && e.Description != "" {
		msg = e.Code + ": " + e.Description
	}
	return "OAuth token endpoint: " + msg
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func requestOAuthToken(ctx context.Context, client *http.Client, endpoint, clientID, clientSecret, authMethod string, form url.Values, allowLoopbackHTTP bool) (oauthTokenResponse, error) {
	if err := validateOAuthEndpointURL(endpoint, allowLoopbackHTTP); err != nil {
		return oauthTokenResponse{}, err
	}
	if form.Get("client_id") == "" && authMethod != "client_secret_basic" {
		form.Set("client_id", clientID)
	}
	switch authMethod {
	case "client_secret_post":
		form.Set("client_id", clientID)
		form.Set("client_secret", clientSecret)
	case "client_secret_basic":
		// Credentials are sent in the Authorization header below.
	default:
		form.Set("client_id", clientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthTokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if authMethod == "client_secret_basic" {
		req.SetBasicAuth(clientID, clientSecret)
	}
	resp, err := client.Do(req)
	if err != nil {
		return oauthTokenResponse{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return oauthTokenResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var oe struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(data, &oe)
		tErr := &oauthTokenError{Status: resp.StatusCode, Code: oe.Error, Description: oe.Description}
		if resp.StatusCode == http.StatusUnauthorized || oe.Error == "invalid_grant" || oe.Error == "invalid_token" {
			return oauthTokenResponse{}, fmt.Errorf("%w: %w", ErrOAuthRequired, tErr)
		}
		return oauthTokenResponse{}, tErr
	}
	var tok oauthTokenResponse
	if err := json.Unmarshal(data, &tok); err != nil {
		return oauthTokenResponse{}, fmt.Errorf("decode OAuth token response: %w", err)
	}
	if tok.AccessToken == "" {
		return oauthTokenResponse{}, errors.New("OAuth token response missing access_token")
	}
	if tok.TokenType != "" && !strings.EqualFold(tok.TokenType, "Bearer") {
		return oauthTokenResponse{}, fmt.Errorf("unsupported OAuth token_type %q", tok.TokenType)
	}
	return tok, nil
}

func applyTokenResponse(cred *OAuthCredential, tok oauthTokenResponse, now time.Time) {
	cred.AccessToken = tok.AccessToken
	cred.TokenType = cmp.Or(tok.TokenType, "Bearer")
	if tok.ExpiresIn > 0 {
		cred.ExpiresAt = now.Add(time.Duration(tok.ExpiresIn) * time.Second).UTC()
	} else {
		cred.ExpiresAt = time.Time{}
	}
	if tok.RefreshToken != "" {
		cred.RefreshToken = tok.RefreshToken
	}
	if tok.Scope != "" {
		cred.Scopes = strings.Fields(tok.Scope)
	}
}

func refreshOAuthCredential(ctx context.Context, client *http.Client, cred *OAuthCredential) error {
	if cred.TokenEndpoint == "" || cred.RefreshToken == "" || cred.ClientID == "" {
		return ErrOAuthRequired
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {cred.RefreshToken},
	}
	if cred.Resource != "" {
		form.Set("resource", cred.Resource)
	}
	tok, err := requestOAuthToken(ctx, client, cred.TokenEndpoint, cred.ClientID, cred.ClientSecret, cred.TokenEndpointAuthMethod, form, isLoopbackURL(cred.Resource))
	if err != nil {
		return err
	}
	applyTokenResponse(cred, tok, time.Now().UTC())
	return nil
}

type callbackResult struct {
	code  string
	state string
	err   string
}

func callbackListener(redirectURL string) (net.Listener, string, string, error) {
	host, path := "127.0.0.1", "/callback"
	port := "0"
	if strings.TrimSpace(redirectURL) != "" {
		u, err := url.Parse(redirectURL)
		if err != nil {
			return nil, "", "", err
		}
		if u.Scheme != "" && !strings.EqualFold(u.Scheme, "http") {
			return nil, "", "", fmt.Errorf("OAuth callback redirect_uri must use http scheme, got %q", u.Scheme)
		}
		host = cmp.Or(u.Hostname(), "127.0.0.1")
		if !isLoopbackHost(host) {
			return nil, "", "", fmt.Errorf("OAuth callback host %q must be loopback", host)
		}
		path = cmp.Or(u.Path, "/callback")
		if p := u.Port(); p != "" {
			port = p
		}
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, "", "", err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		if closeErr := ln.Close(); closeErr != nil {
			return nil, "", "", fmt.Errorf("unexpected OAuth listener addr %T (close: %w)", ln.Addr(), closeErr)
		}
		return nil, "", "", fmt.Errorf("unexpected OAuth listener addr %T", ln.Addr())
	}
	redirect := "http://" + net.JoinHostPort(host, strconv.Itoa(tcpAddr.Port)) + path
	return ln, redirect, path, nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Login performs OAuth 2.1 discovery, dynamic client registration, PKCE
// authorization code exchange with resource binding, and stores the credential.
func Login(ctx context.Context, store *OAuthStore, name string, cfg config.MCPServerConfig, opts LoginOptions) (OAuthCredential, error) {
	if store == nil {
		return OAuthCredential{}, errors.New("OAuth credential store unavailable")
	}
	if cfg.OAuth == nil || !cfg.OAuth.Enabled {
		return OAuthCredential{}, fmt.Errorf("MCP server %q does not enable oauth", name)
	}
	resource, err := canonicalResource(cfg.URL)
	if err != nil {
		return OAuthCredential{}, err
	}
	client := oauthHTTPClient(opts.Client)
	disc, err := discoverOAuth(ctx, client, resource, *cfg.OAuth)
	if err != nil {
		return OAuthCredential{}, err
	}
	ln, redirectURI, callbackPath, err := callbackListener(cfg.OAuth.RedirectURL)
	if err != nil {
		return OAuthCredential{}, fmt.Errorf("listen for OAuth callback: %w", err)
	}

	clientID, clientSecret := strings.TrimSpace(cfg.OAuth.ClientID), cfg.OAuth.ClientSecret
	authMethod := ""
	if clientID == "" {
		if existing, ok, err := store.Load(name, resource); err == nil && ok && existing.Issuer == disc.meta.Issuer && existing.ClientID != "" {
			clientID, clientSecret, authMethod = existing.ClientID, existing.ClientSecret, existing.TokenEndpointAuthMethod
		}
	} else {
		authMethod = chooseAuthMethod("", clientSecret, disc.meta.TokenEndpointAuthMethodsSupported)
	}
	if clientID == "" {
		clientID, clientSecret, authMethod, err = registerOAuthClient(ctx, client, disc, redirectURI, clientSecret)
		if err != nil {
			_ = ln.Close()
			return OAuthCredential{}, err
		}
	}
	if authMethod == "" {
		authMethod = chooseAuthMethod("", clientSecret, disc.meta.TokenEndpointAuthMethodsSupported)
	}

	verifier, err := randomToken(48)
	if err != nil {
		_ = ln.Close()
		return OAuthCredential{}, err
	}
	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])
	state, err := randomToken(24)
	if err != nil {
		_ = ln.Close()
		return OAuthCredential{}, err
	}
	authURL, err := url.Parse(disc.meta.AuthorizationEndpoint)
	if err != nil {
		_ = ln.Close()
		return OAuthCredential{}, err
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("resource", resource)
	if len(disc.Scopes) > 0 {
		q.Set("scope", strings.Join(disc.Scopes, " "))
	}
	authURL.RawQuery = q.Encode()

	resultCh := make(chan callbackResult, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != callbackPath {
			http.NotFound(w, r)
			return
		}
		res := callbackResult{code: r.URL.Query().Get("code"), state: r.URL.Query().Get("state"), err: r.URL.Query().Get("error")}
		if res.err == "" && res.code == "" {
			res.err = "missing authorization code"
		}
		select {
		case resultCh <- res:
		default:
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if res.err != "" {
			_, _ = io.WriteString(w, "Mote authorization failed. You can close this window.\n")
		} else {
			_, _ = io.WriteString(w, "Mote authorization received. You can close this window.\n")
		}
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(ln) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	if opts.Progress != nil {
		fmt.Fprintf(opts.Progress, "Authorize Mote for MCP server %q:\n%s\n", name, authURL.String())
	}
	if opts.OpenURL != nil {
		if err := opts.OpenURL(authURL.String()); err != nil {
			return OAuthCredential{}, fmt.Errorf("open authorization URL: %w", err)
		}
	}
	var callback callbackResult
	select {
	case callback = <-resultCh:
	case <-ctx.Done():
		return OAuthCredential{}, ctx.Err()
	}
	if callback.err != "" {
		return OAuthCredential{}, fmt.Errorf("OAuth authorization failed: %s", callback.err)
	}
	if callback.state != state {
		return OAuthCredential{}, errors.New("OAuth state mismatch")
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {callback.code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resource},
	}
	tok, err := requestOAuthToken(ctx, client, disc.meta.TokenEndpoint, clientID, clientSecret, authMethod, form, isLoopbackURL(resource))
	if err != nil {
		return OAuthCredential{}, err
	}
	cred := OAuthCredential{
		Resource:                resource,
		Issuer:                  disc.meta.Issuer,
		AuthorizationEndpoint:   disc.meta.AuthorizationEndpoint,
		TokenEndpoint:           disc.meta.TokenEndpoint,
		RevocationEndpoint:      disc.meta.RevocationEndpoint,
		RegistrationEndpoint:    disc.meta.RegistrationEndpoint,
		ClientID:                clientID,
		ClientSecret:            clientSecret,
		TokenEndpointAuthMethod: authMethod,
		TokenType:               "Bearer",
		Scopes:                  slices.Clone(disc.Scopes),
	}
	applyTokenResponse(&cred, tok, time.Now().UTC())
	if err := store.Save(name, cred); err != nil {
		return OAuthCredential{}, err
	}
	return cred, nil
}

// Logout revokes the stored token when the authorization server exposes a
// revocation endpoint and removes the local workspace credential.
func Logout(ctx context.Context, store *OAuthStore, name string, cfg config.MCPServerConfig) error {
	if store == nil {
		return errors.New("OAuth credential store unavailable")
	}
	resource, err := canonicalResource(cfg.URL)
	if err != nil {
		return err
	}
	cred, ok, err := store.Load(name, resource)
	if err != nil {
		return err
	}
	var revokeErr error
	if ok && cred.RevocationEndpoint != "" {
		token := cmp.Or(cred.RefreshToken, cred.AccessToken)
		hint := "refresh_token"
		if cred.RefreshToken == "" {
			hint = "access_token"
		}
		revokeErr = revokeOAuthToken(ctx, oauthHTTPClient(nil), cred, token, hint)
	}
	if err := store.Delete(name, resource); err != nil {
		return err
	}
	return revokeErr
}

func revokeOAuthToken(ctx context.Context, client *http.Client, cred OAuthCredential, token, hint string) error {
	if err := validateOAuthEndpointURL(cred.RevocationEndpoint, isLoopbackURL(cred.Resource)); err != nil {
		return err
	}
	form := url.Values{"token": {token}, "token_type_hint": {hint}}
	if cred.TokenEndpointAuthMethod != "client_secret_basic" && cred.ClientID != "" {
		form.Set("client_id", cred.ClientID)
	}
	if cred.TokenEndpointAuthMethod == "client_secret_post" {
		form.Set("client_secret", cred.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cred.RevocationEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cred.TokenEndpointAuthMethod == "client_secret_basic" {
		req.SetBasicAuth(cred.ClientID, cred.ClientSecret)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("OAuth revocation failed with HTTP %d", resp.StatusCode)
	}
	return nil
}

type oauthTransport struct {
	name     string
	resource string
	origin   string
	store    *OAuthStore
	headers  map[string]string
	base     http.RoundTripper
	client   *http.Client
	mu       sync.Mutex
}

func newOAuthTransportWithBase(name string, cfg config.MCPServerConfig, store *OAuthStore, base http.RoundTripper, allowPrivate bool) (*oauthTransport, error) {
	if store == nil {
		return nil, errors.New("MCP OAuth credential store unavailable")
	}
	resource, err := canonicalResource(cfg.URL)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(resource)
	if err != nil {
		return nil, err
	}
	if base == nil {
		base = security.NewSafeTransport(allowPrivate, isLoopbackURL(cfg.URL), nil)
	}
	return &oauthTransport{
		name: name, resource: resource, origin: originFromParsed(parsed), store: store,
		headers: expandHeaders(cfg.Headers), base: base,
		client: oauthHTTPClientWithPolicy(nil, allowPrivate),
	}, nil
}

func (t *oauthTransport) credential(ctx context.Context) (OAuthCredential, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.credentialLocked(ctx, false)
}

func (t *oauthTransport) credentialLocked(ctx context.Context, forceRefresh bool) (OAuthCredential, error) {
	cred, ok, err := t.store.Load(t.name, t.resource)
	if err != nil {
		return OAuthCredential{}, err
	}
	if !ok {
		return OAuthCredential{}, ErrOAuthRequired
	}
	expiring := !cred.ExpiresAt.IsZero() && !time.Now().UTC().Add(oauthRefreshSkew).Before(cred.ExpiresAt)
	if forceRefresh || expiring {
		if cred.RefreshToken == "" {
			if forceRefresh || expiring {
				_ = t.store.Delete(t.name, t.resource)
			}
			return OAuthCredential{}, ErrOAuthRequired
		}
		if err := refreshOAuthCredential(ctx, t.client, &cred); err != nil {
			if errors.Is(err, ErrOAuthRequired) {
				_ = t.store.Delete(t.name, t.resource)
			}
			return OAuthCredential{}, err
		}
		if err := t.store.Save(t.name, cred); err != nil {
			return OAuthCredential{}, err
		}
	}
	return cred, nil
}

func (t *oauthTransport) applyHeaders(req *http.Request, token string) {
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+token)
}

func (t *oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.origin != "" && req.URL != nil && originFromParsed(req.URL) != t.origin {
		return nil, fmt.Errorf("refusing cross-origin MCP OAuth request to %s", originFromParsed(req.URL))
	}
	cred, err := t.credential(req.Context())
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	t.applyHeaders(clone, cred.AccessToken)
	resp, err := t.base.RoundTrip(clone)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)); copyErr != nil {
		// Best-effort drain before retry.
		_ = copyErr
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		_ = closeErr
	}
	t.mu.Lock()
	refreshed, refreshErr := t.credentialLocked(req.Context(), true)
	t.mu.Unlock()
	if refreshErr != nil {
		if errors.Is(refreshErr, ErrOAuthRequired) {
			return nil, fmt.Errorf("%w: MCP server %q rejected the access token; run `mote mcp login %s`", ErrOAuthRequired, t.name, t.name)
		}
		return nil, refreshErr
	}
	if req.Body != nil && req.GetBody == nil {
		return nil, fmt.Errorf("MCP server %q rejected the access token and the request body cannot be replayed; retry the call", t.name)
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		retry.Body = body
	}
	t.applyHeaders(retry, refreshed.AccessToken)
	return t.base.RoundTrip(retry)
}
