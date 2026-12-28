package httpapi

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/protocol"
)

func (s *Server) rootSessionID(ctx context.Context, sid string) string {
	cur := strings.TrimSpace(sid)
	for range 8 {
		if cur == "" {
			return sid
		}
		sess, err := s.rt.Store.GetSession(ctx, cur)
		if err != nil || strings.TrimSpace(sess.ParentSession) == "" || strings.TrimSpace(sess.AgentProfile) == "" {
			return cur
		}
		cur = strings.TrimSpace(sess.ParentSession)
	}
	return cur
}

func (s *Server) handlePendingInteractions(w http.ResponseWriter, _ *http.Request) {
	items := make([]PendingInteraction, 0)
	s.approvalsMu.Lock()
	for _, p := range s.approvals {
		items = append(items, p.item)
	}
	s.approvalsMu.Unlock()

	s.asksMu.Lock()
	for _, p := range s.asks {
		items = append(items, p.item)
	}
	s.asksMu.Unlock()

	slices.SortFunc(items, func(a, b PendingInteraction) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleApproval(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var dec protocol.ApprovalDecision
	if err := json.UnmarshalRead(r.Body, &dec); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if !deliver(&s.approvalsMu, s.approvals, id, "", dec) {
		writeJSON(w, 409, map[string]string{"error": "interaction no longer pending"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var resp protocol.AskResponse
	if err := json.UnmarshalRead(r.Body, &resp); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if !deliver(&s.asksMu, s.asks, id, "", resp) {
		writeJSON(w, 409, map[string]string{"error": "interaction no longer pending"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
