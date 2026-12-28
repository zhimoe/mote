package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/core/sessionbus"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"
)

type rateBudget struct {
	mu              sync.Mutex
	start           time.Time
	requests, heavy int
}

func (b *rateBudget) allow(heavy bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if time.Since(b.start) >= time.Second {
		b.start = time.Now()
		b.requests = 0
		b.heavy = 0
	}
	b.requests++
	if heavy {
		b.heavy++
	}
	return b.requests <= 128 && (!heavy || b.heavy <= 12)
}
func (s *Server) admit(w http.ResponseWriter, r *http.Request) bool {
	heavy := r.Method != http.MethodGet && r.Method != http.MethodHead && (strings.HasSuffix(r.Pattern, "/retry") || strings.HasSuffix(r.Pattern, "/compact") || strings.HasSuffix(r.Pattern, "/reload") || strings.HasSuffix(r.Pattern, "/prompt") || strings.HasSuffix(r.Pattern, "/goal"))
	if !s.rate.allow(heavy) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, 429, map[string]string{"error": "rate limit exceeded"})
		return false
	}
	if (r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodPut) && !strings.HasSuffix(r.Pattern, "/uploads") {
		limit := int64(1 << 20)
		if strings.HasSuffix(r.Pattern, "/prompt") {
			limit = 2 << 20
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			code := 400
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				code = 413
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return false
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
	}
	return true
}

func deliver[T any](mu *sync.Mutex, pending map[string]pendingReply[T], id, sid string, value T) bool {
	mu.Lock()
	p, ok := pending[id]
	if !ok || sid != "" && sid != p.sessionID {
		mu.Unlock()
		return false
	}
	delete(pending, id)
	mu.Unlock()
	// Hooks use unbuffered channels. A successful send means the waiter
	// actually received the decision before cancellation.
	if p.done == nil {
		return false
	}
	select {
	case p.ch <- value:
		return true
	case <-p.done:
		return false
	}
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	purge := r.URL.Query().Get("purge_files") == "true"
	if purge && (s.bearerToken == "" || !s.rt.FilesEnabled()) {
		fileError(w, os.ErrPermission)
		return
	}
	var retained int
	id := r.PathValue("id")
	err := s.bus.CloseSession(id, func() error {
		if _, err := s.rt.Store.GetSession(r.Context(), id); err != nil {
			return store.ErrNotFound
		}
		if purge {
			var err error
			retained, err = s.rt.DeleteAndPurge(r.Context(), id)
			return err
		}
		return s.rt.DeleteSession(r.Context(), id)
	})
	switch {
	case errors.Is(err, sessionbus.ErrSessionBusy), errors.Is(err, runtime.ErrSessionBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "session busy"})
		return
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete failed"})
		return
	}
	s.keyMu.Lock()
	delete(s.keys, id)
	s.keyMu.Unlock()
	if purge {
		w.Header().Set("Mote-Retained-Uploads", strconv.Itoa(retained))
	}
	w.WriteHeader(204)
}

type requestKey struct{ turn, digest string }

func digest(value string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(value))) }

func (s *Server) recoverQueue(q store.JobStore) {
	jobs, err := q.RecoverJobs(s.lifetime)
	if err != nil {
		if s.lifetime.Err() == nil {
			s.logger.Error("recover turn jobs", "error", err)
		}
		return
	}
	for _, job := range jobs {
		if _, _, err := s.startTurn(s.lifetime, job, false); err != nil && s.lifetime.Err() == nil {
			s.logger.Warn("resume queued turn", "error", err)
		}
	}
	if db, ok := q.(interface {
		WaitingSessions(context.Context) ([]string, error)
	}); ok {
		ids, err := db.WaitingSessions(s.lifetime)
		if err != nil {
			if s.lifetime.Err() == nil {
				s.logger.Error("list waiting sessions", "error", err)
			}
			return
		}
		for _, sid := range ids {
			b := s.brokerFor(sid)
			b.Lock()
			s.advanceLocked(b, sid, false)
		}
	}
}

// The worker claims a durable job before running any user code.
func (s *Server) worker(ctx context.Context, j store.Job, cancel context.CancelFunc, run func(string) (protocol.TurnTrace, error)) (protocol.TurnTrace, error) {
	owner := uuid.New().String()
	if s.jobs != nil {
		if err := s.jobs.Lease(s.lifetime, j, owner); err != nil {
			return protocol.TurnTrace{}, err
		}
		done := make(chan struct{})
		defer close(done)
		go func() {
			tick := time.NewTicker(15 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-tick.C:
					if err := s.jobs.Lease(ctx, j, owner); err != nil {
						cancel()
						return
					}
				}
			}
		}()
	}
	return run(owner)
}
