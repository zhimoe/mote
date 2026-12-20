package cloud

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Version is the cloud platform release version.
const Version = "1.0.0"

// Server is the stateless cloud control plane HTTP handler. Every request can
// land on any replica: state lives in MySQL, Redis Cluster, COS and sandboxes.
type Server struct {
	cfg          Config
	store        *Store
	cache        *RedisCluster
	objects      ObjectStore
	sandbox      SandboxService
	logger       *slog.Logger
	now          func() time.Time
	workerClient *http.Client
	handler      http.Handler
}

// NewServer constructs the control plane. All replicas must share the same
// MySQL, Redis Cluster, COS, sandbox service, secret key and LLM profile.
func NewServer(cfg Config, store *Store, cache *RedisCluster, objects ObjectStore, sandbox SandboxService, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if err := os.MkdirAll(cfg.TempDir, 0o700); err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:                 nil,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
	}
	s := &Server{
		cfg: cfg, store: store, cache: cache, objects: objects, sandbox: sandbox, logger: logger,
		now:          func() time.Time { return time.Now().UTC() },
		workerClient: &http.Client{Transport: transport},
	}
	s.handler = s.routes()
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /api/capabilities", s.handleCapabilities)

	mux.HandleFunc("POST /api/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.requireAuth(s.handleLogout))
	mux.HandleFunc("GET /api/auth/me", s.requireAuth(s.handleMe))

	mux.HandleFunc("GET /api/sessions", s.requireAuth(s.handleListSessions))
	mux.HandleFunc("POST /api/sessions", s.requireAuth(s.handleCreateSession))
	mux.HandleFunc("GET /api/sessions/{sid}", s.requireAuth(s.handleGetSession))
	mux.HandleFunc("PATCH /api/sessions/{sid}", s.requireAuth(s.handlePatchSession))
	mux.HandleFunc("DELETE /api/sessions/{sid}", s.requireAuth(s.handleDeleteSession))
	mux.HandleFunc("POST /api/sessions/{sid}/prompt", s.requireAuth(s.handlePrompt))
	mux.HandleFunc("POST /api/sessions/{sid}/cancel", s.requireAuth(s.handleCancel))
	mux.HandleFunc("GET /api/sessions/{sid}/events", s.requireAuth(s.handleSessionEvents))
	mux.HandleFunc("POST /api/sessions/{sid}/approvals/{iid}", s.requireAuth(s.handleApproval))
	mux.HandleFunc("POST /api/sessions/{sid}/asks/{iid}", s.requireAuth(s.handleAsk))

	mux.HandleFunc("POST /api/sessions/{sid}/files", s.requireAuth(s.handleUploadFile))
	mux.HandleFunc("GET /api/sessions/{sid}/files", s.requireAuth(s.handleListFiles))
	mux.HandleFunc("DELETE /api/sessions/{sid}/files/{fid}", s.requireAuth(s.handleDeleteFile))
	mux.HandleFunc("GET /api/sessions/{sid}/files/{fid}/content", s.requireAuth(s.handleFileContent))
	mux.HandleFunc("GET /api/sessions/{sid}/files/{fid}/download", s.requireAuth(s.handleFileDownload))

	mux.HandleFunc("GET /api/skills", s.requireAuth(s.handleListSkills))
	mux.HandleFunc("POST /api/skills", s.requireAuth(s.handleUploadSkill))
	mux.HandleFunc("GET /api/skills/{id}", s.requireAuth(s.handleGetSkill))
	mux.HandleFunc("PATCH /api/skills/{id}", s.requireAuth(s.handleUpdateSkill))
	mux.HandleFunc("DELETE /api/skills/{id}", s.requireAuth(s.handleDeleteSkill))

	mux.HandleFunc("GET /api/mcp", s.requireAuth(s.handleListMCP))
	mux.HandleFunc("POST /api/mcp", s.requireAuth(s.handleCreateMCP))
	mux.HandleFunc("PUT /api/mcp/{id}", s.requireAuth(s.handleUpdateMCP))
	mux.HandleFunc("DELETE /api/mcp/{id}", s.requireAuth(s.handleDeleteMCP))
	mux.HandleFunc("POST /api/mcp/{id}/test", s.requireAuth(s.handleTestMCP))

	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "接口不存在")
	})
	mux.Handle("/", s.spaHandler())
	return s.middleware(mux)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w.Header().Set("X-Mote-Instance", s.cfg.InstanceID)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			if recovered := recover(); recovered != nil {
				s.logger.Error("panic serving request", "method", r.Method, "path", r.URL.Path, "panic", recovered)
				if rec.status == 0 {
					writeError(w, http.StatusInternalServerError, "internal_error", "服务内部错误")
				}
			}
			if !strings.HasPrefix(r.URL.Path, "/assets/") && r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
				s.logger.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "bytes", rec.bytes, "ms", time.Since(start).Milliseconds(), "instance", s.cfg.InstanceID)
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "instance": s.cfg.InstanceID, "version": Version})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.store.DB().PingContext(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "mysql unavailable")
		return
	}
	if err := s.cache.Health(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "redis cluster unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "instance": s.cfg.InstanceID})
}
