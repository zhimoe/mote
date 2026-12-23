package httpapi

import (
	"context"
	"net/http"
	"os"
	"sync"
	"time"
)

type readyFlight struct {
	mu       sync.Mutex
	inFlight bool
	done     chan struct{}
	ok       bool
	windowAt time.Time
	count    int
}

func (f *readyFlight) allow() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if f.windowAt.IsZero() || now.Sub(f.windowAt) >= time.Second {
		f.windowAt = now
		f.count = 0
	}
	f.count++
	return f.count <= 32
}

func (f *readyFlight) check(ctx context.Context, fn func(context.Context) bool) bool {
	f.mu.Lock()
	if f.inFlight {
		done := f.done
		f.mu.Unlock()
		select {
		case <-done:
			f.mu.Lock()
			ok := f.ok
			f.mu.Unlock()
			return ok
		case <-ctx.Done():
			return false
		}
	}
	f.inFlight = true
	done := make(chan struct{})
	f.done = done
	f.mu.Unlock()

	ok := fn(ctx)

	f.mu.Lock()
	f.ok = ok
	f.inFlight = false
	close(done)
	f.mu.Unlock()
	return ok
}

func (s *Server) probes(mux *http.ServeMux) {
	var flight readyFlight
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !flight.allow() {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if !flight.check(ctx, s.ready) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

func (s *Server) ready(ctx context.Context) bool {
	if s.lifetime.Err() != nil || s.rt.Engine == nil || s.rt.Store == nil {
		return false
	}
	if db, ok := s.rt.Store.(interface{ Ping(context.Context) error }); ok && db.Ping(ctx) != nil {
		return false
	}
	if s.rt.MCP != nil && !s.rt.MCP.RequiredReady(ctx) {
		return false
	}
	if s.rt.Config.Workspace == "" {
		return false
	}
	f, err := os.CreateTemp(s.rt.Config.Workspace, ".mote-ready-*")
	if err != nil {
		return false
	}
	closeErr := f.Close()
	return os.Remove(f.Name()) == nil && closeErr == nil && ctx.Err() == nil && s.lifetime.Err() == nil
}
