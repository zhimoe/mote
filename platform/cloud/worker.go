package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// workerHTTPError carries a non-2xx response from a Mote worker.
type workerHTTPError struct {
	Status  int
	Message string
}

func (e *workerHTTPError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("worker returned HTTP %d", e.Status)
	}
	return e.Message
}

func workerEndpoint(sess Session, suffix string) string {
	return strings.TrimRight(sess.SandboxURL, "/") + "/api/v1" + suffix
}

func (s *Server) newWorkerRequest(ctx context.Context, sess Session, method, suffix string, body io.Reader, contentType string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, workerEndpoint(sess, suffix), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+sess.SandboxToken)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req, nil
}

func (s *Server) workerDo(sess Session, req *http.Request) (*http.Response, error) {
	return s.workerClient.Do(req)
}

// workerJSON performs a worker JSON call and decodes the response when out != nil.
func (s *Server) workerJSON(ctx context.Context, sess Session, method, suffix string, in any, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := s.newWorkerRequest(ctx, sess, method, suffix, body, "application/json")
	if err != nil {
		return err
	}
	resp, err := s.workerDo(sess, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &workerHTTPError{Status: resp.StatusCode, Message: workerErrorMessage(data, resp.StatusCode)}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode worker response: %w", err)
		}
	}
	return nil
}

func workerErrorMessage(data []byte, status int) string {
	var parsed struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &parsed) == nil && strings.TrimSpace(parsed.Error) != "" {
		return parsed.Error
	}
	text := strings.TrimSpace(string(data))
	if text != "" && len(text) < 300 {
		return text
	}
	return fmt.Sprintf("HTTP %d", status)
}

func (s *Server) workerReady(ctx context.Context, sess Session) bool {
	if sess.SandboxURL == "" {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(sess.SandboxURL, "/")+"/readyz", nil)
	if err != nil {
		return false
	}
	resp, err := s.workerClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (s *Server) workerState(ctx context.Context, sess Session, sid string) (WorkerState, error) {
	var st WorkerState
	err := s.workerJSON(ctx, sess, http.MethodGet, "/sessions/"+url.PathEscape(sid)+"/state", nil, &st)
	if err != nil {
		var he *workerHTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			return st, ErrNotFound
		}
		return st, err
	}
	if st.PendingApprovals == nil {
		st.PendingApprovals = []WorkerEvent{}
	}
	if st.PendingAsks == nil {
		st.PendingAsks = []WorkerEvent{}
	}
	return st, nil
}

func (s *Server) workerEnsureSession(ctx context.Context, sess Session, sid, title string) error {
	in := map[string]any{"id": sid}
	if title != "" {
		in["title"] = title
	}
	return s.workerJSON(ctx, sess, http.MethodPost, "/sessions", in, nil)
}

func (s *Server) workerRenameSession(ctx context.Context, sess Session, sid, title string) error {
	return s.workerJSON(ctx, sess, http.MethodPost, "/sessions/"+url.PathEscape(sid)+"/rename", map[string]any{"title": title}, nil)
}

type workerArtifact struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Kind      string    `json:"kind"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Server) workerUploadInput(ctx context.Context, sess Session, sid, name string, body io.Reader, size int64) (workerArtifact, error) {
	req, err := s.newWorkerRequest(ctx, sess, http.MethodPost, "/sessions/"+url.PathEscape(sid)+"/uploads?name="+url.QueryEscape(name), body, "application/octet-stream")
	if err != nil {
		return workerArtifact{}, err
	}
	req.ContentLength = size
	resp, err := s.workerDo(sess, req)
	if err != nil {
		return workerArtifact{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return workerArtifact{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return workerArtifact{}, &workerHTTPError{Status: resp.StatusCode, Message: workerErrorMessage(data, resp.StatusCode)}
	}
	var art workerArtifact
	if err := json.Unmarshal(data, &art); err != nil || art.ID == "" {
		return workerArtifact{}, errors.New("worker returned an invalid upload artifact")
	}
	return art, nil
}

func (s *Server) workerListArtifacts(ctx context.Context, sess Session, sid string) ([]workerArtifact, error) {
	var listed struct {
		Artifacts []workerArtifact `json:"artifacts"`
	}
	if err := s.workerJSON(ctx, sess, http.MethodGet, "/sessions/"+url.PathEscape(sid)+"/artifacts", nil, &listed); err != nil {
		return nil, err
	}
	return listed.Artifacts, nil
}

func (s *Server) workerListMessages(ctx context.Context, sess Session, sid string) ([]StoredMessage, int64, string, error) {
	var listed struct {
		Messages []StoredMessage `json:"messages"`
		LastSeq  int64           `json:"last_seq"`
		Draft    string          `json:"draft"`
	}
	if err := s.workerJSON(ctx, sess, http.MethodGet, "/sessions/"+url.PathEscape(sid)+"/messages", nil, &listed); err != nil {
		return nil, 0, "", err
	}
	if listed.Messages == nil {
		listed.Messages = []StoredMessage{}
	}
	return listed.Messages, listed.LastSeq, listed.Draft, nil
}

type workerSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
	Path        string `json:"path"`
}

func (s *Server) workerListSkills(ctx context.Context, sess Session) ([]workerSkill, error) {
	var listed struct {
		Skills []workerSkill `json:"skills"`
	}
	if err := s.workerJSON(ctx, sess, http.MethodGet, "/skills", nil, &listed); err != nil {
		return nil, err
	}
	return listed.Skills, nil
}

type workerMCPStatus struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Connected bool   `json:"connected"`
	ToolCount int    `json:"tool_count"`
	Error     string `json:"error"`
}

func (s *Server) workerMCPStatuses(ctx context.Context, sess Session) ([]workerMCPStatus, error) {
	var listed struct {
		Servers []workerMCPStatus `json:"servers"`
	}
	if err := s.workerJSON(ctx, sess, http.MethodGet, "/mcp", nil, &listed); err != nil {
		return nil, err
	}
	return listed.Servers, nil
}
