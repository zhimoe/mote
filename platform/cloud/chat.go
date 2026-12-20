package cloud

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxPromptRunes = 32000

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sid := r.PathValue("sid")
	var body struct {
		Content string   `json:"content"`
		FileIDs []string `json:"file_ids"`
	}
	if !decodeJSON(w, r, 256<<10, &body) {
		return
	}
	content := strings.TrimSpace(body.Content)
	if content == "" {
		writeError(w, http.StatusBadRequest, "empty_prompt", "请输入消息内容")
		return
	}
	if len([]rune(content)) > maxPromptRunes {
		writeError(w, http.StatusBadRequest, "prompt_too_long", "消息内容过长")
		return
	}
	if len(body.FileIDs) > 16 {
		writeError(w, http.StatusBadRequest, "too_many_files", "单条消息最多附加 16 个文件")
		return
	}
	if _, err := s.store.GetUserSession(r.Context(), user.ID, sid); err != nil {
		writeAPIError(w, err)
		return
	}

	lock, err := s.cache.Lock(r.Context(), SessionLockKey(sid), 120*time.Second, 15*time.Second)
	if err != nil {
		writeError(w, http.StatusConflict, "session_busy", "该对话正忙，请稍后重试")
		return
	}
	defer lock.Release()

	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	plan, err := s.buildAgentPlan(r.Context(), sess)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sess, err = s.ensureSandbox(r.Context(), &sess, plan, true)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := s.workerEnsureSession(r.Context(), sess, sid, sess.Title); err != nil {
		s.logger.Error("worker ensure session failed", "session_id", sid, "error", err)
		writeError(w, http.StatusBadGateway, "worker_unavailable", "Agent 工作区暂时不可用，请稍后重试")
		return
	}
	preState, stateErr := s.workerState(r.Context(), sess, sid)
	if stateErr != nil && !errors.Is(stateErr, ErrNotFound) {
		s.logger.Error("worker state before prompt", "session_id", sid, "error", stateErr)
		writeError(w, http.StatusBadGateway, "worker_unavailable", "Agent 工作区暂时不可用，请稍后重试")
		return
	}
	if preState.Busy {
		writeError(w, http.StatusConflict, "session_busy", "当前回复尚未结束，请等待完成或先停止生成")
		return
	}
	cursor := preState.LastSeq

	// Copy newly attached files into the worker workspace.
	seen := map[string]bool{}
	mentions := make([]string, 0, len(body.FileIDs))
	for _, fid := range body.FileIDs {
		if fid == "" || seen[fid] {
			continue
		}
		seen[fid] = true
		f, err := s.store.GetFile(r.Context(), fid)
		if err != nil || f.SessionID != sid || f.UserID != user.ID || f.Kind != "input" {
			writeError(w, http.StatusBadRequest, "invalid_file", "附件不存在或不属于当前对话")
			return
		}
		path := f.WorkerPath
		if f.Status != "attached" || path == "" || f.WorkerArtifactID == "" {
			path, err = s.attachInputToWorker(r.Context(), sess, f)
			if err != nil {
				s.logger.Error("attach input to worker", "file_id", f.ID, "error", err)
				writeError(w, http.StatusBadGateway, "attachment_failed", fmt.Sprintf("上传附件「%s」到工作区失败", f.Name))
				return
			}
		}
		mentions = append(mentions, fmt.Sprintf("- %s: `%s`", f.Name, path))
	}
	workerPrompt := content
	if len(mentions) > 0 {
		workerPrompt += attachmentMarker + "\n" + strings.Join(mentions, "\n") +
			"\nThe files above are already available in your workspace. Read them with workspace tools when needed."
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey == "" {
		idemKey = newID()
	}
	if len(idemKey) > 128 {
		idemKey = idemKey[:128]
	}
	reqBody, _ := json.Marshal(map[string]any{"prompt": workerPrompt, "wait": false})
	req, err := s.newWorkerRequest(r.Context(), sess, http.MethodPost, "/sessions/"+url.PathEscape(sid)+"/prompt", bytes.NewReader(reqBody), "application/json")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法构造请求")
		return
	}
	req.Header.Set("Idempotency-Key", idemKey)
	resp, err := s.workerDo(sess, req)
	if err != nil {
		s.logger.Error("worker prompt request failed", "session_id", sid, "error", err)
		writeError(w, http.StatusBadGateway, "worker_unavailable", "Agent 工作区暂时不可用，请稍后重试")
		return
	}
	respData, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		writeError(w, http.StatusBadGateway, "worker_unavailable", "Agent 工作区响应异常")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := workerErrorMessage(respData, resp.StatusCode)
		if resp.StatusCode == http.StatusConflict {
			writeError(w, http.StatusConflict, "session_busy", "当前回复尚未结束，请等待完成或先停止生成")
			return
		}
		writeError(w, resp.StatusCode, "worker_rejected", firstNonEmpty(msg, "Agent 工作区拒绝了本次请求"))
		return
	}
	var started struct {
		Trace struct {
			TurnID string `json:"turn_id"`
		} `json:"trace"`
	}
	if err := json.Unmarshal(respData, &started); err != nil || started.Trace.TurnID == "" {
		writeError(w, http.StatusBadGateway, "worker_error", "Agent 工作区返回了无效的轮次")
		return
	}
	turnID := started.Trace.TurnID

	title := sess.Title
	if title == "" || title == "新对话" {
		title = deriveTitle(content)
	}
	preview := truncateRunes(strings.Join(strings.Fields(content), " "), 180)
	now := s.now()
	if err := s.store.UpdateSessionAfterPrompt(r.Context(), user.ID, sid, title, preview, turnID, now); err != nil {
		s.logger.Warn("update session after prompt", "session_id", sid, "error", err)
	}
	if title != sess.Title {
		_ = s.workerRenameSession(r.Context(), sess, sid, title)
	}
	sess.Title, sess.Preview, sess.Status, sess.ActiveTurnID = title, preview, "running", turnID
	lock.Release()

	go s.watchTurn(sid, turnID)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"turn_id": turnID,
		"cursor":  cursor,
		"session": sess.View(),
	})
}

func (s *Server) attachInputToWorker(ctx context.Context, sess Session, f FileRecord) (string, error) {
	rc, _, err := s.objects.Open(ctx, f.ObjectKey)
	if err != nil {
		return "", err
	}
	art, err := s.workerUploadInput(ctx, sess, sess.ID, f.Name, rc, f.Size)
	_ = rc.Close()
	if err != nil {
		return "", err
	}
	if err := s.store.MarkFileAttached(ctx, f.ID, art.ID, art.Path, s.now()); err != nil {
		return "", err
	}
	return art.Path, nil
}

// watchTurn reconciles messages and artifacts after a turn finishes even when
// no browser SSE connection is attached. It is safe to run on any replica.
func (s *Server) watchTurn(sid, turnID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	ticker := time.NewTicker(1200 * time.Millisecond)
	defer ticker.Stop()
	restartTries, missed := 0, 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		sess, err := s.store.GetSession(ctx, sid)
		if err != nil {
			return
		}
		if sess.SandboxURL == "" {
			return
		}
		if !s.workerReady(ctx, sess) {
			missed++
			if missed >= 3 && restartTries < 2 {
				restartTries++
				missed = 0
				resolved, resolveErr := s.resolveWorkerForRead(ctx, sess)
				if resolveErr != nil {
					s.logger.Warn("watcher could not recover worker", "session_id", sid, "error", resolveErr)
					continue
				}
				if resolved.SandboxURL != "" && s.workerReady(ctx, resolved) {
					_ = s.workerEnsureSession(ctx, resolved, sid, resolved.Title)
				}
			}
			if missed >= 12 {
				return
			}
			continue
		}
		missed = 0
		st, err := s.workerState(ctx, sess, sid)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				_ = s.workerEnsureSession(ctx, sess, sid, sess.Title)
			}
			continue
		}
		if st.Busy {
			if restartTries > 2 {
				return
			}
			continue
		}
		lock, err := s.cache.Lock(ctx, SessionLockKey(sid), 45*time.Second, 10*time.Second)
		if err != nil {
			continue
		}
		fresh, err := s.store.GetSession(ctx, sid)
		if err == nil && fresh.SandboxURL != "" && s.workerReady(ctx, fresh) {
			if st2, err2 := s.workerState(ctx, fresh, sid); err2 == nil && !st2.Busy {
				if syncErr := s.syncSessionLocked(ctx, &fresh, true, true); syncErr != nil {
					s.logger.Warn("watcher sync failed", "session_id", sid, "error", syncErr)
				}
			}
		}
		lock.Release()
		return
	}
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sid := r.PathValue("sid")
	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sess, err = s.resolveWorkerForRead(r.Context(), sess)
	if err != nil || sess.SandboxURL == "" {
		writeError(w, http.StatusConflict, "session_not_started", "当前对话尚未开始，无需停止")
		return
	}
	var out map[string]any
	err = s.workerJSON(r.Context(), sess, http.MethodPost, "/sessions/"+url.PathEscape(sid)+"/cancel", map[string]any{}, &out)
	if err != nil {
		writeWorkerProxyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleApproval(w http.ResponseWriter, r *http.Request) {
	s.handleInteraction(w, r, "approvals")
}

func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	s.handleInteraction(w, r, "asks")
}

func (s *Server) handleInteraction(w http.ResponseWriter, r *http.Request, segment string) {
	user := currentUser(r)
	sid := r.PathValue("sid")
	interactionID := r.PathValue("iid")
	if interactionID == "" || strings.ContainsAny(interactionID, "/\\?#") {
		writeError(w, http.StatusBadRequest, "invalid_id", "无效的交互 ID")
		return
	}
	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	body, err := readBodyLimited(w, r, 128<<10)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "请求 JSON 无效")
		return
	}
	sess, err = s.resolveWorkerForRead(r.Context(), sess)
	if err != nil || sess.SandboxURL == "" || !s.workerReady(r.Context(), sess) {
		writeError(w, http.StatusBadGateway, "worker_unavailable", "Agent 工作区暂时不可用")
		return
	}
	req, err := s.newWorkerRequest(r.Context(), sess, http.MethodPost, "/"+segment+"/"+url.PathEscape(interactionID), bytes.NewReader(body), "application/json")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法构造请求")
		return
	}
	resp, err := s.workerDo(sess, req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_unavailable", "Agent 工作区暂时不可用")
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusConflict {
			writeError(w, http.StatusConflict, "interaction_expired", "该确认或提问已失效，请刷新会话")
			return
		}
		writeError(w, resp.StatusCode, "worker_rejected", workerErrorMessage(data, resp.StatusCode))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func writeWorkerProxyError(w http.ResponseWriter, err error) {
	var he *workerHTTPError
	if errors.As(err, &he) {
		if he.Status == http.StatusConflict {
			writeError(w, http.StatusConflict, "worker_conflict", he.Message)
			return
		}
		writeError(w, he.Status, "worker_rejected", he.Message)
		return
	}
	writeError(w, http.StatusBadGateway, "worker_unavailable", "Agent 工作区暂时不可用，请稍后重试")
}

// handleSessionEvents proxies the worker SSE stream. Events are replayed from the
// cursor on any replica; a done event triggers a final message/artifact sync
// before it is forwarded so the following session reload is consistent.
func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sid := r.PathValue("sid")
	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sess, err = s.resolveWorkerForRead(r.Context(), sess)
	if err != nil || sess.SandboxURL == "" || !s.workerReady(r.Context(), sess) {
		writeError(w, http.StatusConflict, "session_not_started", "会话沙箱尚未就绪，请先发送消息")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "当前连接不支持流式响应")
		return
	}
	var lastSeq int64
	if hdr := strings.TrimSpace(r.Header.Get("Last-Event-ID")); hdr != "" {
		lastSeq, _ = strconv.ParseInt(hdr, 10, 64)
	} else if q := strings.TrimSpace(r.URL.Query().Get("last_seq")); q != "" {
		lastSeq, _ = strconv.ParseInt(q, 10, 64)
	}
	if lastSeq < 0 {
		lastSeq = 0
	}
	// Commit the browser-facing SSE response immediately. The Mote worker sends
	// response headers only with its first event or 20s heartbeat, so waiting for
	// the upstream response before flushing would leave EventSource "connecting".
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()
	emitResync := func() {
		_, _ = io.WriteString(w, "event: resync_required\ndata: {\"type\":\"resync_required\"}\n\n")
		flusher.Flush()
	}

	req, err := s.newWorkerRequest(r.Context(), sess, http.MethodGet, "/sessions/"+url.PathEscape(sid)+"/events", nil, "")
	if err != nil {
		emitResync()
		return
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if lastSeq > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(lastSeq, 10))
	}
	resp, err := s.workerClient.Do(req)
	if err != nil {
		s.logger.Warn("worker event stream unavailable", "session_id", sid, "error", err)
		emitResync()
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.logger.Warn("worker event stream rejected", "session_id", sid, "status", resp.StatusCode)
		emitResync()
		return
	}

	reader := bufio.NewReaderSize(resp.Body, 64<<10)
	block := make([]string, 0, 8)
	eventName := ""
	dataLines := make([]string, 0, 2)
	finalized := false
	flushBlock := func() error {
		text := strings.Join(block, "\n") + "\n\n"
		block = block[:0]
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				eventType := eventName
				if eventType == "" && len(dataLines) > 0 {
					var parsed struct {
						Type string `json:"type"`
					}
					if json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &parsed) == nil {
						eventType = parsed.Type
					}
				}
				if eventType == "done" && len(dataLines) > 0 && !finalized {
					finalized = true
					finalCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 25*time.Second)
					s.finalizeTurn(finalCtx, sess)
					cancel()
				}
				if err := flushBlock(); err != nil {
					return
				}
				eventName = ""
				dataLines = dataLines[:0]
			} else {
				block = append(block, trimmed)
				if strings.HasPrefix(trimmed, "event:") {
					eventName = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
				} else if strings.HasPrefix(trimmed, "data:") {
					dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
				}
			}
		}
		if readErr != nil {
			if len(block) > 0 {
				_ = flushBlock()
			}
			return
		}
	}
}

// finalizeTurn reconciles the session mirror after a turn completes.
func (s *Server) finalizeTurn(ctx context.Context, sess Session) {
	lock, err := s.cache.Lock(ctx, SessionLockKey(sess.ID), 45*time.Second, 8*time.Second)
	if err != nil {
		s.logger.Warn("finalize lock timeout", "session_id", sess.ID, "error", err)
		return
	}
	defer lock.Release()
	fresh, err := s.store.GetSession(ctx, sess.ID)
	if err != nil {
		return
	}
	if fresh.SandboxURL == "" || !s.workerReady(ctx, fresh) {
		return
	}
	st, err := s.workerState(ctx, fresh, sess.ID)
	if err != nil {
		s.logger.Warn("finalize state failed", "session_id", sess.ID, "error", err)
		return
	}
	if st.Busy {
		return
	}
	if err := s.syncSessionLocked(ctx, &fresh, true, true); err != nil {
		s.logger.Warn("finalize sync failed", "session_id", sess.ID, "error", err)
	}
}

var _ = mime.TypeByExtension
