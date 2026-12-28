package httpapi

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

func (s *Server) hostRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/capabilities", s.auth(s.handleCapabilities))
	mux.HandleFunc("GET /api/v1/models", s.auth(s.handleListModels))
	mux.HandleFunc("GET /api/v1/skills", s.auth(s.handleListSkills))
	mux.HandleFunc("GET /api/v1/mcp", s.auth(s.handleMCPStatus))
	mux.HandleFunc("GET /api/v1/plugins", s.auth(s.handleListPlugins))

	mux.HandleFunc("GET /api/v1/sessions/search", s.auth(s.handleSearchSessions))
	mux.HandleFunc("POST /api/v1/sessions/{id}/rename", s.auth(s.handleRenameSession))
	mux.HandleFunc("POST /api/v1/sessions/{id}/effort", s.auth(s.handleSetEffort))
	mux.HandleFunc("GET /api/v1/sessions/{id}/usage", s.auth(s.handleSessionUsage))
	mux.HandleFunc("GET /api/v1/sessions/{id}/changes", s.auth(s.handleSessionChanges))
	mux.HandleFunc("GET /api/v1/sessions/{id}/diff", s.auth(s.handleSessionDiff))
	mux.HandleFunc("POST /api/v1/sessions/{id}/rewind/preview", s.auth(s.handleRewindPreview))
	mux.HandleFunc("GET /api/v1/sessions/{id}/export", s.auth(s.handleExportSession))

	mux.HandleFunc("POST /api/v1/sessions/{id}/followup", s.auth(s.handleFollowUp))
	mux.HandleFunc("GET /api/v1/sessions/{id}/queue", s.auth(s.handleListQueue))
	mux.HandleFunc("PATCH /api/v1/sessions/{id}/queue/{itemID}", s.auth(s.handleUpdateQueueItem))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/queue/{itemID}", s.auth(s.handleRemoveQueueItem))
	mux.HandleFunc("POST /api/v1/sessions/{id}/queue/clear", s.auth(s.handleClearQueue))

	mux.HandleFunc("GET /api/v1/sessions/{id}/agents", s.auth(s.handleListAgents))
	mux.HandleFunc("GET /api/v1/sessions/{id}/agents/{agentID}", s.auth(s.handleAgentReport))
	mux.HandleFunc("GET /api/v1/sessions/{id}/agents/{agentID}/patch", s.auth(s.handleAgentPatch))
	mux.HandleFunc("POST /api/v1/sessions/{id}/agents/{agentID}/steer", s.auth(s.handleSteerAgent))
	mux.HandleFunc("POST /api/v1/sessions/{id}/agents/{agentID}/stop", s.auth(s.handleStopAgent))
}

func (s *Server) handleCapabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.rt.Capabilities(runtime.CapabilitySurfaceHTTP))
}

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("session_id")
	if sid != "" {
		_ = s.rt.HydrateSession(r.Context(), sid)
	}
	writeJSON(w, http.StatusOK, s.rt.ModelsCatalog(sid))
}

func (s *Server) handleListSkills(w http.ResponseWriter, _ *http.Request) {
	s.rt.RefreshSkills()
	writeJSON(w, http.StatusOK, map[string]any{"skills": s.rt.ListSkills()})
}

func (s *Server) handleMCPStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"servers": s.rt.MCP.Status()})
}

func (s *Server) handleListPlugins(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"plugins": s.rt.Plugins.List()})
}

func (s *Server) handleSearchSessions(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	hits, err := s.rt.Store.SearchMessages(r.Context(), r.URL.Query().Get("q"), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if hits == nil {
		hits = []protocol.SearchHit{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": hits})
}

func (s *Server) handleRenameSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		Title string `json:"title"`
		Name  string `json:"name"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	title := cmp.Or(strings.TrimSpace(body.Title), strings.TrimSpace(body.Name))
	if err := s.rt.RenameSession(r.Context(), sid, title); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	sess, err := s.rt.Store.GetSession(r.Context(), sid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess})
}

func (s *Server) handleSetEffort(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		Level string `json:"level"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if _, err := s.rt.Store.GetSession(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
		return
	}
	level, err := s.rt.SetThinkingLevel(sid, body.Level)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"level": level})
}

func (s *Server) handleSessionUsage(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if _, err := s.rt.Store.GetSession(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
		return
	}
	usage, turns, err := s.rt.SessionUsage(r.Context(), sid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"usage": usage, "turns": turns})
}

func (s *Server) handleSessionChanges(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	changes, err := s.rt.SessionChanges(r.Context(), sid, r.URL.Query().Get("message_id"))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changes": changes})
}

func (s *Server) handleSessionDiff(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	maxBytes, _ := strconv.Atoi(r.URL.Query().Get("max_preview_bytes"))
	diff, err := s.rt.SessionDiff(r.Context(), sid, r.URL.Query().Get("message_id"), maxBytes)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, diff)
}

func (s *Server) handleRewindPreview(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		MessageID string `json:"message_id"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	preview, err := s.rt.PreviewRewind(r.Context(), sid, body.MessageID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleExportSession(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	format := cmp.Or(r.URL.Query().Get("format"), "markdown")
	content, err := s.rt.ExportSession(r.Context(), sid, format)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"format": format, "content": content})
}

func (s *Server) handleFollowUp(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		Prompt string                     `json:"prompt"`
		Text   string                     `json:"text"`
		Images []protocol.ImageAttachment `json:"images"`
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
	item, err := s.rt.QueueFollowUp(r.Context(), sid, cmp.Or(body.Prompt, body.Text), body.Images)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	s.brokerFor(sid).publish(protocol.Event{
		SessionID: sid,
		Type:      protocol.EventQueueUpdate,
		Payload:   s.rt.QueueUpdatePayload(r.Context(), sid),
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "item": item})
}

func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	state, err := s.rt.QueueState(r.Context(), sid)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": state.Revision, "steering": state.Steering, "followup": state.FollowUp})
}

func (s *Server) handleUpdateQueueItem(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var body struct {
		Text             *string                     `json:"text"`
		Images           *[]protocol.ImageAttachment `json:"images"`
		ExpectedRevision *int64                      `json:"expected_revision"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if body.Text == nil && body.Images == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "text or images is required"})
		return
	}
	item, revision, err := s.rt.EditQueue(r.Context(), sid, r.PathValue("itemID"), runtime.QueuePatch{Text: body.Text, Images: body.Images}, body.ExpectedRevision)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrQueueConflict) {
			status = http.StatusConflict
		} else if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	broker := s.brokerFor(sid)
	broker.Lock()
	s.publishQueueLocked(broker, sid)
	broker.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"item": item, "revision": revision})
}

func (s *Server) handleRemoveQueueItem(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	broker := s.brokerFor(sid)
	broker.Lock()
	removed, err := s.rt.RemoveQueued(r.Context(), sid, r.PathValue("itemID"))
	if err == nil && removed {
		s.publishQueueLocked(broker, sid)
	}
	broker.Unlock()
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}

func (s *Server) handleClearQueue(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	broker := s.brokerFor(sid)
	broker.Lock()
	err := s.rt.ClearQueue(r.Context(), sid)
	if err == nil {
		s.publishQueueLocked(broker, sid)
	}
	broker.Unlock()
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	agents, err := s.rt.ListAgents(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (s *Server) handleAgentReport(w http.ResponseWriter, r *http.Request) {
	parentID, agentID := r.PathValue("id"), r.PathValue("agentID")
	sess, msgs, err := s.rt.AgentReport(r.Context(), parentID, agentID)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	out := map[string]any{"session": sess, "messages": msgs}
	if wt, werr := s.rt.AgentWorktreeInfo(r.Context(), parentID, agentID); werr == nil {
		out["worktree"] = wt
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAgentPatch(w http.ResponseWriter, r *http.Request) {
	info, err := s.rt.AgentWorktreeInfo(r.Context(), r.PathValue("id"), r.PathValue("agentID"))
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleSteerAgent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Instruction string `json:"instruction"`
		Text        string `json:"text"`
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.rt.SteerAgent(r.Context(), r.PathValue("id"), r.PathValue("agentID"), cmp.Or(body.Instruction, body.Text)); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStopAgent(w http.ResponseWriter, r *http.Request) {
	stopped, err := s.rt.StopAgent(r.Context(), r.PathValue("id"), r.PathValue("agentID"))
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": stopped})
}
