package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const attachmentMarker = "\n\n[Workspace files uploaded for this message]"

func stripAttachmentBlock(content string) string {
	if i := strings.Index(content, attachmentMarker); i >= 0 {
		return strings.TrimSpace(content[:i])
	}
	return strings.TrimSpace(content)
}

func deriveTitle(content string) string {
	text := stripAttachmentBlock(content)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimLeft(line, "#>*-• ")
		if line != "" {
			return truncateRunes(line, 26)
		}
	}
	return "新对话"
}

func derivePreview(msgs []StoredMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && strings.TrimSpace(msgs[i].Content) != "" {
			text := stripAttachmentBlock(msgs[i].Content)
			text = strings.Join(strings.Fields(text), " ")
			return truncateRunes(text, 180)
		}
	}
	return ""
}

func (s *Server) sessionDetail(ctx context.Context, userID, sid string) (SessionDetail, error) {
	sess, err := s.store.GetUserSession(ctx, userID, sid)
	if err != nil {
		return SessionDetail{}, err
	}
	detail := SessionDetail{
		Session:  sess.View(),
		Messages: []StoredMessage{},
		Files:    []FileView{},
		State: SessionState{
			Online: false, PendingApprovals: []map[string]any{}, PendingAsks: []map[string]any{},
			Model: s.cfg.LLM.Model, LastSeq: 0,
		},
	}
	online := false
	if sess.SandboxURL != "" {
		resolved, resolveErr := s.resolveWorkerForRead(ctx, sess)
		if resolveErr != nil {
			s.logger.Warn("resolve worker for read failed", "session_id", sess.ID, "error", resolveErr)
		} else if resolved.SandboxURL != "" && s.workerReady(ctx, resolved) {
			sess = resolved
			online = true
		}
	}
	if online {
		if st, err := s.workerState(ctx, sess, sess.ID); err == nil {
			detail.State.Online = true
			detail.State.Busy = st.Busy
			detail.State.ActiveTurnID = st.ActiveTurnID
			detail.State.LastSeq = st.LastSeq
			detail.State.Draft = st.Draft
			detail.State.Provider = st.Provider
			detail.State.Model = firstNonEmpty(st.Model, s.cfg.LLM.Model)
			for _, ev := range st.PendingApprovals {
				if ev.Payload != nil {
					detail.State.PendingApprovals = append(detail.State.PendingApprovals, ev.Payload)
				}
			}
			for _, ev := range st.PendingAsks {
				if ev.Payload != nil {
					detail.State.PendingAsks = append(detail.State.PendingAsks, ev.Payload)
				}
			}
			if st.Busy {
				// While a turn is running, serve the live message branch from the worker.
				if msgs, lastSeq, draft, err := s.workerListMessages(ctx, sess, sess.ID); err == nil {
					detail.Messages = msgs
					if detail.State.LastSeq == 0 {
						detail.State.LastSeq = lastSeq
					}
					if draft != "" {
						detail.State.Draft = draft
					}
				} else {
					s.logger.Warn("load live messages", "session_id", sess.ID, "error", err)
					if msgs, _ := s.store.ListMessages(ctx, sess.ID); msgs != nil {
						detail.Messages = msgs
					}
				}
			} else {
				// Idle: try to reconcile the MySQL mirror and archive artifacts. If another
				// instance holds the session lock (e.g. a turn is being submitted), skip.
				synced := false
				if lock, err := s.cache.TryLock(ctx, SessionLockKey(sess.ID), 45*time.Second); err == nil && lock != nil {
					if syncErr := s.syncSessionLocked(ctx, &sess, true, true); syncErr == nil {
						synced = true
					} else {
						s.logger.Warn("sync idle session", "session_id", sess.ID, "error", syncErr)
					}
					lock.Release()
				}
				if synced {
					if msgs, err := s.store.ListMessages(ctx, sess.ID); err == nil {
						detail.Messages = msgs
					}
				} else if msgs, _, _, err := s.workerListMessages(ctx, sess, sess.ID); err == nil {
					detail.Messages = msgs
				} else if msgs, _ := s.store.ListMessages(ctx, sess.ID); msgs != nil {
					detail.Messages = msgs
				}
				detail.State.Busy = false
				detail.State.ActiveTurnID = ""
				detail.State.Draft = ""
				detail.State.PendingApprovals = []map[string]any{}
				detail.State.PendingAsks = []map[string]any{}
			}
		} else {
			s.logger.Warn("worker state unavailable", "session_id", sess.ID, "error", err)
			online = false
		}
	}
	if !online {
		msgs, err := s.store.ListMessages(ctx, sess.ID)
		if err != nil {
			return SessionDetail{}, err
		}
		detail.Messages = msgs
	}
	files, err := s.store.ListFilesBySession(ctx, sess.ID)
	if err != nil {
		return SessionDetail{}, err
	}
	detail.Files = make([]FileView, 0, len(files))
	for _, f := range files {
		detail.Files = append(detail.Files, f.View())
	}
	detail.Session = sess.View()
	detail.Runtime = s.runtimeSummary(ctx, sess, online)
	return detail, nil
}

// syncSessionLocked mirrors worker messages and artifacts into MySQL/COS.
// The caller must hold the Redis session lock.
func (s *Server) syncSessionLocked(ctx context.Context, sess *Session, archive bool, markIdle bool) error {
	msgs, _, _, err := s.workerListMessages(ctx, *sess, sess.ID)
	if err != nil {
		return err
	}
	if err := s.store.ReplaceMessages(ctx, sess.ID, msgs); err != nil {
		return err
	}
	preview := derivePreview(msgs)
	now := s.now()
	if err := s.store.UpdateSessionPreview(ctx, sess.ID, preview, now); err != nil {
		return err
	}
	sess.Preview = preview
	if archive {
		arts, err := s.workerListArtifacts(ctx, *sess, sess.ID)
		if err != nil {
			s.logger.Warn("list worker artifacts", "session_id", sess.ID, "error", err)
		} else {
			for _, art := range arts {
				if artErr := s.archiveWorkerArtifact(ctx, *sess, art); artErr != nil {
					s.logger.Error("archive worker artifact", "session_id", sess.ID, "artifact_id", art.ID, "error", artErr)
				}
			}
		}
	}
	if markIdle {
		if err := s.store.UpdateSessionRunState(ctx, sess.ID, "idle", ""); err != nil {
			return err
		}
		sess.Status, sess.ActiveTurnID = "idle", ""
	}
	return nil
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	list, err := s.store.ListSessions(r.Context(), user.ID, r.URL.Query().Get("q"), 100)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	views := make([]SessionView, 0, len(list))
	for _, sess := range list {
		views = append(views, sess.View())
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": views})
}

func (s *Server) defaultSelection(ctx context.Context, userID string) ([]string, []string, error) {
	skillIDs := []string{}
	mcpIDs := []string{}
	skills, err := s.store.ListSkills(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	for _, sk := range skills {
		if sk.Enabled {
			skillIDs = append(skillIDs, sk.ID)
		}
	}
	mcps, err := s.store.ListMCP(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range mcps {
		if m.Enabled && (m.Transport != "stdio" || s.cfg.AllowStdioMCP) {
			mcpIDs = append(mcpIDs, m.ID)
		}
	}
	return skillIDs, mcpIDs, nil
}

func (s *Server) filterSelection(ctx context.Context, userID string, skillIDs, mcpIDs []string) ([]string, []string, error) {
	outSkills, outMCP := []string{}, []string{}
	if len(skillIDs) > 0 {
		skills, err := s.store.GetSkillsByIDs(ctx, userID, skillIDs)
		if err != nil {
			return nil, nil, err
		}
		for _, sk := range skills {
			if sk.Enabled {
				outSkills = append(outSkills, sk.ID)
			}
		}
	}
	if len(mcpIDs) > 0 {
		mcps, err := s.store.GetMCPByIDs(ctx, userID, mcpIDs)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range mcps {
			if m.Enabled && (m.Transport != "stdio" || s.cfg.AllowStdioMCP) {
				outMCP = append(outMCP, m.ID)
			}
		}
	}
	return outSkills, outMCP, nil
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	var body struct {
		Title            string    `json:"title"`
		SelectedSkillIDs *[]string `json:"selected_skill_ids"`
		SelectedMCPIDs   *[]string `json:"selected_mcp_ids"`
	}
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, 64<<10, &body) {
			return
		}
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		title = "新对话"
	}
	if len([]rune(title)) > 120 {
		writeError(w, http.StatusBadRequest, "invalid_title", "标题不能超过 120 个字符")
		return
	}
	skillIDs, mcpIDs, err := s.defaultSelection(r.Context(), user.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if body.SelectedSkillIDs != nil || body.SelectedMCPIDs != nil {
		wantSkills, wantMCP := []string{}, []string{}
		if body.SelectedSkillIDs != nil {
			wantSkills = *body.SelectedSkillIDs
		}
		if body.SelectedMCPIDs != nil {
			wantMCP = *body.SelectedMCPIDs
		}
		skillIDs, mcpIDs, err = s.filterSelection(r.Context(), user.ID, wantSkills, wantMCP)
		if err != nil {
			writeAPIError(w, err)
			return
		}
	}
	now := s.now()
	sess := Session{
		ID: newID(), UserID: user.ID, Title: title, SelectedSkillIDs: skillIDs, SelectedMCPIDs: mcpIDs,
		Model: s.cfg.LLM.Model, Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.CreateSession(r.Context(), sess); err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sess.View())
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	detail, err := s.sessionDetail(r.Context(), user.ID, r.PathValue("sid"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sid := r.PathValue("sid")
	var body struct {
		Title            *string   `json:"title"`
		SelectedSkillIDs *[]string `json:"selected_skill_ids"`
		SelectedMCPIDs   *[]string `json:"selected_mcp_ids"`
	}
	if !decodeJSON(w, r, 128<<10, &body) {
		return
	}
	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	selectionChanged := body.SelectedSkillIDs != nil || body.SelectedMCPIDs != nil
	if selectionChanged {
		lock, lerr := s.cache.Lock(r.Context(), SessionLockKey(sid), 30*time.Second, 8*time.Second)
		if lerr != nil {
			writeError(w, http.StatusConflict, "session_busy", "会话正忙，请稍后重试")
			return
		}
		defer lock.Release()
		fresh, err := s.store.GetSession(r.Context(), sid)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		if fresh.SandboxURL != "" && s.workerReady(r.Context(), fresh) {
			if st, err := s.workerState(r.Context(), fresh, sid); err == nil && st.Busy {
				writeError(w, http.StatusConflict, "session_busy", "当前对话正在生成中，请停止或等待完成后再修改配置")
				return
			}
		}
		wantSkills, wantMCP := sess.SelectedSkillIDs, sess.SelectedMCPIDs
		if body.SelectedSkillIDs != nil {
			wantSkills = *body.SelectedSkillIDs
		}
		if body.SelectedMCPIDs != nil {
			wantMCP = *body.SelectedMCPIDs
		}
		skillIDs, mcpIDs, err := s.filterSelection(r.Context(), user.ID, wantSkills, wantMCP)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		if err := s.store.UpdateSessionSelection(r.Context(), user.ID, sid, skillIDs, mcpIDs, s.now()); err != nil {
			writeAPIError(w, err)
			return
		}
		sess.SelectedSkillIDs, sess.SelectedMCPIDs = skillIDs, mcpIDs
	}
	if body.Title != nil {
		title := strings.TrimSpace(*body.Title)
		if title == "" || len([]rune(title)) > 120 {
			writeError(w, http.StatusBadRequest, "invalid_title", "标题不能为空且不能超过 120 个字符")
			return
		}
		if err := s.store.UpdateSessionTitle(r.Context(), user.ID, sid, title, s.now()); err != nil {
			writeAPIError(w, err)
			return
		}
		sess.Title = title
		if sess.SandboxURL != "" && s.workerReady(r.Context(), sess) {
			if err := s.workerRenameSession(r.Context(), sess, sid, title); err != nil {
				s.logger.Warn("worker rename failed", "session_id", sid, "error", err)
			}
		}
	}
	updated, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated.View())
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sid := r.PathValue("sid")
	if _, err := s.store.GetUserSession(r.Context(), user.ID, sid); err != nil {
		writeAPIError(w, err)
		return
	}
	lock, err := s.cache.Lock(r.Context(), SessionLockKey(sid), 60*time.Second, 10*time.Second)
	if err != nil {
		writeError(w, http.StatusConflict, "session_busy", "会话正忙，请先停止生成后再删除")
		return
	}
	defer lock.Release()
	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if sess.SandboxURL != "" && s.workerReady(r.Context(), sess) {
		if st, err := s.workerState(r.Context(), sess, sid); err == nil && st.Busy {
			writeError(w, http.StatusConflict, "session_busy", "当前对话正在生成中，请先停止生成后再删除")
			return
		}
		// Best-effort worker session deletion before tearing down the sandbox.
		if req, reqErr := s.newWorkerRequest(r.Context(), sess, http.MethodDelete, "/sessions/"+sid, nil, ""); reqErr == nil {
			if resp, doErr := s.workerDo(sess, req); doErr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
			}
		}
	}
	if err := s.sandbox.Delete(r.Context(), sandboxKeyForSession(sid)); err != nil {
		s.logger.Warn("delete sandbox", "session_id", sid, "error", err)
	}
	files, err := s.store.ListFilesBySession(r.Context(), sid)
	if err == nil {
		for _, f := range files {
			if delErr := s.objects.Delete(context.WithoutCancel(r.Context()), f.ObjectKey); delErr != nil {
				s.logger.Warn("delete session object", "file_id", f.ID, "error", delErr)
			}
		}
	}
	if err := s.store.DeleteSessionRecords(r.Context(), user.ID, sid); err != nil {
		writeAPIError(w, err)
		return
	}
	_ = s.cache.DeleteRoute(context.WithoutCancel(r.Context()), sid)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCapabilities(w http.ResponseWriter, _ *http.Request) {
	caps := Capabilities{AppName: "Mote Cloud", Version: Version, Model: s.cfg.LLM.Model, LLM: s.cfg.LLM.Provider, DemoMCPURL: s.cfg.DemoMCPURL}
	caps.Features.MCPHTTP = true
	caps.Features.MCPStdio = s.cfg.AllowStdioMCP
	caps.Features.SkillsUpload = true
	caps.Features.Approvals = true
	caps.Limits.MaxUploadBytes = s.cfg.MaxUploadBytes
	caps.Limits.MaxArtifacts = s.cfg.MaxArtifacts
	caps.Limits.MaxSkillBytes = maxSkillUploadBytes
	writeJSON(w, http.StatusOK, caps)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

var (
	_ = json.Marshal
	_ = errors.Is
	_ = fmt.Sprintf
)
