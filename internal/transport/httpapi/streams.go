package httpapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if _, err := s.rt.Store.GetSession(r.Context(), sid); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to load session"})
		return
	}
	_, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	var lastSeq int64
	if hdr := r.Header.Get("Last-Event-ID"); hdr != "" {
		var err error
		lastSeq, err = strconv.ParseInt(hdr, 10, 64)
		if err != nil || lastSeq < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid Last-Event-ID"})
			return
		}
	}
	broker := s.brokerFor(sid)
	ch, replay, resync, _, unsub := broker.subscribe(lastSeq)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	deadline := http.NewResponseController(w)

	flush := func(data string) bool {
		_ = deadline.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer deadline.SetWriteDeadline(time.Time{})
		if _, err := io.WriteString(w, data); err != nil {
			return false
		}
		return deadline.Flush() == nil
	}
	writeEvent := func(ev protocol.Event) bool {
		b, err := json.Marshal(ev)
		if err != nil {
			return true
		}
		return flush(fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, b))
	}

	if resync {
		data, _ := json.Marshal(map[string]string{"type": "resync_required", "session_id": sid})
		if !flush(fmt.Sprintf("event: resync_required\ndata: %s\n\n", data)) {
			return
		}
	}
	for _, ev := range replay {
		if !writeEvent(ev) {
			return
		}
	}

	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.lifetime.Done():
			return
		case <-heartbeat.C:
			if !flush(": ping\n\n") {
				return
			}
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if !writeEvent(ev) {
				return
			}
		}
	}
}

// handleWS provides a real-time bidirectional WebSocket for Web Terminal Chat.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	lastSeq := int64(0)
	if cursor := r.URL.Query().Get("last_seq"); cursor != "" {
		var err error
		lastSeq, err = strconv.ParseInt(cursor, 10, 64)
		if err != nil || lastSeq < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid last_seq"})
			return
		}
	}
	if _, err := s.rt.Store.GetSession(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	stopOnShutdown := context.AfterFunc(s.lifetime, func() { _ = conn.CloseNow() })
	defer stopOnShutdown()

	ctx := r.Context()
	broker := s.brokerFor(sid)
	ch, replay, resync, state, unsub := broker.subscribe(lastSeq)
	defer unsub()
	if s.rt.HasEngine() {
		if steering, follow, err := s.rt.ListQueue(ctx, sid); err == nil {
			state.Steering = steering
			state.FollowUp = follow
			state.PendingQueueCount = len(steering) + len(follow)
		}
	}
	if !state.Busy {
		if run, err := s.getTurnRun(ctx, sid, ""); err == nil {
			state.LatestRun = &run
		}
	}

	sendJSON := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return conn.Write(writeCtx, websocket.MessageText, b)
	}

	// Stream engine events to browser.
	go func() {
		defer conn.CloseNow()
		if resync {
			if sendJSON(map[string]any{"type": "resync_required", "session_id": sid}) != nil {
				return
			}
		}
		for _, ev := range replay {
			if sendJSON(ev) != nil {
				return
			}
		}
		if sendJSON(map[string]any{"type": "session_state", "session_id": sid, "payload": state}) != nil {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					_ = conn.Close(websocket.StatusTryAgainLater, "slow consumer; reconnect to resume")
					return
				}
				if sendJSON(ev) != nil {
					return
				}
			}
		}
	}()

	// Read browser commands (prompt, steer, cancel, approval, ask).
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var cmd struct {
			QueueMode   string `json:"queue_mode"`
			Type        string `json:"type"`
			Prompt      string `json:"prompt"`
			Instruction string `json:"instruction"`
			ApprovalID  string `json:"approval_id"`
			Approved    bool   `json:"approved"`
			Always      bool   `json:"always"`
			AskID       string `json:"ask_id"`
			Answer      string `json:"answer"`
		}
		if err := json.Unmarshal(data, &cmd); err != nil {
			continue
		}
		if !s.rate.allow(cmd.Type == "prompt") {
			_ = conn.Close(websocket.StatusPolicyViolation, "rate limit exceeded")
			return
		}
		switch cmd.Type {
		case "prompt":
			if cmd.QueueMode != "enqueue" && cmd.QueueMode != "reject" && cmd.QueueMode != "" {
				_ = sendJSON(map[string]any{"type": "command_error", "error": "invalid queue_mode"})
				continue
			}
			job := store.Job{RequestID: r.Header.Get("X-Request-ID"), Run: protocol.TurnRun{SessionID: sid}, Prompt: cmd.Prompt, AllowQueue: cmd.QueueMode == "enqueue"}
			if _, status, err := s.startTurn(ctx, job, false); err != nil {
				// Older WS clients expect a busy prompt to steer the active turn.
				if status == http.StatusConflict && cmd.QueueMode == "" {
					if _, steerErr := s.rt.QueueSteer(ctx, sid, cmd.Prompt); steerErr == nil {
						continue
					}
				}
				_ = sendJSON(map[string]any{"type": "command_error", "error": "prompt rejected"})
			}
		case "steer":
			if _, err := s.rt.QueueSteer(ctx, sid, cmd.Instruction); err != nil {
				_ = sendJSON(map[string]any{"type": "command_error", "error": "steer rejected"})
			}
		case "cancel":
			s.cancelTurn(sid)
		case "approval":
			if !deliver(&s.approvalsMu, s.approvals, cmd.ApprovalID, sid, protocol.ApprovalDecision{Approved: cmd.Approved, AlwaysAllow: cmd.Always}) {
				_ = sendJSON(map[string]any{"type": "command_error", "error": "approval no longer pending"})
			}
		case "ask":
			if !deliver(&s.asksMu, s.asks, cmd.AskID, sid, protocol.AskResponse{Answer: cmd.Answer}) {
				_ = sendJSON(map[string]any{"type": "command_error", "error": "question no longer pending"})
			}
		}
	}
}
