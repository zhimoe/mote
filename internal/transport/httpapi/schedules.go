package httpapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

type scheduleStore interface {
	GetSession(context.Context, string) (protocol.Session, error)
	AddSchedule(context.Context, store.Schedule) error
	RemoveSchedule(context.Context, string, string) error
	Schedules(context.Context, string, time.Time) ([]store.Schedule, error)
	AdvanceSchedule(context.Context, store.Schedule, time.Time) error
}

const maxSchedulesPerSession = 64

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	db, ok := s.rt.Store.(scheduleStore)
	if !ok {
		http.Error(w, "SQLite required", 501)
		return
	}
	sid := r.PathValue("id")
	ctx := r.Context()
	sess, err := db.GetSession(ctx, sid)
	if err != nil || sess.AgentProfile != "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case "DELETE":
		if err := db.RemoveSchedule(ctx, sid, r.PathValue("task")); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "schedule not found"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete failed"})
			return
		}
		w.WriteHeader(204)
	case "GET":
		jobs, err := db.Schedules(ctx, sid, time.Time{})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list failed"})
			return
		}
		writeJSON(w, 200, jobs)
	case "POST":
		existing, err := db.Schedules(ctx, sid, time.Time{})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list failed"})
			return
		}
		if len(existing) >= maxSchedulesPerSession {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many schedules in session"})
			return
		}
		var in struct {
			Prompt string    `json:"prompt"`
			At     time.Time `json:"at"`
			Every  int       `json:"every_sec"`
			Watch  string    `json:"watch"`
		}
		if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 128<<10), &in, json.RejectUnknownMembers(true)) != nil || strings.TrimSpace(in.Prompt) == "" || in.Every != 0 && (in.Every < 60 || in.Every > 31536000) || in.At.IsZero() && in.Watch == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide prompt and at or watch; every_sec must be 60..31536000"})
			return
		}
		j := store.Schedule{
			ID:        uuid.New().String(),
			SessionID: sid,
			Prompt:    in.Prompt,
			At:        in.At,
			Every:     in.Every,
			Watch:     in.Watch,
		}
		if j.Watch != "" {
			j.Stamp, err = s.rt.WatchStamp(sid, j.Watch)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid watch file"})
				return
			}
			if j.At.IsZero() {
				j.At = time.Now().UTC()
			}
		}
		if err := db.AddSchedule(ctx, j); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save failed"})
			return
		}
		writeJSON(w, 201, j)
	}
}
func (s *Server) scheduleLoop(db scheduleStore) {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.lifetime.Done():
			return
		case now := <-tick.C:
			s.dispatchDue(db, now)
		}
	}
}
func (s *Server) dispatchDue(db scheduleStore, now time.Time) {
	ctx := s.lifetime
	jobs, err := db.Schedules(ctx, "", now)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if ctx.Err() != nil {
			return
		}
		nextStamp := j.Stamp
		if j.Watch != "" {
			stamp, err := s.rt.WatchStamp(j.SessionID, j.Watch)
			if err != nil {
				s.logger.Warn("watch schedule failed", "id", j.ID, "session_id", j.SessionID, "watch", j.Watch, "error", err)
				if advErr := db.AdvanceSchedule(ctx, j, now.Add(15*time.Second)); advErr != nil {
					s.logger.Warn("advance failed watch schedule", "id", j.ID, "error", advErr)
				}
				continue
			}
			if stamp == j.Stamp {
				if advErr := db.AdvanceSchedule(ctx, j, now.Add(5*time.Second)); advErr != nil {
					s.logger.Warn("advance unchanged watch schedule", "id", j.ID, "error", advErr)
				}
				continue
			}
			nextStamp = stamp
		}
		// A crash between durable enqueue and advancement reuses the same key.
		_, _, err := s.startTurn(ctx, store.Job{Run: protocol.TurnRun{SessionID: j.SessionID}, Key: fmt.Sprintf("schedule/%s/%d", j.ID, j.At.UnixMilli()), Prompt: j.Prompt, AllowQueue: true}, false)
		if err != nil {
			s.logger.Warn("dispatch schedule failed", "id", j.ID, "session_id", j.SessionID, "error", err)
			if errors.Is(err, store.ErrNotFound) {
				if rmErr := db.RemoveSchedule(ctx, j.SessionID, j.ID); rmErr != nil {
					s.logger.Warn("remove orphaned schedule", "id", j.ID, "error", rmErr)
				}
			} else if advErr := db.AdvanceSchedule(ctx, j, now.Add(30*time.Second)); advErr != nil {
				s.logger.Warn("backoff schedule failed", "id", j.ID, "error", advErr)
			}
			continue
		}
		j.Stamp = nextStamp
		var next time.Time
		if j.Every > 0 {
			next = now.Add(time.Duration(j.Every) * time.Second)
		}
		if err := db.AdvanceSchedule(ctx, j, next); err != nil {
			s.logger.Warn("advance schedule", "id", j.ID, "error", err)
		}
	}
}
