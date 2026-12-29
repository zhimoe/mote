package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

func (s *Server) recordInteraction(parent context.Context, wid, sid, userID, id, kind string) error {
	if id == "" {
		return errors.New("missing interaction id")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
	defer cancel()
	return s.store.UpsertInteraction(ctx, Interaction{ID: id, WorkspaceID: wid, SessionID: sid, UserID: userID, Kind: kind, CreatedAt: s.now().UTC()})
}

func (s *Server) clearInteraction(parent context.Context, wid, id string) {
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
	defer cancel()
	if err := s.store.DeleteInteraction(ctx, wid, id); err != nil {
		slog.Error("clear interaction", "workspace_id", wid, "interaction_id", id, "error", err)
	}
}

type interactionEvent struct {
	Type    string `json:"type"`
	Payload struct {
		ApprovalID string `json:"approval_id"`
		AskID      string `json:"ask_id"`
	} `json:"payload"`
}

func (s *Server) trackSSEEvent(r *http.Request, wid, sid, userID, eventName, data string) error {
	if strings.TrimSpace(data) == "" {
		return nil
	}
	var ev interactionEvent
	if err := unmarshalJSON([]byte(data), &ev); err != nil {
		return err
	}
	eventType := ev.Type
	if eventType == "" {
		eventType = eventName
	}

	switch protocol.EventType(eventType) {
	case protocol.EventApprovalRequired:
		return s.recordInteraction(r.Context(), wid, sid, userID, ev.Payload.ApprovalID, "approval")
	case protocol.EventApprovalResolved:
		s.clearInteraction(r.Context(), wid, ev.Payload.ApprovalID)
	case protocol.EventAskRequired:
		return s.recordInteraction(r.Context(), wid, sid, userID, ev.Payload.AskID, "ask")
	case protocol.EventAskResolved:
		s.clearInteraction(r.Context(), wid, ev.Payload.AskID)
	}
	return nil
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "streaming unsupported")
		return
	}
	resp, err := s.callWorker(r, ws, http.MethodGet, workerSessionPath(rec.ID, "/events"), nil, forwardedHeaders(r))
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		copyWorkerResponse(w, resp)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// Publish only complete events after their ownership is durable.
	scanner := bufio.NewScanner(resp.Body)
	const maxFrame = 32 << 20
	scanner.Buffer(make([]byte, 64<<10), maxFrame)
	var frame bytes.Buffer
	var eventName string
	var dataLines []string
	userID := currentPrincipal(r).User.ID
	for scanner.Scan() {
		line := scanner.Text()
		if frame.Len()+len(line)+1 > maxFrame {
			slog.Error("worker SSE frame too large", "session_id", rec.ID)
			return
		}
		frame.WriteString(line)
		frame.WriteByte('\n')
		switch {
		case line == "":
			if err := s.trackSSEEvent(r, ws.ID, rec.ID, userID, eventName, strings.Join(dataLines, "\n")); err != nil {
				slog.Error("track worker event", "workspace_id", ws.ID, "session_id", rec.ID, "error", err)
				if _, wErr := w.Write([]byte("event: error\ndata: {\"code\":\"stream_tracking_failed\",\"error\":\"failed to register worker interaction\"}\n\n")); wErr != nil {
					slog.Debug("write SSE tracking error frame", "error", wErr)
				}
				flusher.Flush()
				return
			}
			if _, err := frame.WriteTo(w); err != nil {
				return
			}
			flusher.Flush()
			eventName = ""
			dataLines = nil
		case strings.HasPrefix(line, "event:"):
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimPrefix(line, "data:"))
		}
	}
	if err := scanner.Err(); err != nil && r.Context().Err() == nil {
		slog.Warn("read worker events", "session_id", rec.ID, "error", err)
	}
}

func (s *Server) handleWorkerState(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	resp, err := s.callWorker(r, ws, http.MethodGet, workerSessionPath(rec.ID, "/state"), nil, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	body, err := readWorkerBody(resp.Body, 4<<20)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "could not read worker response")
		return
	}
	if resp.StatusCode != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}
	var state struct {
		PendingApprovals []interactionEvent `json:"pending_approvals"`
		PendingAsks      []interactionEvent `json:"pending_asks"`
	}
	if err := unmarshalJSON(body, &state); err != nil || !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		writeError(w, http.StatusBadGateway, "worker_error", "invalid worker state")
		return
	}
	userID := currentPrincipal(r).User.ID
	for _, ev := range state.PendingApprovals {
		if err = s.recordInteraction(r.Context(), ws.ID, rec.ID, userID, ev.Payload.ApprovalID, "approval"); err != nil {
			break
		}
	}
	if err == nil {
		for _, ev := range state.PendingAsks {
			if err = s.recordInteraction(r.Context(), ws.ID, rec.ID, userID, ev.Payload.AskID, "ask"); err != nil {
				break
			}
		}
	}
	if err != nil {
		slog.Error("record pending interactions", "workspace_id", ws.ID, "session_id", rec.ID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "interaction_unavailable", "could not register pending interactions")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) handleApprovalProxy(w http.ResponseWriter, r *http.Request) {
	s.handleInteractionProxy(w, r, "approval", "approvals")
}

func (s *Server) handleAskProxy(w http.ResponseWriter, r *http.Request) {
	s.handleInteractionProxy(w, r, "ask", "asks")
}

func (s *Server) handleInteractionProxy(w http.ResponseWriter, r *http.Request, kind, workerSegment string) {
	wid, id := r.PathValue("wid"), r.PathValue("id")
	ws, _, apiE := s.workspaceAccess(r, wid, RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	interaction, err := s.store.GetInteraction(r.Context(), wid, id)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "interaction_not_found", "interaction not found or not observed for this session")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load interaction ownership")
		return
	}
	if interaction.Kind != kind || interaction.UserID != currentPrincipal(r).User.ID {
		// Never confirm the existence of another user's interaction.
		writeError(w, http.StatusNotFound, "interaction_not_found", "interaction not found or not observed for this session")
		return
	}
	body, apiE := readBodyLimited(w, r, 1<<20)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	resp, err := s.callWorker(r, ws, http.MethodPost, "/"+workerSegment+"/"+id, body, forwardedHeaders(r))
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		s.clearInteraction(r.Context(), wid, id)
	}
	copyWorkerResponse(w, resp)
}
