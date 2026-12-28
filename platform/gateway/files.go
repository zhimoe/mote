package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/zhimoe/mote/internal/protocol"
)

type workerArtifact = protocol.Artifact

func (s *Server) fileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/uploads", s.auth(s.handleUpload))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/uploads/init", s.auth(s.handleUploadInit))
	mux.HandleFunc("POST /api/workspaces/{wid}/sessions/{sid}/uploads/{fileID}/complete", s.auth(s.handleUploadComplete))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/artifacts", s.auth(s.handleArtifacts))
	mux.HandleFunc("GET /api/workspaces/{wid}/sessions/{sid}/artifacts/{artifact}", s.auth(s.handleArtifactDownload))
	mux.HandleFunc("POST /api/workspaces/{wid}/files/{fileID}/download-url", s.auth(s.handleDownloadURL))
	mux.HandleFunc("PUT /api/object-upload/{token}", s.handleSignedUpload)
	mux.HandleFunc("GET /api/object-download/{token}", s.handleSignedDownload)
}

func validUploadName(name string) bool {
	if len(name) == 0 || len(name) > 180 || strings.TrimSpace(name) == "" || strings.HasPrefix(name, ".") ||
		strings.ContainsAny(name, "/\\:*?\"<>|") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	return filepath.IsLocal(name)
}

func validSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, ch := range value {
		if !(ch >= '0' && ch <= '9') && !(ch >= 'a' && ch <= 'f') && !(ch >= 'A' && ch <= 'F') {
			return false
		}
	}
	return true
}

func (s *Server) discardObject(ctx context.Context, f FileRecord) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.objects.Delete(cleanup, f.ObjectKey); err != nil {
		slog.Error("discard object", "file_id", f.ID, "error", err)
	}
}

func (s *Server) reserveUpload(w http.ResponseWriter, r *http.Request, ws Workspace, f FileRecord) bool {
	if err := s.store.reserveFile(r.Context(), f, ws.Quotas.MaxStorageBytes, s.now().Add(-s.signer.ttl-time.Second)); err != nil {
		if errors.Is(err, ErrQuota) {
			writeError(w, 413, "quota_exceeded", "workspace storage quota exceeded")
		} else {
			writeError(w, 500, "internal_error", "could not reserve upload")
		}
		return false
	}
	return true
}

func (s *Server) uploadStreamToWorker(ctx context.Context, ws Workspace, sid, name string, body io.Reader, size int64) (workerArtifact, int, string, error) {
	endpoint := s.workerURL(ws, "/sessions/"+url.PathEscape(sid)+"/uploads") + "?name=" + url.QueryEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return workerArtifact{}, 0, "", err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+ws.WorkerToken)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return workerArtifact{}, 0, "", err
	}
	defer resp.Body.Close()
	data, err := readWorkerBody(resp.Body, 1<<20)
	if err != nil {
		return workerArtifact{}, 0, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		var errPayload struct {
			Error string `json:"error"`
		}
		if unmarshalJSON(data, &errPayload) == nil && strings.TrimSpace(errPayload.Error) != "" {
			msg = strings.TrimSpace(errPayload.Error)
		}
		return workerArtifact{}, resp.StatusCode, msg, nil
	}
	var art workerArtifact
	if err := unmarshalJSON(data, &art); err != nil || art.ID == "" {
		return workerArtifact{}, 0, "", errors.New("worker returned an invalid upload artifact")
	}
	return art, resp.StatusCode, "", nil
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	defer s.lockFiles(r.PathValue("wid"), r.PathValue("sid"))()
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	name := r.URL.Query().Get("name")
	if !validUploadName(name) {
		writeError(w, http.StatusBadRequest, "invalid_name", "a plain filename is required")
		return
	}
	tempPath, size, digest, err := WriteTempSpool(s.cfg.TempDir, r.Body, ws.Quotas.MaxUploadBytes)
	if err != nil {
		if errors.Is(err, ErrObjectTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "upload exceeds workspace file limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_upload", "could not read upload")
		return
	}
	defer os.Remove(tempPath)
	now := s.now().UTC()
	f := FileRecord{
		ID: newID(), WorkspaceID: ws.ID, SessionID: rec.ID, UserID: currentPrincipal(r).User.ID,
		Name: name, Kind: "input", Size: size, SHA256: digest, Status: FileUploading, CreatedAt: now,
	}
	f.ObjectKey = objectKey(ws, rec.ID, f.ID)
	if !s.reserveUpload(w, r, ws, f) {
		return
	}
	committed := false
	defer func() {
		if !committed {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			if err := s.store.DeleteFile(ctx, f.ID); err != nil {
				slog.Error("release file quota", "file_id", f.ID, "error", err)
			}
		}
	}()
	file, err := os.Open(tempPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not read upload")
		return
	}
	info, putErr := s.objects.Put(r.Context(), f.ObjectKey, file, ws.Quotas.MaxUploadBytes)
	_ = file.Close()
	if putErr != nil {
		if errors.Is(putErr, ErrObjectTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "upload exceeds workspace file limit")
			return
		}
		writeError(w, http.StatusInternalServerError, "storage_error", "could not store upload")
		return
	}
	f.Size, f.SHA256 = info.Size, info.SHA256

	workerFile, err := os.Open(tempPath)
	if err != nil {
		s.discardObject(r.Context(), f)
		writeError(w, http.StatusInternalServerError, "internal_error", "could not read upload")
		return
	}
	art, status, msg, err := s.uploadStreamToWorker(r.Context(), ws, rec.ID, name, workerFile, size)
	_ = workerFile.Close()
	if err != nil || status < 200 || status >= 300 {
		s.discardObject(r.Context(), f)
		if err != nil {
			writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
			return
		}
		code := "worker_rejected"
		switch status {
		case http.StatusRequestEntityTooLarge:
			code = "file_too_large"
		case http.StatusConflict:
			code = "artifact_limit"
		case http.StatusForbidden:
			code = "read_only"
		}
		writeError(w, status, code, cmpError(msg, "worker rejected upload"))
		return
	}
	f.WorkerArtifactID = art.ID
	f.Path = art.Path
	f.Status = "complete"
	if err := s.store.CompleteFile(context.WithoutCancel(r.Context()), f.ID, art.ID, art.Path); err != nil {
		s.discardObject(r.Context(), f)
		writeError(w, http.StatusInternalServerError, "internal_error", "could not record upload")
		return
	}
	committed = true
	writeJSON(w, http.StatusCreated, f)
}

func (s *Server) handleUploadInit(w http.ResponseWriter, r *http.Request) {
	defer s.lockFiles(r.PathValue("wid"), r.PathValue("sid"))()
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	var body struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := decodeJSONBody(w, r, 64<<10, &body); err != nil {
		writeError(w, err.Status, err.Code, err.Message)
		return
	}
	if !validUploadName(body.Name) {
		writeError(w, http.StatusBadRequest, "invalid_name", "a plain filename is required")
		return
	}
	if body.Size <= 0 || body.Size > ws.Quotas.MaxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "declared size exceeds workspace file limit")
		return
	}
	if !validSHA256(body.SHA256) {
		writeError(w, http.StatusBadRequest, "invalid_sha256", "sha256 must be 64 hexadecimal characters")
		return
	}
	now := s.now().UTC()
	f := FileRecord{
		ID: newID(), WorkspaceID: ws.ID, SessionID: rec.ID, UserID: currentPrincipal(r).User.ID,
		Name: body.Name, Kind: "input", Size: body.Size, SHA256: strings.ToLower(body.SHA256),
		Status: "pending", CreatedAt: now,
	}
	f.ObjectKey = objectKey(ws, rec.ID, f.ID)
	if !s.reserveUpload(w, r, ws, f) {
		return
	}
	token := s.signer.Sign("put", f)
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": f.ID, "upload_url": "/api/object-upload/" + token,
		"expires_in": int(s.signer.ttl.Seconds()), "max_bytes": f.Size,
	})
}

func (s *Server) handleSignedUpload(w http.ResponseWriter, r *http.Request) {
	tok, err := s.signer.Verify(r.PathValue("token"), "put")
	if err != nil {
		writeError(w, http.StatusForbidden, "invalid_token", "upload URL is invalid or expired")
		return
	}
	defer s.lockFiles(tok.WorkspaceID, tok.SessionID)()
	f, err := s.store.GetFile(r.Context(), tok.FileID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "upload not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load upload")
		return
	}
	if f.WorkspaceID != tok.WorkspaceID || f.SessionID != tok.SessionID || f.Status != "pending" {
		writeError(w, http.StatusConflict, "invalid_state", "upload is no longer pending")
		return
	}
	if r.ContentLength > f.Size {
		writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "upload exceeds declared size")
		return
	}
	// A losing PUT must never remove the object published by another request.
	f.ObjectKey += "." + newID()
	info, err := s.objects.Put(r.Context(), f.ObjectKey, r.Body, f.Size)
	if err != nil {
		if errors.Is(err, ErrObjectTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "upload exceeds declared size")
			return
		}
		writeError(w, http.StatusInternalServerError, "storage_error", "could not store upload")
		return
	}
	if info.Size != f.Size || info.SHA256 != f.SHA256 {
		s.discardObject(r.Context(), f)
		if err := s.store.cancelPending(context.WithoutCancel(r.Context()), f.ID); err != nil {
			slog.Error("cancel pending upload", "file_id", f.ID, "error", err)
		}
		writeError(w, http.StatusBadRequest, "digest_mismatch", "uploaded bytes do not match declared size or sha256")
		return
	}
	if err := s.store.MarkFileStored(context.WithoutCancel(r.Context()), f.ID, f.ObjectKey, info.Size, info.SHA256); err != nil {
		s.discardObject(r.Context(), f)
		writeError(w, http.StatusConflict, "invalid_state", "upload state changed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": f.ID, "size": info.Size, "sha256": info.SHA256, "status": "stored"})
}

func (s *Server) handleUploadComplete(w http.ResponseWriter, r *http.Request) {
	defer s.lockFiles(r.PathValue("wid"), r.PathValue("sid"))()
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleMember)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	f, err := s.store.GetFile(r.Context(), r.PathValue("fileID"))
	if errors.Is(err, ErrNotFound) || (err == nil && (f.WorkspaceID != ws.ID || f.SessionID != rec.ID || f.UserID != currentPrincipal(r).User.ID)) {
		writeError(w, http.StatusNotFound, "not_found", "upload not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load upload")
		return
	}
	if f.Status == "complete" {
		writeJSON(w, http.StatusOK, f)
		return
	}
	if f.Status != "stored" {
		writeError(w, http.StatusConflict, "upload_incomplete", "upload bytes have not been received")
		return
	}
	rc, _, err := s.objects.Open(r.Context(), f.ObjectKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "storage_error", "stored upload is unavailable")
		return
	}
	art, status, msg, uploadErr := s.uploadStreamToWorker(r.Context(), ws, rec.ID, f.Name, rc, f.Size)
	_ = rc.Close()
	if uploadErr != nil || status < 200 || status >= 300 {
		if uploadErr != nil {
			writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
			return
		}
		if status >= 400 && status < 500 {
			s.discardObject(r.Context(), f)
			if delErr := s.store.DeleteFile(context.WithoutCancel(r.Context()), f.ID); delErr != nil {
				slog.Error("delete rejected upload record", "file_id", f.ID, "error", delErr)
			}
		}
		code := "worker_rejected"
		switch status {
		case http.StatusRequestEntityTooLarge:
			code = "file_too_large"
		case http.StatusConflict:
			code = "artifact_limit"
		case http.StatusForbidden:
			code = "read_only"
		}
		writeError(w, status, code, cmpError(msg, "worker rejected upload"))
		return
	}
	if err := s.store.CompleteFile(context.WithoutCancel(r.Context()), f.ID, art.ID, art.Path); err != nil {
		writeError(w, http.StatusConflict, "invalid_state", "upload already completed")
		return
	}
	f.WorkerArtifactID, f.Path, f.Status = art.ID, art.Path, "complete"
	writeJSON(w, http.StatusCreated, f)
}

func cmpError(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func (s *Server) handleArtifacts(w http.ResponseWriter, r *http.Request) {
	defer s.lockFiles(r.PathValue("wid"), r.PathValue("sid"))()
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	resp, err := s.callWorker(r, ws, http.MethodGet, workerSessionPath(rec.ID, "/artifacts"), nil, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "workspace worker unavailable")
		return
	}
	data, readErr := readWorkerBody(resp.Body, 4<<20)
	_ = resp.Body.Close()
	if readErr != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "could not read worker response")
		return
	}
	if resp.StatusCode != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(data)
		return
	}
	var listed struct {
		Artifacts []workerArtifact `json:"artifacts"`
	}
	if err := unmarshalJSON(data, &listed); err != nil {
		writeError(w, http.StatusBadGateway, "worker_error", "worker returned invalid artifact metadata")
		return
	}
	for _, art := range listed.Artifacts {
		if art.ID == "" {
			continue
		}
		if _, err := s.store.GetFileByWorkerArtifact(r.Context(), ws.ID, rec.ID, art.ID); err == nil {
			continue
		}
		if err := s.archiveArtifact(r, ws, rec, art); err != nil {
			var apiE *APIError
			if errors.As(err, &apiE) {
				writeError(w, apiE.Status, apiE.Code, apiE.Message)
			} else {
				writeError(w, http.StatusBadGateway, "archive_failed", "could not archive worker artifact")
			}
			return
		}
	}
	all, err := s.store.ListFilesBySession(r.Context(), ws.ID, rec.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not list files")
		return
	}
	files := make([]FileRecord, 0, len(all))
	for _, f := range all {
		if f.Status == "complete" {
			files = append(files, f)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": files})
}

func (s *Server) archiveArtifact(r *http.Request, ws Workspace, rec SessionRecord, art workerArtifact) error {
	used, err := s.store.SumFileBytes(r.Context(), ws.ID)
	if err != nil {
		return apiErr(http.StatusInternalServerError, "internal_error", "could not compute storage usage")
	}
	remaining := ws.Quotas.MaxStorageBytes - used
	if remaining <= 0 {
		return apiErr(http.StatusRequestEntityTooLarge, "quota_exceeded", "workspace storage quota exceeded")
	}
	maxBytes := min(remaining, ws.Quotas.MaxUploadBytes)
	if maxBytes <= 0 {
		maxBytes = remaining
	}
	resp, err := s.callWorker(r, ws, http.MethodGet, workerSessionPath(rec.ID, "/artifacts/"+url.PathEscape(art.ID)), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("worker artifact fetch failed")
	}
	now := s.now().UTC()
	if !art.CreatedAt.IsZero() {
		now = art.CreatedAt
	}
	kind := art.Kind
	if kind == "" {
		kind = "output"
	}
	f := FileRecord{
		ID: newID(), WorkspaceID: ws.ID, SessionID: rec.ID, UserID: rec.UserID,
		Name: art.Name, Kind: kind, Path: art.Path, Status: "complete", CreatedAt: now,
		WorkerArtifactID: art.ID,
	}
	f.ObjectKey = objectKey(ws, rec.ID, f.ID)
	info, err := s.objects.Put(r.Context(), f.ObjectKey, resp.Body, maxBytes)
	if err != nil {
		if errors.Is(err, ErrObjectTooLarge) {
			return apiErr(http.StatusRequestEntityTooLarge, "quota_exceeded", "artifact exceeds remaining workspace storage quota")
		}
		return err
	}
	f.Size, f.SHA256 = info.Size, info.SHA256
	if err := s.store.reserveFile(r.Context(), f, ws.Quotas.MaxStorageBytes, s.now().Add(-s.signer.ttl-time.Second)); err != nil {
		s.discardObject(r.Context(), f)
		if errors.Is(err, ErrQuota) {
			return apiErr(413, "quota_exceeded", "workspace storage quota exceeded")
		}
		if errors.Is(err, ErrConflict) {
			return nil // another request archived the same worker artifact first
		}
		return err
	}
	return nil
}

func (s *Server) handleArtifactDownload(w http.ResponseWriter, r *http.Request) {
	ws, rec, _, apiE := s.sessionAccess(r, r.PathValue("wid"), r.PathValue("sid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	ref := r.PathValue("artifact")
	f, err := s.store.GetFile(r.Context(), ref)
	if errors.Is(err, ErrNotFound) {
		f, err = s.store.GetFileByWorkerArtifact(r.Context(), ws.ID, rec.ID, ref)
	}
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "artifact not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load artifact")
		return
	}
	if f.WorkspaceID != ws.ID || f.SessionID != rec.ID || !f.Status.readable() {
		writeError(w, http.StatusNotFound, "not_found", "artifact not found")
		return
	}
	s.serveFileObject(w, r, f)
}

func (s *Server) handleDownloadURL(w http.ResponseWriter, r *http.Request) {
	ws, _, apiE := s.workspaceAccess(r, r.PathValue("wid"), RoleViewer)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	f, err := s.store.GetFile(r.Context(), r.PathValue("fileID"))
	if errors.Is(err, ErrNotFound) || (err == nil && f.WorkspaceID != ws.ID) {
		writeError(w, http.StatusNotFound, "not_found", "file not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load file")
		return
	}
	rec, err := s.store.GetSession(r.Context(), ws.ID, f.SessionID)
	if errors.Is(err, ErrNotFound) || (err == nil && rec.UserID != currentPrincipal(r).User.ID) {
		writeError(w, http.StatusNotFound, "not_found", "file not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load file ownership")
		return
	}
	if !f.Status.readable() || f.ObjectKey == "" {
		writeError(w, http.StatusConflict, "file_unavailable", "file is not ready for download")
		return
	}
	token := s.signer.Sign("get", f)
	writeJSON(w, http.StatusOK, map[string]any{"url": "/api/object-download/" + token, "expires_in": int(s.signer.ttl.Seconds())})
}

func (s *Server) handleSignedDownload(w http.ResponseWriter, r *http.Request) {
	tok, err := s.signer.Verify(r.PathValue("token"), "get")
	if err != nil {
		writeError(w, http.StatusForbidden, "invalid_token", "download URL is invalid or expired")
		return
	}
	f, err := s.store.GetFile(r.Context(), tok.FileID)
	if errors.Is(err, ErrNotFound) || (err == nil && (f.WorkspaceID != tok.WorkspaceID || f.SessionID != tok.SessionID)) {
		writeError(w, http.StatusNotFound, "not_found", "file not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load file")
		return
	}
	if !f.Status.readable() || f.ObjectKey == "" {
		writeError(w, http.StatusConflict, "file_unavailable", "file is not ready for download")
		return
	}
	if ws, wsErr := s.store.GetWorkspace(r.Context(), f.WorkspaceID); errors.Is(wsErr, ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "file not found")
		return
	} else if wsErr != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not verify workspace state")
		return
	} else if ws.Status == "cleanup_pending" {
		writeError(w, http.StatusConflict, "cleanup_pending", "workspace deletion is pending cleanup")
		return
	}
	if pending, pendErr := s.store.cleanupPending(r.Context(), f.WorkspaceID, f.SessionID); pendErr != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not verify session state")
		return
	} else if pending {
		writeError(w, http.StatusConflict, "cleanup_pending", "retry session deletion")
		return
	}
	s.serveFileObject(w, r, f)
}

func (s *Server) serveFileObject(w http.ResponseWriter, r *http.Request, f FileRecord) {
	rc, _, err := s.objects.Open(r.Context(), f.ObjectKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "not_found", "stored file not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "storage_error", "could not open stored file")
		return
	}
	defer rc.Close()
	etag := `"` + f.SHA256 + `"`
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	w.Header().Set("ETag", etag)
	if f.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}
