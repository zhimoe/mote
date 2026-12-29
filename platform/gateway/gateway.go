package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Config configures the gateway server.
type Config struct {
	ObjectDir           string
	TempDir             string
	SessionTTL          time.Duration
	SecureCookies       bool
	DisableRegistration bool
	WaitReady           bool
	ReadyTimeout        time.Duration
	SigningKey          []byte
	SignedTTL           time.Duration
}

type authBucket struct {
	windowAt time.Time
	count    int
}

type authRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*authBucket
}

func (l *authRateLimiter) allow(clientKey string, now time.Time) bool {
	if clientKey == "" {
		clientKey = "global"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]*authBucket)
	}
	if len(l.buckets) > 4096 {
		for k, b := range l.buckets {
			if now.Sub(b.windowAt) >= 2*time.Second {
				delete(l.buckets, k)
			}
		}
	}
	b := l.buckets[clientKey]
	if b == nil {
		b = &authBucket{windowAt: now}
		l.buckets[clientKey] = b
	} else if b.windowAt.IsZero() || now.Sub(b.windowAt) >= time.Second {
		b.windowAt = now
		b.count = 0
	}
	b.count++
	return b.count <= 20
}

// Server is the multi-tenant gateway HTTP handler.
type Server struct {
	promptLocks  [256]sync.Mutex
	fileLocks    [256]sync.Mutex
	lockSeed     maphash.Seed
	cfg          Config
	store        *Store
	objects      ObjectStore
	runner       Runner
	signer       *SignedURLs
	httpClient   *http.Client
	promptClient *http.Client
	authRate     authRateLimiter
	now          func() time.Time
}

// NewServer constructs a gateway server.
func NewServer(store *Store, objects ObjectStore, runner Runner, cfg Config) (*Server, error) {
	if store == nil {
		return nil, errors.New("gateway store is required")
	}
	if objects == nil && cfg.ObjectDir != "" {
		local, err := NewLocalObjectStore(cfg.ObjectDir)
		if err != nil {
			return nil, err
		}
		objects = local
	}
	if objects == nil {
		return nil, errors.New("object store is required")
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 7 * 24 * time.Hour
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = 30 * time.Second
	}
	if cfg.TempDir == "" {
		cfg.TempDir = os.TempDir()
	}
	signer, err := NewSignedURLs(cfg.SigningKey, cfg.SignedTTL)
	if err != nil {
		return nil, err
	}
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.MaxIdleConnsPerHost = 16
	promptTransport := transport.Clone()
	transport.ResponseHeaderTimeout = 60 * time.Second
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Server{
		lockSeed: maphash.MakeSeed(), cfg: cfg, store: store, objects: objects, runner: runner, signer: signer,
		httpClient:   &http.Client{Transport: transport, CheckRedirect: noRedirect},
		promptClient: &http.Client{Transport: promptTransport, CheckRedirect: noRedirect},
		now:          time.Now,
	}, nil
}

// Handler builds the gateway HTTP router.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("POST /api/auth/register", s.limitAuth(s.handleRegister))
	mux.HandleFunc("POST /api/auth/login", s.limitAuth(s.handleLogin))
	mux.HandleFunc("POST /api/auth/logout", s.auth(s.handleLogout))
	mux.HandleFunc("GET /api/auth/me", s.auth(s.handleMe))

	mux.HandleFunc("GET /api/tenants/{tid}/members", s.auth(s.handleListMembers))
	mux.HandleFunc("POST /api/tenants/{tid}/members", s.auth(s.handleCreateMember))
	mux.HandleFunc("GET /api/tenants/{tid}/workspaces", s.auth(s.handleListTenantWorkspaces))
	mux.HandleFunc("POST /api/tenants/{tid}/workspaces", s.auth(s.handleCreateWorkspace))

	mux.HandleFunc("GET /api/workspaces/{wid}", s.auth(s.handleGetWorkspace))
	mux.HandleFunc("DELETE /api/workspaces/{wid}", s.auth(s.handleDeleteWorkspace))
	mux.HandleFunc("GET /api/workspaces/{wid}/usage", s.auth(s.handleUsage))

	mux.HandleFunc("GET /api/workspaces/{wid}/sessions", s.auth(s.handleListSessions))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions", s.auth(s.handleCreateSession))
	mux.HandleFunc("DELETE /api/workspaces/{wid}/sessions/{sid}", s.auth(s.handleDeleteSession))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/state", s.auth(s.handleWorkerState))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/messages", s.auth(s.handleProxySessionGet))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/traces", s.auth(s.handleProxySessionGet))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/queue", s.auth(s.handleProxySessionGet))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/runs/{turnID}", s.auth(s.handleProxySessionGet))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/prompt", s.auth(s.handlePrompt))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/cancel", s.auth(s.handleProxySessionPost))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/steer", s.auth(s.handleProxySessionPost))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/compact", s.auth(s.handleProxySessionPost))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/fork", s.auth(s.handleFork))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/rewind", s.auth(s.handleProxySessionPost))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/rename", s.auth(s.handleRenameSession))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/events", s.auth(s.handleSessionEvents))
	mux.HandleFunc("POST /api/workspaces/{wid}/approvals/{id}", s.auth(s.handleApprovalProxy))
	mux.HandleFunc("POST /api/workspaces/{wid}/asks/{id}", s.auth(s.handleAskProxy))

	s.fileRoutes(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) limitAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		clientIP := strings.TrimSpace(r.RemoteAddr)
		if host, _, err := net.SplitHostPort(clientIP); err == nil {
			clientIP = host
		}
		if !s.authRate.allow(clientIP, s.now()) {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many authentication attempts")
			return
		}
		next(w, r)
	}
}

func (s *Server) workerURL(ws Workspace, path string) string {
	return strings.TrimRight(ws.WorkerURL, "/") + "/api/v1" + path
}

func (s *Server) callWorker(r *http.Request, ws Workspace, method, path string, body []byte, headers http.Header) (*http.Response, error) {
	return s.callWorkerWithClient(s.httpClient, r, ws, method, path, body, headers)
}

func (s *Server) callWorkerWithClient(client *http.Client, r *http.Request, ws Workspace, method, path string, body []byte, headers http.Header) (*http.Response, error) {
	target := s.workerURL(ws, path)
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("invalid worker url")
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.Context(), method, target, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+ws.WorkerToken)
	req.Header.Set("Accept-Encoding", "identity")
	for key, values := range headers {
		for _, v := range values {
			req.Header.Add(key, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Debug("close redirected worker response", "error", closeErr)
		}
		return nil, fmt.Errorf("worker returned unexpected redirect %d", resp.StatusCode)
	}
	return resp, nil
}

func workerSessionPath(sid, suffix string) string {
	return "/sessions/" + url.PathEscape(sid) + suffix
}

func readWorkerBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("worker response exceeds %d bytes", limit)
	}
	return data, err
}

func copyWorkerResponse(w http.ResponseWriter, resp *http.Response) {
	body, err := readWorkerBody(resp.Body, 32<<20)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "could not read complete worker response")
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	for _, h := range []string{"Cache-Control", "Retry-After"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(body); err != nil {
		slog.Debug("copy worker response", "error", err)
	}
}

func readBodyLimited(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, *APIError) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, apiErr(http.StatusRequestEntityTooLarge, "body_too_large", "request body is too large")
		}
		return nil, apiErr(http.StatusBadRequest, "invalid_request", "could not read request body")
	}
	return data, nil
}

func (s *Server) workspaceAccess(r *http.Request, wid string, minRole Role) (Workspace, Role, *APIError) {
	ws, err := s.store.GetWorkspace(r.Context(), wid)
	if errors.Is(err, ErrNotFound) {
		return Workspace{}, "", apiErr(http.StatusNotFound, "not_found", "workspace not found")
	}
	if err != nil {
		return Workspace{}, "", apiErr(http.StatusInternalServerError, "internal_error", "could not load workspace")
	}
	role, apiE := s.requireTenant(r, ws.TenantID, minRole)
	if apiE != nil {
		return Workspace{}, "", apiE
	}
	if ws.Status == "cleanup_pending" && !(r.Method == http.MethodDelete && r.Pattern == "DELETE /api/workspaces/{wid}") {
		return Workspace{}, "", apiErr(http.StatusConflict, "cleanup_pending", "retry workspace deletion")
	}
	return ws, role, nil
}

func (s *Server) sessionAccess(r *http.Request, wid, sid string, minRole Role) (Workspace, SessionRecord, Role, *APIError) {
	ws, role, apiE := s.workspaceAccess(r, wid, minRole)
	if apiE != nil {
		return Workspace{}, SessionRecord{}, "", apiE
	}
	rec, err := s.store.GetSession(r.Context(), wid, sid)
	if errors.Is(err, ErrNotFound) {
		return Workspace{}, SessionRecord{}, "", apiErr(http.StatusNotFound, "not_found", "session not found")
	}
	if err != nil {
		return Workspace{}, SessionRecord{}, "", apiErr(http.StatusInternalServerError, "internal_error", "could not load session")
	}
	if rec.UserID != currentPrincipal(r).User.ID {
		// Do not reveal other users' session IDs within a shared workspace.
		return Workspace{}, SessionRecord{}, "", apiErr(http.StatusNotFound, "not_found", "session not found")
	}
	if pending, err := s.store.cleanupPending(r.Context(), wid, sid); err != nil {
		return Workspace{}, SessionRecord{}, "", apiErr(500, "internal_error", "could not verify session state")
	} else if pending && r.Method != http.MethodDelete {
		return Workspace{}, SessionRecord{}, "", apiErr(409, "cleanup_pending", "retry session deletion")
	}
	return ws, rec, role, nil
}

func (s *Server) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("tid")
	if _, apiE := s.requireTenant(r, tid, RoleAdmin); apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	if s.runner == nil {
		writeError(w, http.StatusServiceUnavailable, "runner_unavailable", "workspace runner is not configured")
		return
	}
	var body struct {
		Name   string `json:"name"`
		Quotas Quotas `json:"quotas"`
	}
	if err := decodeJSONBody(w, r, 64<<10, &body); err != nil {
		writeError(w, err.Status, err.Code, err.Message)
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" || len(body.Name) > 120 {
		writeError(w, http.StatusBadRequest, "invalid_name", "workspace name is required and limited to 120 characters")
		return
	}
	quotas, err := body.Quotas.WithDefaults()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_quotas", err.Error())
		return
	}
	wid := newID()
	workerToken := rand.Text()
	inst, err := s.runner.Provision(r.Context(), WorkerSpec{WorkspaceID: wid, TenantID: tid, Token: workerToken, Quotas: quotas})
	if err != nil {
		writeError(w, http.StatusBadGateway, "provision_failed", "could not provision workspace worker")
		return
	}
	if s.cfg.WaitReady {
		if err := WaitReady(r.Context(), inst.URL, s.cfg.ReadyTimeout); err != nil {
			_ = s.runner.Destroy(context.WithoutCancel(r.Context()), inst)
			writeError(w, http.StatusBadGateway, "worker_not_ready", "workspace worker did not become ready")
			return
		}
	}
	now := s.now().UTC()
	ws := Workspace{
		ID: wid, TenantID: tid, Name: body.Name, WorkerURL: inst.URL, WorkerToken: workerToken,
		ContainerID: inst.ContainerID, Volume: inst.Volume, Status: "ready", Quotas: quotas,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.CreateWorkspace(r.Context(), ws); err != nil {
		_ = s.runner.Destroy(context.WithoutCancel(r.Context()), inst)
		writeError(w, http.StatusInternalServerError, "internal_error", "could not persist workspace")
		return
	}
	writeJSON(w, http.StatusCreated, ws.View())
}

func (s *Server) handleGetWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, _, apiE := s.workspaceAccess(r, r.PathValue("wid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	writeJSON(w, http.StatusOK, ws.View())
}

func (s *Server) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, _, apiE := s.workspaceAccess(r, r.PathValue("wid"), RoleAdmin)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	if err := s.store.SetWorkspaceCleanup(ctx, ws.ID, false); err != nil {
		slog.Error("record workspace cleanup", "workspace_id", ws.ID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "cleanup_pending", "retry workspace deletion")
		return
	}
	if s.runner != nil && (ws.ContainerID != "" || ws.Volume != "") {
		if err := s.runner.Destroy(ctx, WorkerInstance{URL: ws.WorkerURL, ContainerID: ws.ContainerID, Volume: ws.Volume}); err != nil {
			writeError(w, http.StatusBadGateway, "destroy_failed", "could not destroy workspace worker")
			return
		}
		if err := s.store.SetWorkspaceCleanup(ctx, ws.ID, true); err != nil {
			slog.Error("clear destroyed worker refs", "workspace_id", ws.ID, "error", err)
			writeError(w, http.StatusServiceUnavailable, "cleanup_pending", "retry workspace deletion")
			return
		}
	}
	files, err := s.store.ListFilesByWorkspace(ctx, ws.ID)
	if err == nil {
		for _, f := range files {
			if f.ObjectKey != "" {
				if err = s.objects.Delete(ctx, f.ObjectKey); err != nil {
					break
				}
			}
		}
	}
	if err == nil {
		err = s.store.DeleteWorkspace(ctx, ws.ID)
	}
	if err != nil {
		slog.Error("workspace cleanup pending", "workspace_id", ws.ID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "cleanup_pending", "retry workspace deletion")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	ws, _, apiE := s.workspaceAccess(r, r.PathValue("wid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	sessions, err := s.store.CountSessions(r.Context(), ws.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not count sessions")
		return
	}
	storage, err := s.store.SumFileBytes(r.Context(), ws.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not compute storage usage")
		return
	}
	day := s.now().UTC().Format("2006-01-02")
	prompts, err := s.store.GetDailyPrompts(r.Context(), ws.ID, day)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load prompt usage")
		return
	}
	writeJSON(w, http.StatusOK, Usage{WorkspaceID: ws.ID, Sessions: sessions, StorageBytes: storage, DailyPrompts: prompts, Day: day, Quotas: ws.Quotas})
}

func validSessionID(id string) bool {
	if len(id) == 0 || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	for _, ch := range id {
		if !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' && ch != '.' {
			return false
		}
	}
	return true
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	ws, _, apiE := s.workspaceAccess(r, r.PathValue("wid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	sessions, err := s.store.ListSessions(r.Context(), ws.ID, currentPrincipal(r).User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not list sessions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	ws, _, apiE := s.workspaceAccess(r, r.PathValue("wid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	body, apiE := readBodyLimited(w, r, 1<<20)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	var requested struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := unmarshalJSON(body, &requested); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
			return
		}
	}
	if requested.ID != "" && !validSessionID(requested.ID) {
		writeError(w, http.StatusBadRequest, "invalid_session_id", "session id may contain letters, digits, dot, underscore, and hyphen")
		return
	}
	if requested.ID == "" {
		requested.ID = newID()
	}
	body, err := marshalJSON(requested)
	if err != nil {
		writeError(w, 400, "invalid_json", "invalid session")
		return
	}
	s.createOwnedSession(w, r, ws, requested.ID, "/sessions", body, false)
}

func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	body, apiE := readBodyLimited(w, r, 1<<20)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	// The worker generates the branch UUID. Reserve a quota slot until it replies.
	s.createOwnedSession(w, r, ws, newID(), workerSessionPath(rec.ID, "/fork"), body, true)
}

func (s *Server) createOwnedSession(w http.ResponseWriter, r *http.Request, ws Workspace, id, path string, body []byte, fork bool) {
	nonce := newID()
	if err := s.store.reserveSession(r.Context(), ws.ID, id, nonce, ws.Quotas.MaxSessions); err != nil {
		switch {
		case errors.Is(err, ErrQuota):
			writeError(w, 429, "quota_exceeded", "workspace session quota exceeded")
		case errors.Is(err, ErrConflict):
			writeError(w, 409, "session_exists", "session id already exists")
		default:
			writeError(w, 500, "internal_error", "could not reserve session")
		}
		return
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if err := s.store.releaseReservation(ctx, ws.ID, id, nonce); err != nil {
			slog.Error("release session reservation", "workspace_id", ws.ID, "session_id", id, "error", err)
		}
	}()
	headers := forwardedHeaders(r)
	headers.Set("Content-Type", "application/json")
	if !fork {
		headers.Set("If-None-Match", "*")
	}
	resp, err := s.callWorker(r, ws, http.MethodPost, path, body, headers)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	respBody, err := readWorkerBody(resp.Body, 2<<20)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "could not read worker response")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
		return
	}
	var session struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := unmarshalJSON(respBody, &session); err != nil || !validSessionID(session.ID) || resp.StatusCode != http.StatusCreated || (!fork && (session.ID != id || resp.Header.Get("Mote-Session-Created") != "true")) {
		writeError(w, http.StatusBadGateway, "worker_error", "worker returned an invalid session")
		return
	}
	now := s.now().UTC()
	rec := SessionRecord{ID: session.ID, WorkspaceID: ws.ID, UserID: currentPrincipal(r).User.ID, Title: session.Title, CreatedAt: now, UpdatedAt: now}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()
	if err := s.store.finishSession(ctx, rec, id, nonce); err != nil {
		// Roll back the worker session when ownership could not be recorded.
		if !errors.Is(err, ErrConflict) {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer stop()
			rollback, e := s.callWorker(r.WithContext(cleanup), ws, http.MethodDelete, workerSessionPath(session.ID, ""), nil, nil)
			if e != nil {
				slog.Error("session rollback failed", "session_id", session.ID, "error", e)
			} else {
				defer func() {
					if closeErr := rollback.Body.Close(); closeErr != nil {
						slog.Warn("close rollback response", "error", closeErr)
					}
				}()
				if rollback.StatusCode >= 300 {
					slog.Error("session rollback rejected", "session_id", session.ID, "status", rollback.StatusCode)
				}
			}
		}
		if errors.Is(err, ErrConflict) {
			writeError(w, http.StatusConflict, "session_exists", "session id already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "could not record session ownership")
		return
	}
	committed = true
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// Serialize worker side effects per session. Bounded stripes avoid retaining client IDs.
func (s *Server) lockFiles(wid, sid string) func() {
	lock := &s.fileLocks[maphash.String(s.lockSeed, wid+"/"+sid)%uint64(len(s.fileLocks))]
	lock.Lock()
	return lock.Unlock
}
func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	defer s.lockFiles(r.PathValue("wid"), r.PathValue("sid"))()
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	resp, err := s.callWorker(r, ws, http.MethodDelete, workerSessionPath(rec.ID, ""), nil, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		copyWorkerResponse(w, resp)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	if err := s.store.markCleanup(ctx, ws.ID, rec.ID); err != nil {
		slog.Error("record session cleanup", "session_id", rec.ID, "error", err)
		writeError(w, 503, "cleanup_pending", "retry session deletion")
		return
	}
	files, err := s.store.ListFilesBySession(ctx, ws.ID, rec.ID)
	if err == nil {
		for _, f := range files {
			if f.ObjectKey != "" {
				if err = s.objects.Delete(ctx, f.ObjectKey); err != nil {
					break
				}
			}
		}
	}
	if err == nil {
		err = s.store.DeleteSession(ctx, ws.ID, rec.ID)
	}
	if err != nil {
		slog.Error("session cleanup pending", "workspace_id", ws.ID, "session_id", rec.ID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "cleanup_pending", "retry session deletion")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleProxySessionGet(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	suffix := strings.TrimPrefix(r.URL.Path, "/api/workspaces/"+url.PathEscape(r.PathValue("wid"))+"/sessions/"+url.PathEscape(rec.ID))
	if suffix == r.URL.Path {
		writeError(w, http.StatusBadRequest, "invalid_path", "could not derive worker path")
		return
	}
	if q := r.URL.RawQuery; q != "" {
		suffix += "?" + q
	}
	resp, err := s.callWorker(r, ws, http.MethodGet, workerSessionPath(rec.ID, suffix), nil, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	copyWorkerResponse(w, resp)
}

func (s *Server) handleProxySessionPost(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	body, apiE := readBodyLimited(w, r, 1<<20)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	suffix := strings.TrimPrefix(r.URL.Path, "/api/workspaces/"+url.PathEscape(r.PathValue("wid"))+"/sessions/"+url.PathEscape(rec.ID))
	if suffix == r.URL.Path {
		writeError(w, http.StatusBadRequest, "invalid_path", "could not derive worker path")
		return
	}
	headers := forwardedHeaders(r)
	resp, err := s.callWorker(r, ws, http.MethodPost, workerSessionPath(rec.ID, suffix), body, headers)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	copyWorkerResponse(w, resp)
}

func forwardedHeaders(r *http.Request) http.Header {
	headers := http.Header{}
	for _, key := range []string{"Content-Type", "Idempotency-Key", "X-Request-ID", "Last-Event-ID"} {
		if v := r.Header.Get(key); v != "" {
			headers.Set(key, v)
		}
	}
	return headers
}

func (s *Server) handleRenameSession(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	body, apiE := readBodyLimited(w, r, 1<<20)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	resp, err := s.callWorker(r, ws, http.MethodPost, workerSessionPath(rec.ID, "/rename"), body, forwardedHeaders(r))
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var parsed struct {
			Title string `json:"title"`
			Name  string `json:"name"`
		}
		_ = unmarshalJSON(body, &parsed)
		title := parsed.Title
		if title == "" {
			title = parsed.Name
		}
		if title != "" {
			_ = s.store.UpdateSessionTitle(r.Context(), ws.ID, rec.ID, title)
		}
	}
	copyWorkerResponse(w, resp)
}

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	body, apiE := readBodyLimited(w, r, 2<<20)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	charge := promptCharge{workspace: ws.ID, session: rec.ID, day: s.now().UTC().Format("2006-01-02")}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		var input map[string]any
		if err := unmarshalJSON(body, &input); err != nil {
			writeError(w, 400, "invalid_json", "invalid prompt")
			return
		}
		delete(input, "wait")
		delete(input, "queue_mode")
		canonical, err := json.Marshal(input, json.Deterministic(true))
		if err != nil {
			writeError(w, 400, "invalid_json", "invalid prompt")
			return
		}
		charge.key = hashToken(key)
		charge.digest = hashToken(string(canonical))
		// Serialize a first attempt with its retries until we know whether to refund it.
		lock := &s.promptLocks[maphash.String(s.lockSeed, ws.ID+rec.ID+charge.key)%uint64(len(s.promptLocks))]
		lock.Lock()
		defer lock.Unlock()
	}
	charged, err := s.store.reservePrompt(r.Context(), charge, ws.Quotas.MaxDailyPrompts)
	if err != nil {
		switch {
		case errors.Is(err, ErrQuota):
			writeError(w, 429, "quota_exceeded", "workspace daily prompt quota exceeded")
		case errors.Is(err, ErrConflict):
			writeError(w, 409, "idempotency_conflict", "key reused with different request")
		default:
			writeError(w, 500, "internal_error", "could not reserve prompt quota")
		}
		return
	}
	resp, err := s.callWorkerWithClient(s.promptClient, r, ws, http.MethodPost, workerSessionPath(rec.ID, "/prompt"), body, forwardedHeaders(r))
	shouldRefund := false
	if charged {
		if resp != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
			shouldRefund = true
		} else if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			shouldRefund = true
		}
	}
	if shouldRefund {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if e := s.store.refundPrompt(ctx, charge); e != nil {
			slog.Error("refund prompt quota", "workspace_id", ws.ID, "session_id", rec.ID, "error", e)
		}
	}
	if err != nil {
		writeError(w, 502, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	copyWorkerResponse(w, resp)
}
