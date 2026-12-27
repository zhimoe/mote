package httpapi

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"uuid"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.rt.Store.ListSessions(r.Context(), 100)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if r.ContentLength != 0 {
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
	}
	sid := cmp.Or(body.ID, uuid.New().String())
	create := s.rt.EnsureSession
	if r.Header.Get("If-None-Match") == "*" {
		create = s.rt.CreateSession
	}
	sess, err := create(r.Context(), sid, body.Title, "", "")
	if errors.Is(err, store.ErrSessionExists) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "session already exists", "code": "session_exists"})
		return
	}
	if err == nil && r.Header.Get("If-None-Match") == "*" {
		w.Header().Set("Mote-Session-Created", "true")
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	b := s.brokerFor(sid)
	b.Lock()
	msgs, err := s.rt.Store.ListBranch(r.Context(), sid, "")
	cursor := b.LastSeqLocked()
	draft := b.DraftLocked()
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == protocol.RoleAssistant {
		draft = ""
	}
	b.Unlock()
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "last_seq": cursor, "draft": draft})
}

func (s *Server) handleListTraces(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	traces, err := s.rt.Store.ListTraces(r.Context(), sid, 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"traces": traces})
}

func (s *Server) handleSessionState(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if _, err := s.rt.Store.GetSession(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
		return
	}
	if err := s.rt.HydrateSession(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	state := s.brokerFor(sid).state()
	if s.rt.HasEngine() {
		state.Provider, state.Model = s.rt.SessionModel(sid)
		state.ThinkingLevel = s.rt.ThinkingLevel(sid)
	}
	if s.rt.Policy != nil {
		state.Mode = s.rt.Policy.SessionMode(sid)
	}
	if s.rt.HasEngine() {
		if steering, followUp, err := s.rt.ListQueue(r.Context(), sid); err == nil {
			state.Steering = steering
			state.FollowUp = followUp
			state.PendingQueueCount = len(steering) + len(followUp)
		}
	}
	traces, err := s.rt.Store.ListTraces(r.Context(), sid, 1)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not load the latest turn"})
		return
	}
	if len(traces) > 0 {
		trace := traces[0]
		state.LastTurn = &turnSummary{TurnID: trace.TurnID, StopReason: trace.StopReason, FinishedAt: trace.FinishedAt, DurationMS: trace.DurationMS}
	}
	run, err := s.getTurnRun(r.Context(), sid, "")
	if err == nil {
		state.LatestRun = &run
	} else if !errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not load the latest run"})
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleTurnRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.getTurnRun(r.Context(), r.PathValue("id"), r.PathValue("turnID"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "run not found"})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not load the run"})
	default:
		writeJSON(w, http.StatusOK, run)
	}
}

func (s *Server) getTurnRun(ctx context.Context, sid, turnID string) (protocol.TurnRun, error) {
	broker := s.brokerFor(sid)
	broker.Lock()
	defer broker.Unlock()
	run, err := s.rt.Store.GetTurnRun(ctx, sid, turnID)
	if err == nil && run.Status == protocol.TurnRunRunning && broker.ActiveTurnLocked() != run.TurnID {
		run.Status = protocol.TurnRunInterrupted
	}
	return run, err
}

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		QueueMode string                     `json:"queue_mode"`
		Prompt    string                     `json:"prompt"`
		Wait      bool                       `json:"wait"`
		Schema    any                        `json:"output_schema"`
		Images    []protocol.ImageAttachment `json:"images"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if len(body.Images) > 4 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "at most 4 images are supported"})
		return
	}
	for _, img := range body.Images {
		if !strings.HasPrefix(img.MIMEType, "image/") || strings.TrimSpace(img.Data) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "each image needs image/* mime_type and base64 data"})
			return
		}
	}
	switch body.QueueMode {
	case "", "reject":
	case "enqueue":
		if body.Wait {
			writeJSON(w, 400, map[string]string{"error": "enqueue requires wait=false"})
			return
		}
	case "steer":
		if body.Wait || len(body.Images) > 0 || body.Schema != nil || r.Header.Get("Idempotency-Key") != "" || strings.TrimSpace(body.Prompt) == "" {
			writeJSON(w, 400, map[string]string{"error": "steer accepts a text prompt only"})
			return
		}
		s.steer(w, r, body.Prompt)
		return
	default:
		writeJSON(w, 400, map[string]string{"error": "invalid queue_mode"})
		return
	}
	schema := runtime.SchemaText(body.Schema)
	if err := runtime.ValidateSchema(schema); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	trace, status, err := s.startTurn(r.Context(), store.Job{RequestID: r.Header.Get("X-Request-ID"), AllowQueue: body.QueueMode == "enqueue", Schema: schema, Run: protocol.TurnRun{SessionID: sid}, Prompt: body.Prompt, Images: body.Images, Key: r.Header.Get("Idempotency-Key")}, body.Wait)
	if err != nil {
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, status, map[string]any{"session_id": sid, "trace": trace})
}

func (s *Server) handleSteer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Instruction string `json:"instruction"`
		Text        string `json:"text"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	s.steer(w, r, cmp.Or(body.Instruction, body.Text))
}
func (s *Server) steer(w http.ResponseWriter, r *http.Request, text string) {
	sid := r.PathValue("id")
	decision, err := s.rt.SubmitInput(r.Context(), runtime.SubmitInput{
		SessionID: sid,
		Text:      text,
		Mode:      runtime.SubmitStartOrSteer,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, runtime.ErrStaleTurn) || errors.Is(err, runtime.ErrTurnCancelling) || errors.Is(err, runtime.ErrSessionBusy) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": decision.Reason})
		return
	}
	if decision.Outcome == "started" {
		trace, status, startErr := s.startTurn(r.Context(), store.Job{
			RequestID: r.Header.Get("X-Request-ID"),
			Run:       protocol.TurnRun{SessionID: sid, TurnID: decision.TurnID},
			Prompt:    text,
		}, false)
		if startErr != nil {
			s.rt.FinishTurn(sid, decision.TurnID)
			writeJSON(w, status, map[string]any{"error": startErr.Error()})
			return
		}
		writeJSON(w, status, map[string]any{"ok": true, "outcome": "started", "session_id": sid, "trace": trace})
		return
	}
	var item *protocol.QueuedPrompt
	if steering, followUp, qErr := s.rt.ListQueue(r.Context(), sid); qErr == nil {
		for i := range steering {
			if steering[i].ID == decision.QueueID {
				item = &steering[i]
			}
		}
		for i := range followUp {
			if followUp[i].ID == decision.QueueID {
				item = &followUp[i]
			}
		}
	}
	s.brokerFor(sid).publish(protocol.Event{
		SessionID: sid,
		Type:      protocol.EventQueueUpdate,
		Payload:   s.rt.QueueUpdatePayload(r.Context(), sid),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "outcome": decision.Outcome, "item": item})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	ok := s.cancelTurn(sid)
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": ok})
}

func (s *Server) cancelTurn(sid string) bool {
	ok := false
	if broker := s.bus.Get(sid); broker != nil && broker.Cancel() {
		ok = true
	}
	if cancelled, _ := s.rt.CancelTurn(context.Background(), sid, ""); cancelled {
		ok = true
	}
	return ok
}

func (s *Server) handleCompact(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	head, err := s.rt.Compact(r.Context(), sid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"head_event_id": head})
}

func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		MessageID string `json:"message_id"`
		Title     string `json:"title"`
	}
	if r.ContentLength != 0 {
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
	}
	forked, err := s.rt.Fork(r.Context(), sid, body.MessageID, body.Title)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, forked)
}

func (s *Server) handleRewind(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		MessageID string `json:"message_id"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	n, err := s.rt.Rewind(r.Context(), sid, body.MessageID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "restored_files": n})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restored_files": n})
}
