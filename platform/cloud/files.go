package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func fileObjectKey(userID, sessionID, fileID string) string {
	return fmt.Sprintf("users/%s/sessions/%s/files/%s", userID, sessionID, fileID)
}

func spoolToTemp(dir string, r io.Reader, maxBytes int64) (path string, size int64, digest string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, "", err
	}
	f, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return "", 0, "", err
	}
	path = f.Name()
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hash), io.LimitReader(r, maxBytes+1))
	if copyErr == nil && n > maxBytes {
		copyErr = ErrObjectTooLarge
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(path)
		return "", 0, "", err
	}
	return path, n, hex.EncodeToString(hash.Sum(nil)), nil
}

// ErrObjectTooLarge indicates that an upload or artifact exceeded the configured byte limit.
var ErrObjectTooLarge = errors.New("object exceeds size limit")

func (s *Server) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sid := r.PathValue("sid")
	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	name := r.URL.Query().Get("name")
	if !validUploadName(name) {
		writeError(w, http.StatusBadRequest, "invalid_name", "文件名无效（仅支持不含路径的普通文件名）")
		return
	}
	if r.ContentLength > s.cfg.MaxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", fmt.Sprintf("单个文件不能超过 %s", formatBytes(s.cfg.MaxUploadBytes)))
		return
	}
	count, err := s.store.CountFilesBySession(r.Context(), sid)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if count >= s.cfg.MaxArtifacts {
		writeError(w, http.StatusConflict, "file_limit", fmt.Sprintf("每个对话最多保留 %d 个文件与产物", s.cfg.MaxArtifacts))
		return
	}
	tempPath, size, _, err := spoolToTemp(s.cfg.TempDir, r.Body, s.cfg.MaxUploadBytes)
	if err != nil {
		if errors.Is(err, ErrObjectTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", fmt.Sprintf("单个文件不能超过 %s", formatBytes(s.cfg.MaxUploadBytes)))
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_upload", "无法读取上传内容")
		return
	}
	defer os.Remove(tempPath)
	if size == 0 {
		writeError(w, http.StatusBadRequest, "empty_file", "不能上传空文件")
		return
	}
	contentType := detectContentType(name)
	fileID := newID()
	key := fileObjectKey(user.ID, sess.ID, fileID)
	file, err := os.Open(tempPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法读取上传文件")
		return
	}
	info, putErr := s.objects.Put(r.Context(), key, file, size, contentType)
	_ = file.Close()
	if putErr != nil {
		s.logger.Error("store upload", "error", putErr)
		writeError(w, http.StatusBadGateway, "storage_error", "对象存储暂时不可用，请稍后重试")
		return
	}
	now := s.now()
	rec := FileRecord{
		ID: fileID, SessionID: sess.ID, UserID: user.ID, Name: name, Kind: "input", ContentType: info.ContentType,
		Size: info.Size, SHA256: info.SHA256, ObjectKey: key, Status: "uploaded", CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.CreateFile(r.Context(), rec); err != nil {
		_ = s.objects.Delete(context.WithoutCancel(r.Context()), key)
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rec.View())
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sess, err := s.store.GetUserSession(r.Context(), user.ID, r.PathValue("sid"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	files, err := s.store.ListFilesBySession(r.Context(), sess.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	views := make([]FileView, 0, len(files))
	for _, f := range files {
		views = append(views, f.View())
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": views})
}

func (s *Server) loadOwnedFile(r *http.Request, sid, fid string) (Session, FileRecord, error) {
	user := currentUser(r)
	sess, err := s.store.GetUserSession(r.Context(), user.ID, sid)
	if err != nil {
		return Session{}, FileRecord{}, err
	}
	f, err := s.store.GetFile(r.Context(), fid)
	if err != nil {
		return Session{}, FileRecord{}, err
	}
	if f.SessionID != sess.ID || f.UserID != user.ID {
		return Session{}, FileRecord{}, ErrNotFound
	}
	return sess, f, nil
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sess, err := s.store.GetUserSession(r.Context(), user.ID, r.PathValue("sid"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	f, err := s.store.GetFile(r.Context(), r.PathValue("fid"))
	if err != nil || f.SessionID != sess.ID || f.UserID != user.ID {
		writeAPIError(w, ErrNotFound)
		return
	}
	if f.Kind != "input" {
		writeError(w, http.StatusBadRequest, "not_deletable", "只支持删除上传的输入文件，产物请保留")
		return
	}
	lock, err := s.cache.Lock(r.Context(), SessionLockKey(sess.ID), 30*time.Second, 5*time.Second)
	if err != nil {
		writeError(w, http.StatusConflict, "session_busy", "会话正忙，请稍后重试")
		return
	}
	defer lock.Release()
	if err := s.store.DeleteFileRecord(r.Context(), sess.ID, f.ID); err != nil {
		writeAPIError(w, err)
		return
	}
	if err := s.objects.Delete(context.WithoutCancel(r.Context()), f.ObjectKey); err != nil {
		s.logger.Warn("delete input object", "file_id", f.ID, "error", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleFileContent(w http.ResponseWriter, r *http.Request) {
	sess, f, err := s.loadOwnedFile(r, r.PathValue("sid"), r.PathValue("fid"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	_ = sess
	download := r.URL.Query().Get("download") == "1"
	inline := !download && r.URL.Query().Get("inline") == "1"
	preview := r.URL.Query().Get("preview") == "1"
	if preview && !isTextContentType(f.ContentType) {
		writeError(w, http.StatusBadRequest, "not_previewable", "该文件类型不支持文本预览")
		return
	}
	s.serveStoredFile(w, r, f, inline, preview)
}

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	_, f, err := s.loadOwnedFile(r, r.PathValue("sid"), r.PathValue("fid"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	s.serveStoredFile(w, r, f, false, false)
}

func safeInlineType(ct string) bool {
	base := baseContentType(strings.ToLower(ct))
	switch base {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/svg+xml", "application/pdf":
		return true
	}
	return false
}

func (s *Server) serveStoredFile(w http.ResponseWriter, r *http.Request, f FileRecord, inline, preview bool) {
	etag := `"` + f.SHA256 + `"`
	if !preview && r.Header.Get("If-None-Match") == etag {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	rc, _, err := s.objects.Open(r.Context(), f.ObjectKey)
	if err != nil {
		s.logger.Error("open stored object", "file_id", f.ID, "error", err)
		writeError(w, http.StatusBadGateway, "storage_error", "对象存储暂时不可用")
		return
	}
	defer rc.Close()

	contentType := f.ContentType
	if contentType == "" {
		contentType = detectContentType(f.Name)
	}
	disposition := "attachment"
	if preview {
		disposition = "inline"
		contentType = baseContentType(contentType)
		if !strings.HasPrefix(strings.ToLower(contentType), "text/") && contentType != "application/json" && contentType != "application/xml" {
			contentType = "text/plain; charset=utf-8"
		}
		w.Header().Set("X-Preview-Truncated", "0")
		data, err := io.ReadAll(io.LimitReader(rc, 512*1024+1))
		if err != nil {
			writeError(w, http.StatusBadGateway, "storage_error", "读取文件失败")
			return
		}
		if len(data) > 512*1024 {
			data = data[:512*1024]
			w.Header().Set("X-Preview-Truncated", "1")
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": f.Name}))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	if inline && safeInlineType(contentType) {
		disposition = "inline"
	}
	if inline && !safeInlineType(contentType) {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": f.Name}))
	w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

// archiveWorkerArtifact copies one published worker artifact into COS and records it.
func (s *Server) archiveWorkerArtifact(ctx context.Context, sess Session, art workerArtifact) error {
	if art.ID == "" || art.Kind == "input" {
		return nil
	}
	if _, err := s.store.FindFileByWorkerArtifact(ctx, sess.ID, art.ID); err == nil {
		return nil
	}
	count, err := s.store.CountFilesBySession(ctx, sess.ID)
	if err != nil {
		return err
	}
	if count >= s.cfg.MaxArtifacts {
		return fmt.Errorf("session file limit reached while archiving %s", art.Name)
	}
	req, err := s.newWorkerRequest(ctx, sess, http.MethodGet, "/sessions/"+url.PathEscape(sess.ID)+"/artifacts/"+url.PathEscape(art.ID), nil, "")
	if err != nil {
		return err
	}
	resp, err := s.workerDo(sess, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("fetch worker artifact %s: HTTP %d: %s", art.ID, resp.StatusCode, workerErrorMessage(data, resp.StatusCode))
	}
	tempPath, size, _, err := spoolToTemp(s.cfg.TempDir, resp.Body, s.cfg.MaxUploadBytes)
	if err != nil {
		return err
	}
	defer os.Remove(tempPath)
	name := art.Name
	if name == "" {
		name = filepath.Base(art.Path)
	}
	if !validUploadName(name) {
		name = "artifact-" + art.ID[:min(8, len(art.ID))]
	}
	contentType := detectContentType(name)
	fileID := newID()
	key := fileObjectKey(sess.UserID, sess.ID, fileID)
	file, err := os.Open(tempPath)
	if err != nil {
		return err
	}
	info, putErr := s.objects.Put(ctx, key, file, size, contentType)
	_ = file.Close()
	if putErr != nil {
		return putErr
	}
	created := s.now()
	if !art.CreatedAt.IsZero() {
		created = art.CreatedAt.UTC()
	}
	rec := FileRecord{
		ID: fileID, SessionID: sess.ID, UserID: sess.UserID, Name: name, Kind: "output", ContentType: info.ContentType,
		Size: info.Size, SHA256: info.SHA256, ObjectKey: key, Status: "ready",
		WorkerArtifactID: art.ID, WorkerPath: art.Path, CreatedAt: created, UpdatedAt: s.now(),
	}
	if err := s.store.CreateFile(ctx, rec); err != nil {
		_ = s.objects.Delete(context.WithoutCancel(ctx), key)
		if errors.Is(err, ErrConflict) {
			return nil
		}
		return err
	}
	return nil
}
