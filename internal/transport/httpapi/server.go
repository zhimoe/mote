package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/json/v2"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/core/sessionbus"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/version"
)

//go:embed webui.html
var webUIHTML []byte

const (
	ringBufferSize        = 512
	subQueueSize          = 128
	maxSocketTickets      = 512
	socketTicketTTL       = 30 * time.Second
	defaultInteractionTTL = 10 * time.Minute
)

// PendingInteraction describes an active approval or question waiting for user action.
type PendingInteraction struct {
	ID              string                 `json:"id"`
	Kind            string                 `json:"kind"`
	Workspace       string                 `json:"workspace"`
	SessionID       string                 `json:"session_id"`
	ParentSessionID string                 `json:"parent_session_id,omitempty"`
	SessionTitle    string                 `json:"session_title,omitempty"`
	AgentProfile    string                 `json:"agent_profile,omitempty"`
	TurnID          string                 `json:"turn_id,omitempty"`
	ToolName        string                 `json:"tool_name,omitempty"`
	RiskLevel       string                 `json:"risk_level,omitempty"`
	Summary         string                 `json:"summary,omitempty"`
	Reason          string                 `json:"reason,omitempty"`
	Diff            string                 `json:"diff,omitempty"`
	Args            map[string]any         `json:"args,omitempty"`
	Question        string                 `json:"question,omitempty"`
	Options         []string               `json:"options,omitempty"`
	Multiple        bool                   `json:"multiple,omitzero"`
	AllowOther      bool                   `json:"allow_other,omitzero"`
	Questions       []protocol.AskQuestion `json:"questions,omitempty"`
	CreatedAt       time.Time              `json:"created_at"`
	ExpiresAt       time.Time              `json:"expires_at,omitzero"`
}

type pendingReply[T any] struct {
	sessionID string
	ch        chan T
	done      <-chan struct{}
	item      PendingInteraction
}

type socketTicket struct {
	sessionID string
	expiresAt time.Time
}

// Server exposes the Mote Agent Kernel over HTTP + SSE + WebSocket and serves the embedded Web Terminal UI.
type Server struct {
	metrics     serverMetrics
	logger      *slog.Logger
	rate        rateBudget
	jobs        store.JobStore
	workers     chan struct{}
	rt          *runtime.Runtime
	bearerToken string
	enableWebUI bool
	lifetime    context.Context
	stop        context.CancelFunc
	turnsMu     sync.Mutex
	turns       sync.WaitGroup
	stopped     chan struct{}

	keyMu sync.Mutex
	keys  map[string]map[string]requestKey
	bus   *sessionbus.Bus

	approvalsMu sync.Mutex
	approvals   map[string]pendingReply[protocol.ApprovalDecision]

	asksMu sync.Mutex
	asks   map[string]pendingReply[protocol.AskResponse]

	ticketsMu sync.Mutex
	tickets   map[string]socketTicket
}

func NewServer(rt *runtime.Runtime, bearerToken string, enableWebUI bool) *Server {
	return NewServerWithLogger(rt, bearerToken, enableWebUI, slog.Default())
}

func NewServerWithLogger(rt *runtime.Runtime, bearerToken string, enableWebUI bool, logger *slog.Logger) *Server {
	if rt.Redactor != nil {
		rt.Redactor.AddSecrets(bearerToken)
	}
	lifetime, stop := context.WithCancel(context.Background())
	s := &Server{logger: logger, workers: make(chan struct{}, 8),
		rt:          rt,
		bearerToken: strings.TrimSpace(bearerToken),
		enableWebUI: enableWebUI,
		lifetime:    lifetime,
		stop:        stop,
		stopped:     make(chan struct{}),
		bus:         sessionbus.New(lifetime, rt.Store),
		keys:        make(map[string]map[string]requestKey),
		approvals:   make(map[string]pendingReply[protocol.ApprovalDecision]),
		asks:        make(map[string]pendingReply[protocol.AskResponse]),
		tickets:     make(map[string]socketTicket),
	}
	rt.SetBackgroundInteractionFactory(s.backgroundInteractionHooks)
	// HTTP queue mutations publish combined runtime+job queue_update frames
	// directly under broker.Lock(); forward only out-of-band background notices.
	rt.SetEventSink(func(ev protocol.Event) {
		if ev.Type == protocol.EventNotice && ev.SessionID != "" && s.lifetime.Err() == nil {
			s.brokerFor(ev.SessionID).publish(ev)
		}
	})
	if q, ok := rt.Store.(store.JobStore); ok && rt.HasEngine() {
		s.jobs = q
		s.recoverQueue(q)
		if db, ok := s.rt.Store.(scheduleStore); ok {
			s.turns.Go(func() { s.scheduleLoop(db) })
		}
		s.turns.Go(func() {
			tick := time.NewTicker(30 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-s.lifetime.Done():
					return
				case <-tick.C:
					s.recoverQueue(q)
				}
			}
		})
	}
	return s
}

// Shutdown closes streams and waits for active turns to record their terminal status.
func (s *Server) Shutdown(ctx context.Context) error {
	s.turnsMu.Lock()
	if s.lifetime.Err() == nil {
		s.rt.SetBackgroundInteractionFactory(nil)
		s.rt.SetEventSink(nil)
		s.stop()
		go func() {
			s.turns.Wait()
			s.bus.Clear()
			s.keyMu.Lock()
			clear(s.keys)
			s.keyMu.Unlock()
			close(s.stopped)
		}()
	}
	s.turnsMu.Unlock()
	select {
	case <-s.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) brokerFor(sessionID string) *sessionBroker {
	return &sessionBroker{Session: s.bus.For(sessionID)}
}

// Handler builds the HTTP router using Go 1.27 method-aware ServeMux patterns.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.probes(mux)
	mux.HandleFunc("POST /api/v1/sessions/{id}/schedules", s.auth(s.handleSchedules))
	mux.HandleFunc("GET /api/v1/sessions/{id}/schedules", s.auth(s.handleSchedules))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/schedules/{task}", s.auth(s.handleSchedules))
	mux.HandleFunc("POST /api/v1/sessions/{id}/goal", s.auth(s.handleGoal))
	mux.HandleFunc("GET /api/v1/sessions/{id}/goal", s.auth(s.handleGoal))
	mux.HandleFunc("GET /api/v1/sessions/{id}/goal/recovery", s.auth(s.handleGoalRecovery))
	mux.HandleFunc("POST /api/v1/sessions/{id}/goal/stop", s.auth(s.handleStopGoal))
	if s.bearerToken != "" {
		mux.HandleFunc("GET /metrics", s.auth(s.handleMetrics))
	}

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": version.Version})
	})

	if s.enableWebUI {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			_, _ = w.Write(webUIHTML)
		})
	}

	mux.HandleFunc("GET /api/v1/doctor", s.auth(s.handleDoctor))
	mux.HandleFunc("GET /api/v1/audit", s.auth(s.handleAudit))
	mux.HandleFunc("POST /api/v1/model", s.auth(s.handleSwitchModel))
	mux.HandleFunc("POST /api/v1/mode", s.auth(s.handleSetMode))
	mux.HandleFunc("POST /api/v1/reload", s.auth(s.handleReload))

	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.auth(s.handleDelete))
	mux.HandleFunc("GET /api/v1/sessions", s.auth(s.handleListSessions))
	mux.HandleFunc("POST /api/v1/sessions", s.auth(s.handleCreateSession))
	mux.HandleFunc("GET /api/v1/sessions/{id}/messages", s.auth(s.handleListMessages))
	mux.HandleFunc("GET /api/v1/sessions/{id}/traces", s.auth(s.handleListTraces))
	mux.HandleFunc("GET /api/v1/sessions/{id}/state", s.auth(s.handleSessionState))
	mux.HandleFunc("GET /api/v1/sessions/{id}/runs/{turnID}", s.auth(s.handleTurnRun))
	mux.HandleFunc("POST /api/v1/sessions/{id}/runs/{turnID}/retry", s.auth(s.handleRetry))
	mux.HandleFunc("POST /api/v1/sessions/{id}/prompt", s.auth(s.handlePrompt))
	mux.HandleFunc("POST /api/v1/sessions/{id}/steer", s.auth(s.handleSteer))
	mux.HandleFunc("POST /api/v1/sessions/{id}/cancel", s.auth(s.handleCancel))
	mux.HandleFunc("POST /api/v1/sessions/{id}/compact", s.auth(s.handleCompact))
	mux.HandleFunc("POST /api/v1/sessions/{id}/fork", s.auth(s.handleFork))
	mux.HandleFunc("POST /api/v1/sessions/{id}/rewind", s.auth(s.handleRewind))
	mux.HandleFunc("GET /api/v1/sessions/{id}/events", s.auth(s.handleSSE))
	mux.HandleFunc("POST /api/v1/sessions/{id}/ws-ticket", s.auth(s.handleSocketTicket))
	mux.HandleFunc("GET /api/v1/sessions/{id}/ws", s.auth(s.handleWS))

	mux.HandleFunc("GET /api/v1/pending", s.auth(s.handlePendingInteractions))
	mux.HandleFunc("POST /api/v1/approvals/{id}", s.auth(s.handleApproval))
	mux.HandleFunc("POST /api/v1/asks/{id}", s.auth(s.handleAsk))

	s.hostRoutes(mux)
	s.fileRoutes(mux)
	return securityHeaders(s.loopbackGuard(mux))
}

func isLoopbackHostHeader(hostport string) bool {
	h := strings.TrimSpace(hostport)
	if h == "" {
		return false
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func (s *Server) loopbackGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.bearerToken == "" {
			// Enforce loopback Host header on all real socket connections (and explicit
			// non-default Host headers in unit tests) to block DNS rebinding attacks.
			if r.Context().Value(http.LocalAddrContextKey) != nil || !strings.EqualFold(r.Host, "example.com") {
				if !isLoopbackHostHeader(r.Host) {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden host"})
					return
				}
			}
			if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-origin request rejected"})
				return
			}
			if rawOrigin := strings.TrimSpace(r.Header.Get("Origin")); rawOrigin != "" {
				origin, err := url.Parse(rawOrigin)
				if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || !strings.EqualFold(origin.Host, r.Host) {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-origin request rejected"})
					return
				}
			}
			switch r.Method {
			case http.MethodPost, http.MethodPut, http.MethodPatch:
				if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
					mediaType, _, err := mime.ParseMediaType(ct)
					if err != nil || (mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json")) {
						writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "Content-Type must be application/json"})
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.bearerToken != "" {
			got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				got = ""
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.bearerToken)) != 1 {
				if r.Pattern != "GET /api/v1/sessions/{id}/ws" || !s.consumeSocketTicket(r.URL.Query().Get("ticket"), r.PathValue("id")) {
					writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
					return
				}
			}
		}
		if s.admit(w, r) {
			id := s.requestID(r.Header.Get("X-Request-ID"))
			r.Header.Set("X-Request-ID", id)
			w.Header().Set("X-Request-ID", id)
			next(w, r)
		}
	}
}

func (s *Server) handleSocketTicket(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if _, err := s.rt.Store.GetSession(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
		return
	}
	now := time.Now()
	token := rand.Text()
	s.ticketsMu.Lock()
	maps.DeleteFunc(s.tickets, func(_ string, ticket socketTicket) bool { return !now.Before(ticket.expiresAt) })
	if len(s.tickets) >= maxSocketTickets {
		s.ticketsMu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many pending WebSocket tickets"})
		return
	}
	s.tickets[token] = socketTicket{sessionID: sid, expiresAt: now.Add(socketTicketTTL)}
	s.ticketsMu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"ticket": token})
}

func (s *Server) consumeSocketTicket(token, sessionID string) bool {
	s.ticketsMu.Lock()
	defer s.ticketsMu.Unlock()
	ticket, ok := s.tickets[token]
	if !ok || ticket.sessionID != sessionID || !time.Now().Before(ticket.expiresAt) {
		return false
	}
	delete(s.tickets, token)
	return true
}

func (s *Server) handleDoctor(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.rt.Doctor())
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("session_id")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	events, err := s.rt.Store.ListAudit(r.Context(), sid, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit_events": events})
}

func (s *Server) handleSwitchModel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session  string `json:"session_id"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if _, err := s.rt.Store.GetSession(r.Context(), body.Session); err != nil {
		writeJSON(w, 400, map[string]string{"error": "valid session_id required"})
		return
	}
	if err := s.rt.SwitchSessionModel(body.Session, body.Provider, body.Model); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	p, m := s.rt.SessionModel(body.Session)
	writeJSON(w, http.StatusOK, map[string]any{"provider": p, "model": m})
}

func (s *Server) handleSetMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session_id"`
		Mode    string `json:"mode"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if _, err := s.rt.Store.GetSession(r.Context(), body.Session); err != nil {
		writeJSON(w, 400, map[string]string{"error": "valid session_id required"})
		return
	}
	mode, err := s.rt.SetSessionMode(r.Context(), body.Session, body.Mode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "mode": s.rt.Policy.SessionMode(body.Session)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mode": mode})
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if err := s.rt.Reload(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.rt.Doctor())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		slog.Error("encode HTTP response", "error", err)
		status = http.StatusInternalServerError
		b = []byte(`{"error":"response encoding failed"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
