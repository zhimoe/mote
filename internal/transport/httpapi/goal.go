package httpapi

import (
	"context"
	"encoding/json/v2"
	"net/http"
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
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 1<<20), &in, json.RejectUnknownMembers(true)) != nil || in.Goal == "" || in.Cycles < 0 || in.Budget < 0 {
		http.Error(w, "invalid goal", 400)
		return
	}
	broker := s.brokerFor(sid)
	broker.Lock()
	id := uuid.New().String()
	if broker.ClosedLocked() || broker.ActiveTurnLocked() != "" || !s.rt.ClaimTurn(sid, id) {
		broker.Unlock()
		http.Error(w, "session busy", 409)
		return
	}
	s.turnsMu.Lock()
	if s.lifetime.Err() != nil {
		s.turnsMu.Unlock()
		s.rt.FinishTurn(sid, id)
		broker.Unlock()
		http.Error(w, "shutting down", 503)
		return
	}
	s.turns.Add(1)
	s.turnsMu.Unlock()
	ctx, cancel := context.WithCancel(s.lifetime)
	broker.SetTurnLocked(id, cancel)
	broker.Unlock()
	approval, ask := s.interactionHooks(sid, id, broker)
	started := make(chan string, 1)
	go func() {
		defer close(started)
		defer s.turns.Done()
		defer cancel()
		st, err := s.rt.RunGoal(ctx, runtime.GoalSpec{OnStarted: func(st runtime.GoalState) { started <- st.ID }, SessionID: sid, Goal: in.Goal, VerifyCommand: in.Verify, MaxCycles: in.Cycles, MaxCostUSD: in.Budget, ApprovalHook: approval, AskHook: ask}, func(ev protocol.Event) {
			if ev.Type != protocol.EventApprovalRequired && ev.Type != protocol.EventApprovalResolved {
				broker.publish(ev)
			}
		})
		broker.Lock()
		broker.ClearTurnLocked()
		s.rt.FinishTurn(sid, id)
		broker.PublishLocked(protocol.Event{SessionID: sid, TurnID: id, Type: protocol.EventNotice, Payload: map[string]any{"kind": "goal_finished", "status": st.Status, "success": err == nil}})
		s.advanceLocked(broker, sid, err == nil)
	}()
	goalID, ok := <-started
	if !ok {
		http.Error(w, "goal rejected; check session and verification policy", 409)
		return
	}
	writeJSON(w, 202, map[string]string{"run_id": id, "goal_id": goalID})
}
