package httpapi

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	db, ok := s.rt.Store.(*store.SQLiteStore)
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
		if db.RemoveSchedule(ctx, sid, r.PathValue("task")) != nil {
			http.Error(w, "delete failed", 500)
			return
		}
		w.WriteHeader(204)
	case "GET":
		jobs, err := db.Schedules(ctx, sid, time.Time{})
		if err != nil {
			http.Error(w, "list failed", 500)
			return
		}
		writeJSON(w, 200, jobs)
	case "POST":
		var j store.Schedule
		if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 128<<10), &j, json.RejectUnknownMembers(true)) != nil || strings.TrimSpace(j.Prompt) == "" || j.Every != 0 && (j.Every < 60 || j.Every > 31536000) || j.At.IsZero() && j.Watch == "" {
			http.Error(w, "provide prompt and at or watch; every_sec must be 60..31536000", 400)
			return
		}
		j.ID = uuid.New().String()
		j.SessionID = sid
		if j.Watch != "" {
			j.Stamp, err = s.rt.WatchStamp(sid, j.Watch)
			if err != nil {
				http.Error(w, "invalid watch file", 400)
				return
			}
			if j.At.IsZero() {
				j.At = time.Now().UTC()
			}
		}
		if err := db.AddSchedule(ctx, j); err != nil {
			http.Error(w, "save failed", 500)
			return
		}
		writeJSON(w, 201, j)
	}
}
func (s *Server) scheduleLoop(db *store.SQLiteStore) {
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
func (s *Server) dispatchDue(db *store.SQLiteStore, now time.Time) {
	ctx := s.lifetime
	jobs, err := db.Schedules(ctx, "", now)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if ctx.Err() != nil {
			return
		}
		if j.Watch != "" {
			stamp, err := s.rt.WatchStamp(j.SessionID, j.Watch)
			if err != nil || stamp == j.Stamp {
				_ = db.AdvanceSchedule(ctx, j, now.Add(5*time.Second))
				continue
			}
			j.Stamp = stamp
		}
		// A crash between durable enqueue and advancement reuses the same key.
		_, _, err := s.startTurn(ctx, store.Job{Run: protocol.TurnRun{SessionID: j.SessionID}, Key: fmt.Sprintf("schedule/%s/%d", j.ID, j.At.UnixMilli()), Prompt: j.Prompt, AllowQueue: true}, false)
		if err != nil {
			continue
		}
		var next time.Time
		if j.Every > 0 {
			next = now.Add(time.Duration(j.Every) * time.Second)
		}
		if err := db.AdvanceSchedule(ctx, j, next); err != nil {
			s.logger.Warn("advance schedule", "id", j.ID, "error", err)
		}
	}
}
