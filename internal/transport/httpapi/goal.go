package httpapi

import (
	"context"
	"encoding/json/v2"
	"math"
	"net/http"
	"strings"
	"uuid"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
)

func (s *Server) handleStopGoal(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if _, err := s.rt.Store.GetSession(r.Context(), sid); err != nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, 200, map[string]bool{"stopped": s.rt.StopGoal(sid)})
}

func (s *Server) handleGoalRecovery(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	sess, err := s.rt.Store.GetSession(r.Context(), sid)
	if err != nil || sess.AgentProfile != "" {
		http.NotFound(w, r)
		return
	}
	rep, ok, err := s.rt.GoalRecovery(r.Context(), sid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}
func (s *Server) handleGoal(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	sess, err := s.rt.Store.GetSession(r.Context(), sid)
	if err != nil || sess.AgentProfile != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method == "GET" {
		st, ok := s.rt.GoalStatus(sid)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, 200, st)
		return
	}
	var in struct {
		Goal   string  `json:"goal"`
		Verify string  `json:"verify"`
		Cycles int     `json:"max_cycles"`
		Budget float64 `json:"max_cost_usd"`
	}
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 1<<20), &in, json.RejectUnknownMembers(true)) != nil || strings.TrimSpace(in.Goal) == "" || in.Cycles < 0 || math.IsNaN(in.Budget) || math.IsInf(in.Budget, 0) || in.Budget < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid goal"})
		return
	}
	broker := s.brokerFor(sid)
	broker.Lock()
	id := uuid.New().String()
	if broker.ClosedLocked() || broker.ActiveTurnLocked() != "" || !s.rt.ClaimTurn(sid, id) {
		broker.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "session busy"})
		return
	}
	s.turnsMu.Lock()
	if s.lifetime.Err() != nil {
		s.turnsMu.Unlock()
		s.rt.FinishTurn(sid, id)
		broker.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "shutting down"})
		return
	}
	s.turns.Add(1)
	s.turnsMu.Unlock()
	ctx, cancel := context.WithCancel(s.lifetime)
	s.rt.AttachTurnCancel(sid, id, cancel)
	broker.SetTurnLocked(id, cancel)
	broker.Unlock()
	approval, ask := s.interactionHooks(sid, id, broker)
	started := make(chan string, 1)
	go func() {
		defer close(started)
		defer s.turns.Done()
		defer cancel()
		select {
		case s.workers <- struct{}{}:
			defer func() { <-s.workers }()
		case <-ctx.Done():
			broker.Lock()
			broker.ClearTurnLocked()
			s.rt.FinishTurn(sid, id)
			broker.Unlock()
			return
		}
		didStart := false
		st, err := s.rt.RunGoal(ctx, runtime.GoalSpec{
			OnStarted: func(st runtime.GoalState) {
				didStart = true
				started <- st.ID
			},
			SessionID:      sid,
			Goal:           in.Goal,
			VerifyCommand:  in.Verify,
			MaxCycles:      in.Cycles,
			MaxCostUSD:     in.Budget,
			TurnTimeoutSec: s.rt.UnattendedTurnTimeoutSec(),
			ApprovalHook:   approval,
			AskHook:        ask,
		}, func(ev protocol.Event) {
			if ev.Type != protocol.EventApprovalRequired && ev.Type != protocol.EventApprovalResolved {
				broker.publish(ev)
			}
		})
		broker.Lock()
		broker.ClearTurnLocked()
		s.rt.FinishTurn(sid, id)
		if !didStart {
			broker.Unlock()
			return
		}
		succeeded := err == nil && st.Status == runtime.GoalCompleted
		broker.PublishLocked(protocol.Event{SessionID: sid, TurnID: id, Type: protocol.EventNotice, Payload: map[string]any{"kind": "goal_finished", "status": st.Status, "success": succeeded}})
		s.advanceLocked(broker, sid, succeeded)
	}()
	goalID, ok := <-started
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "goal rejected; check session and verification policy"})
		return
	}
	writeJSON(w, 202, map[string]string{"run_id": id, "goal_id": goalID})
}
