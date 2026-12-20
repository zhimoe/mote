package cloud

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeWorker is a minimal in-process stand-in for `mote serve` used to test the
// control plane across two replicas. Real Mote integration is covered by the
// Docker end-to-end test.
type fakeEvent struct {
	Seq     int64          `json:"seq"`
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
	TurnID  string         `json:"turn_id,omitempty"`
}

type fakeSessionState struct {
	ID        string
	Title     string
	Busy      bool
	Active    string
	Seq       int64
	Messages  []StoredMessage
	Artifacts []workerArtifact
	Events    []fakeEvent
	Subs      map[chan fakeEvent]struct{}
	Uploaded  []string
	Prompts   []string
	TurnCount int
}

type fakeWorker struct {
	mu        sync.Mutex
	sessions  map[string]*fakeSessionState
	files     map[string][]byte
	turnSeq   int
	artSeq    int
	uploadSeq int
}

var (
	fakeWorkerOnce sync.Once
	fakeWorkerURL  string
	fakeWorkerInst *fakeWorker
)

func startFakeWorker(t *testing.T) (*fakeWorker, string) {
	t.Helper()
	fakeWorkerOnce.Do(func() {
		fw := &fakeWorker{sessions: map[string]*fakeSessionState{}, files: map[string][]byte{}}
		fakeWorkerInst = fw
		server := httptest.NewServer(http.HandlerFunc(fw.serveHTTP))
		fakeWorkerURL = server.URL
		// Server lives for the test binary lifetime; httptest cleans up at exit.
	})
	fw := fakeWorkerInst
	fw.mu.Lock()
	fw.sessions = map[string]*fakeSessionState{}
	fw.files = map[string][]byte{}
	fw.mu.Unlock()
	return fw, fakeWorkerURL
}

func (fw *fakeWorker) session(sid string) *fakeSessionState {
	s, ok := fw.sessions[sid]
	if !ok {
		s = &fakeSessionState{ID: sid, Seq: 1000, Subs: map[chan fakeEvent]struct{}{}}
		fw.sessions[sid] = s
	}
	return s
}

func (fw *fakeWorker) publishLocked(s *fakeSessionState, turnID, typ string, payload map[string]any) {
	s.Seq++
	ev := fakeEvent{Seq: s.Seq, Type: typ, Payload: payload, TurnID: turnID}
	s.Events = append(s.Events, ev)
	for ch := range s.Subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (fw *fakeWorker) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/readyz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Header.Get("Authorization") != "Bearer worker-token" {
		writeError(w, http.StatusUnauthorized, "unauthorized", "bad worker token")
		return
	}
	parts := strings.Split(strings.TrimPrefix(path, "/api/v1/"), "/")
	switch {
	case path == "/api/v1/sessions" && r.Method == http.MethodPost:
		var body struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fw.mu.Lock()
		s := fw.session(body.ID)
		if body.Title != "" {
			s.Title = body.Title
		}
		fw.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]any{"id": body.ID, "title": s.Title})
	case path == "/api/v1/skills":
		writeJSON(w, http.StatusOK, map[string]any{"skills": []any{}})
	case path == "/api/v1/mcp":
		writeJSON(w, http.StatusOK, map[string]any{"servers": []any{map[string]any{"name": "weather", "transport": "http", "connected": true, "tool_count": 2}}})
	case len(parts) >= 3 && parts[0] == "sessions":
		fw.handleSession(w, r, parts[1], parts[2:])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown fake worker path")
	}
}

func (fw *fakeWorker) handleSession(w http.ResponseWriter, r *http.Request, sid string, rest []string) {
	if len(rest) == 0 && r.Method == http.MethodDelete {
		fw.mu.Lock()
		if s, ok := fw.sessions[sid]; ok {
			for ch := range s.Subs {
				close(ch)
			}
			delete(fw.sessions, sid)
		}
		fw.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if len(rest) == 0 || rest[0] == "" {
		writeError(w, http.StatusNotFound, "not_found", "unknown")
		return
	}
	switch rest[0] {
	case "rename":
		var body struct {
			Title string `json:"title"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fw.mu.Lock()
		fw.session(sid).Title = body.Title
		fw.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "state":
		fw.mu.Lock()
		s := fw.session(sid)
		st := WorkerState{Busy: s.Busy, ActiveTurnID: s.Active, LastSeq: s.Seq, Provider: "cloud", Model: "mote-cloud-mock", PendingApprovals: []WorkerEvent{}, PendingAsks: []WorkerEvent{}}
		fw.mu.Unlock()
		writeJSON(w, http.StatusOK, st)
	case "uploads":
		name := r.URL.Query().Get("name")
		data, _ := io.ReadAll(r.Body)
		fw.mu.Lock()
		s := fw.session(sid)
		fw.uploadSeq++
		art := workerArtifact{ID: fmt.Sprintf("in-%d", fw.uploadSeq), SessionID: sid, Name: name, Path: fmt.Sprintf("mote-upload-%d/%s", fw.uploadSeq, name), Kind: "input", Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), CreatedAt: time.Now().UTC()}
		s.Artifacts = append(s.Artifacts, art)
		s.Uploaded = append(s.Uploaded, name)
		fw.mu.Unlock()
		writeJSON(w, http.StatusCreated, art)
	case "prompt":
		var body struct {
			Prompt string `json:"prompt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fw.mu.Lock()
		s := fw.session(sid)
		if s.Busy {
			fw.mu.Unlock()
			writeError(w, http.StatusConflict, "busy", "session is currently running a turn")
			return
		}
		fw.turnSeq++
		turnID := fmt.Sprintf("turn-%d", fw.turnSeq)
		s.Busy = true
		s.Active = turnID
		s.Prompts = append(s.Prompts, body.Prompt)
		s.TurnCount++
		fw.mu.Unlock()
		go fw.runTurn(sid, turnID, body.Prompt)
		writeJSON(w, http.StatusAccepted, map[string]any{"session_id": sid, "trace": map[string]any{"turn_id": turnID}})
	case "messages":
		fw.mu.Lock()
		s := fw.session(sid)
		msgs := append([]StoredMessage(nil), s.Messages...)
		seq := s.Seq
		fw.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "last_seq": seq, "draft": ""})
	case "artifacts":
		if len(rest) > 1 {
			fw.mu.Lock()
			data, ok := fw.files[rest[1]]
			fw.mu.Unlock()
			if !ok {
				writeError(w, http.StatusNotFound, "not_found", "artifact not found")
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			_, _ = w.Write(data)
			return
		}
		fw.mu.Lock()
		s := fw.session(sid)
		arts := append([]workerArtifact(nil), s.Artifacts...)
		fw.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"artifacts": arts})
	case "events":
		fw.serveEvents(w, r, sid)
	case "cancel":
		writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown session path")
	}
}

func (fw *fakeWorker) runTurn(sid, turnID, prompt string) {
	fw.mu.Lock()
	s := fw.session(sid)
	seqStart := s.Seq
	fw.publishLocked(s, turnID, "turn_start", map[string]any{"user_message_id": "u-" + turnID, "provider": "cloud", "model": "mote-cloud-mock"})
	fw.mu.Unlock()
	time.Sleep(70 * time.Millisecond)

	fw.mu.Lock()
	fw.publishLocked(s, turnID, "tool_call_start", map[string]any{"call_id": "c-" + turnID, "tool_name": "run_command", "risk_level": "exec", "args": map[string]any{"command": "python3 analyze.py"}})
	fw.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	fw.mu.Lock()
	fw.publishLocked(s, turnID, "tool_call_result", map[string]any{"call_id": "c-" + turnID, "tool_name": "run_command", "content": "analysis complete", "is_error": false, "duration_ms": 12, "status": "ok"})
	fw.mu.Unlock()
	time.Sleep(50 * time.Millisecond)

	fw.mu.Lock()
	fw.artSeq++
	artID := fmt.Sprintf("art-%d", fw.artSeq)
	payload := []byte("# Report\n\nGenerated for: " + prompt + "\n")
	fw.files[artID] = payload
	art := workerArtifact{ID: artID, SessionID: sid, Name: "report.md", Path: "outputs/report.md", Kind: "output", Size: int64(len(payload)), SHA256: fmt.Sprintf("%x", sha256.Sum256(payload)), CreatedAt: time.Now().UTC()}
	s.Artifacts = append(s.Artifacts, art)
	artJSON, _ := json.Marshal(art)
	fw.publishLocked(s, turnID, "tool_call_start", map[string]any{"call_id": "p-" + turnID, "tool_name": "publish_artifact", "risk_level": "write", "args": map[string]any{"path": "outputs/report.md"}})
	fw.publishLocked(s, turnID, "tool_call_result", map[string]any{"call_id": "p-" + turnID, "tool_name": "publish_artifact", "content": string(artJSON), "is_error": false, "duration_ms": 5, "status": "ok"})
	fw.publishLocked(s, turnID, "text_delta", map[string]any{"text": "已完成分析。"})
	fw.mu.Unlock()
	time.Sleep(60 * time.Millisecond)

	fw.mu.Lock()
	now := time.Now().UTC()
	exit := 0
	s.Messages = append(s.Messages,
		StoredMessage{ID: "u-" + turnID, Role: "user", Content: prompt, CreatedAt: now},
		StoredMessage{ID: "a1-" + turnID, Role: "assistant", ToolCalls: []ToolCall{{ID: "c-" + turnID, Name: "run_command", Arguments: map[string]any{"command": "python3 analyze.py"}}}, CreatedAt: now},
		StoredMessage{ID: "t1-" + turnID, Role: "tool", ToolResult: &ToolResult{ToolCallID: "c-" + turnID, Name: "run_command", Content: "analysis complete", Status: "ok", ExitCode: &exit, DurationMS: 12}, CreatedAt: now},
		StoredMessage{ID: "a2-" + turnID, Role: "assistant", ToolCalls: []ToolCall{{ID: "p-" + turnID, Name: "publish_artifact", Arguments: map[string]any{"path": "outputs/report.md"}}}, CreatedAt: now},
		StoredMessage{ID: "t2-" + turnID, Role: "tool", ToolResult: &ToolResult{ToolCallID: "p-" + turnID, Name: "publish_artifact", Content: string(artJSON), Status: "ok", DurationMS: 5}, CreatedAt: now},
		StoredMessage{ID: "a3-" + turnID, Role: "assistant", Content: "已完成分析。", CreatedAt: now},
	)
	s.Busy = false
	s.Active = ""
	fw.publishLocked(s, turnID, "done", map[string]any{"stop_reason": "stop", "steps": 2, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5}})
	_ = seqStart
	fw.mu.Unlock()
}

func (fw *fakeWorker) serveEvents(w http.ResponseWriter, r *http.Request, sid string) {
	lastSeq, _ := parseInt64(r.Header.Get("Last-Event-ID"))
	flusher, _ := w.(http.Flusher)
	fw.mu.Lock()
	s := fw.session(sid)
	ch := make(chan fakeEvent, 64)
	s.Subs[ch] = struct{}{}
	replay := make([]fakeEvent, 0)
	for _, ev := range s.Events {
		if ev.Seq > lastSeq {
			replay = append(replay, ev)
		}
	}
	fw.mu.Unlock()
	defer func() {
		fw.mu.Lock()
		delete(s.Subs, ch)
		fw.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	writeEv := func(ev fakeEvent) bool {
		data, _ := json.Marshal(ev)
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, data); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	for _, ev := range replay {
		if !writeEv(ev) {
			return
		}
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if !writeEv(ev) {
				return
			}
		}
	}
}

func parseInt64(s string) (int64, error) {
	var v int64
	_, err := fmt.Sscan(strings.TrimSpace(s), &v)
	return v, err
}

type fakeSandbox struct {
	mu      sync.Mutex
	worker  string
	ensures []SandboxSpec
	deletes []string
}

func (f *fakeSandbox) Ensure(_ context.Context, spec SandboxSpec) (SandboxInstance, error) {
	f.mu.Lock()
	f.ensures = append(f.ensures, spec)
	f.mu.Unlock()
	return SandboxInstance{ID: "sb-" + spec.Key, BaseURL: f.worker, Token: "worker-token"}, nil
}

func (f *fakeSandbox) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	f.deletes = append(f.deletes, key)
	f.mu.Unlock()
	return nil
}

func (f *fakeSandbox) ensureCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ensures)
}

func (f *fakeSandbox) lastEnsure() SandboxSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ensures[len(f.ensures)-1]
}

func TestCloudIntegrationTwoReplicas(t *testing.T) {
	dsn := os.Getenv("MOTE_CLOUD_TEST_MYSQL_DSN")
	redisRaw := os.Getenv("MOTE_CLOUD_TEST_REDIS_ADDRS")
	if dsn == "" || redisRaw == "" {
		t.Skip("set MOTE_CLOUD_TEST_MYSQL_DSN and MOTE_CLOUD_TEST_REDIS_ADDRS to run MySQL + Redis Cluster integration tests")
	}
	var redisAddrs []string
	for _, a := range strings.Split(redisRaw, ",") {
		if a = strings.TrimSpace(a); a != "" {
			redisAddrs = append(redisAddrs, a)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	store, err := OpenStore(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	for _, tbl := range []string{"users", "auth_tokens", "sessions", "messages", "files", "skills", "mcp_servers"} {
		if _, err := store.DB().ExecContext(ctx, "TRUNCATE TABLE "+tbl); err != nil {
			t.Fatalf("truncate %s: %v", tbl, err)
		}
	}
	cache, err := NewRedisCluster(ctx, redisAddrs, "", "")
	if err != nil {
		t.Fatalf("redis cluster: %v", err)
	}
	defer cache.Close()

	_, workerURL := startFakeWorker(t)
	objects := NewMemoryObjectStore()
	sandbox := &fakeSandbox{worker: workerURL}
	key := sha256.Sum256([]byte("integration-secret"))
	baseCfg := Config{
		SessionTTL: time.Hour, CookieSecure: false, SecretKey: key[:], MaxUploadBytes: 1 << 20, MaxArtifacts: 10,
		TempDir: t.TempDir(), LLM: LLMConfig{Provider: "openai", BaseURL: "http://mock/v1", Model: "mote-cloud-mock", RequiresAPIKey: false, MaxTokens: 4096, ContextWindow: 128000},
		AllowStdioMCP: false, DemoMCPURL: "http://mock-mcp/mcp",
	}
	cfg1, cfg2 := baseCfg, baseCfg
	cfg1.InstanceID, cfg2.InstanceID = "replica-a", "replica-b"
	srv1, err := NewServer(cfg1, store, cache, objects, sandbox, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv2, err := NewServer(cfg2, store, cache, objects, sandbox, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts1 := httptest.NewServer(srv1)
	defer ts1.Close()
	ts2 := httptest.NewServer(srv2)
	defer ts2.Close()

	do := func(base, method, token, path, contentType string, body []byte) (int, []byte, http.Header) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, base+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, data, resp.Header
	}
	jsonReq := func(base, method, token, path string, payload any) (int, []byte, http.Header) {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		return do(base, method, token, path, "application/json", body)
	}
	mustStatus := func(got, want int, what string, body []byte) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: status %d, want %d: %s", what, got, want, body)
		}
	}

	// Register two users through different replicas.
	status, body, _ := jsonReq(ts1.URL, http.MethodPost, "", "/api/auth/register", map[string]any{"email": "ada@example.com", "password": "password123", "name": "Ada"})
	mustStatus(status, http.StatusCreated, "register", body)
	var reg struct {
		Token string `json:"token"`
		User  User   `json:"user"`
	}
	_ = json.Unmarshal(body, &reg)
	tokenA := reg.Token
	status, body, _ = jsonReq(ts2.URL, http.MethodPost, "", "/api/auth/register", map[string]any{"email": "bob@example.com", "password": "password123", "name": "Bob"})
	mustStatus(status, http.StatusCreated, "register bob", body)
	var regB struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(body, &regB)
	tokenB := regB.Token
	if tokenA == "" || tokenB == "" {
		t.Fatal("missing tokens")
	}
	status, body, _ = jsonReq(ts2.URL, http.MethodGet, tokenA, "/api/auth/me", nil)
	mustStatus(status, http.StatusOK, "me via replica b", body)
	if !strings.Contains(string(body), "ada@example.com") {
		t.Fatalf("me response: %s", body)
	}
	status, _, _ = jsonReq(ts2.URL, http.MethodGet, "", "/api/sessions", nil)
	mustStatus(status, http.StatusUnauthorized, "unauthenticated sessions", nil)

	// Skills: upload SKILL.md via replica A, list via replica B.
	uploadSkill := func(base, token, content string) (int, []byte) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "weekly-report.md")
		_, _ = fw.Write([]byte(content))
		_ = mw.Close()
		status, body, _ := do(base, http.MethodPost, token, "/api/skills", mw.FormDataContentType(), buf.Bytes())
		return status, body
	}
	skillContent := "---\nname: weekly-report\ndescription: 整理周报\n---\n# 周报\n内容 v1\n"
	status, body = uploadSkill(ts1.URL, tokenA, skillContent)
	mustStatus(status, http.StatusCreated, "upload skill", body)
	var skillView SkillView
	_ = json.Unmarshal(body, &skillView)
	if skillView.Slug != "weekly-report" || skillView.Version != 1 || !strings.Contains(skillView.SKILLMD, "v1") {
		t.Fatalf("unexpected skill: %+v", skillView)
	}
	// Re-upload bumps version.
	status, body = uploadSkill(ts2.URL, tokenA, strings.ReplaceAll(skillContent, "v1", "v2"))
	mustStatus(status, http.StatusCreated, "re-upload skill", body)
	var skillV2 SkillView
	_ = json.Unmarshal(body, &skillV2)
	if skillV2.Version != 2 || skillV2.ID != skillView.ID {
		t.Fatalf("skill update should keep id and bump version: %+v", skillV2)
	}

	// MCP: create with header secret via A, list via B (no secret leak), update while keeping secret.
	status, body, _ = jsonReq(ts1.URL, http.MethodPost, tokenA, "/api/mcp", map[string]any{
		"name": "天气工具", "slug": "weather", "transport": "http", "url": "http://fake-mcp/mcp",
		"headers": map[string]string{"Authorization": "Bearer super-secret"}, "enabled": true, "require_confirmation": false, "timeout_sec": 15,
	})
	mustStatus(status, http.StatusCreated, "create mcp", body)
	if strings.Contains(string(body), "super-secret") {
		t.Fatal("MCP secret leaked in create response")
	}
	var mcpView MCPView
	_ = json.Unmarshal(body, &mcpView)
	if mcpView.Slug != "weather" || len(mcpView.HeaderKeys) != 1 || mcpView.HeaderKeys[0] != "Authorization" {
		t.Fatalf("unexpected mcp view: %+v", mcpView)
	}
	status, body, _ = jsonReq(ts2.URL, http.MethodGet, tokenA, "/api/mcp", nil)
	mustStatus(status, http.StatusOK, "list mcp", body)
	if strings.Contains(string(body), "super-secret") {
		t.Fatal("MCP secret leaked in list response")
	}
	mcpRaw, err := store.GetMCP(ctx, reg.User.ID, mcpView.ID)
	if err != nil {
		t.Fatal(err)
	}
	status, body, _ = jsonReq(ts2.URL, http.MethodPut, tokenA, "/api/mcp/"+mcpView.ID, map[string]any{
		"name": "天气工具", "slug": "weather", "transport": "http", "url": "http://fake-mcp/mcp",
		"headers": map[string]string{"Authorization": ""}, "enabled": true, "require_confirmation": false, "timeout_sec": 15,
	})
	mustStatus(status, http.StatusOK, "update mcp preserving secret", body)
	_ = mcpRaw
	mcpUpdated, _ := store.GetMCP(ctx, reg.User.ID, mcpView.ID)
	secrets, err := decryptSecrets(key[:], mcpUpdated.Secrets.encrypted)
	if err != nil || secrets.Headers["Authorization"] != "Bearer super-secret" {
		t.Fatalf("secret not preserved: %v %+v", err, secrets)
	}

	// Session creation via A picks up enabled skill + MCP; visible via B.
	status, body, _ = jsonReq(ts1.URL, http.MethodPost, tokenA, "/api/sessions", map[string]any{})
	mustStatus(status, http.StatusCreated, "create session", body)
	var sessView SessionView
	_ = json.Unmarshal(body, &sessView)
	if len(sessView.SelectedSkillIDs) != 1 || len(sessView.SelectedMCPIDs) != 1 {
		t.Fatalf("session defaults not applied: %+v", sessView)
	}
	status, body, _ = jsonReq(ts2.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID, nil)
	mustStatus(status, http.StatusOK, "get fresh session", body)
	var freshDetail SessionDetail
	_ = json.Unmarshal(body, &freshDetail)
	if freshDetail.State.Online || freshDetail.State.Busy {
		t.Fatalf("fresh session should not provision a sandbox: %+v", freshDetail.State)
	}
	if len(freshDetail.Runtime.Skills) != 5 || len(freshDetail.Runtime.MCP) != 1 {
		t.Fatalf("unexpected runtime summary: %+v", freshDetail.Runtime)
	}

	// Upload CSV via A, prompt via B.
	status, body, _ = do(ts1.URL, http.MethodPost, tokenA, "/api/sessions/"+sessView.ID+"/files?name=sales.csv", "application/octet-stream", []byte("team,amount\nEast,10\nWest,20\n"))
	mustStatus(status, http.StatusCreated, "upload csv", body)
	var csvFile FileView
	_ = json.Unmarshal(body, &csvFile)
	status, body, _ = jsonReq(ts2.URL, http.MethodPost, tokenA, "/api/sessions/"+sessView.ID+"/prompt", map[string]any{"content": "请分析销售数据", "file_ids": []string{csvFile.ID}})
	mustStatus(status, http.StatusAccepted, "prompt", body)
	var promptResp struct {
		TurnID string `json:"turn_id"`
		Cursor int64  `json:"cursor"`
	}
	_ = json.Unmarshal(body, &promptResp)
	if promptResp.TurnID == "" || promptResp.Cursor <= 0 {
		t.Fatalf("bad prompt response: %+v", promptResp)
	}
	if sandbox.ensureCount() != 1 {
		t.Fatalf("expected 1 sandbox ensure, got %d", sandbox.ensureCount())
	}
	firstSpec := sandbox.lastEnsure()
	if firstSpec.Key != "session-"+sessView.ID || len(firstSpec.Skills) != 1 || firstSpec.Config["mcp_servers"] == nil {
		t.Fatalf("sandbox spec missing config/skills: %+v", firstSpec)
	}
	if sv, ok := firstSpec.Config["mcp_servers"].(map[string]any); !ok || sv["weather"] == nil {
		t.Fatalf("sandbox config missing mcp server: %+v", firstSpec.Config["mcp_servers"])
	}
	if _, leaked := firstSpec.Config["api_key"]; leaked {
		t.Fatal("unexpected raw API key in worker config")
	}

	// Stream SSE through replica A using the pre-prompt cursor from replica B.
	sseCtx, sseCancel := context.WithTimeout(ctx, 15*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts1.URL+"/api/sessions/"+sessView.ID+"/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+tokenA)
	sseReq.Header.Set("Last-Event-ID", fmt.Sprint(promptResp.Cursor))
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("sse: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(sseResp.Body)
		t.Fatalf("sse status %d: %s", sseResp.StatusCode, data)
	}
	var eventTypes []string
	var doneEvent fakeEvent
	scanner := bufio.NewScanner(sseResp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		var ev fakeEvent
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		eventTypes = append(eventTypes, ev.Type)
		if ev.Type == "done" {
			doneEvent = ev
			break
		}
	}
	if doneEvent.Type != "done" || doneEvent.Payload["stop_reason"] != "stop" {
		t.Fatalf("did not receive done event; types=%v", eventTypes)
	}
	// Stop reading: close body explicitly (defer also closes).
	_ = sseResp.Body.Close()
	joined := strings.Join(eventTypes, ",")
	for _, want := range []string{"turn_start", "tool_call_start", "tool_call_result", "text_delta", "done"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing SSE event %s in %s", want, joined)
		}
	}
	if doneEvent.Seq <= promptResp.Cursor {
		t.Fatalf("replayed event seq %d <= cursor %d", doneEvent.Seq, promptResp.Cursor)
	}

	// After done, replica A's detail is synced and canonical.
	status, body, _ = jsonReq(ts1.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID, nil)
	mustStatus(status, http.StatusOK, "detail after done", body)
	var detail SessionDetail
	_ = json.Unmarshal(body, &detail)
	if detail.State.Busy || detail.Session.Status != "idle" {
		t.Fatalf("session not idle after done: %+v %+v", detail.State, detail.Session)
	}
	if len(detail.Messages) != 6 {
		t.Fatalf("expected 6 mirrored messages, got %d: %+v", len(detail.Messages), detail.Messages)
	}
	if len(detail.Files) != 2 {
		t.Fatalf("expected input + output files, got %+v", detail.Files)
	}
	var inputFile, outputFile FileView
	for _, f := range detail.Files {
		if f.Kind == "input" {
			inputFile = f
		}
		if f.Kind == "output" {
			outputFile = f
		}
	}
	if inputFile.Status != "attached" || inputFile.WorkerArtifactID == "" || outputFile.WorkerArtifactID != "art-1" || outputFile.Name != "report.md" {
		t.Fatalf("unexpected files: %+v", detail.Files)
	}
	if detail.Runtime.MCP[0].Connected != true || detail.Runtime.MCP[0].ToolCount != 2 {
		t.Fatalf("worker MCP status not merged: %+v", detail.Runtime.MCP)
	}
	fakeWorkerInst.mu.Lock()
	lastPrompt := fakeWorkerInst.sessions[sessView.ID].Prompts[len(fakeWorkerInst.sessions[sessView.ID].Prompts)-1]
	uploaded := append([]string(nil), fakeWorkerInst.sessions[sessView.ID].Uploaded...)
	fakeWorkerInst.mu.Unlock()
	if !strings.Contains(lastPrompt, attachmentMarker) || !strings.Contains(lastPrompt, "sales.csv") {
		t.Fatalf("prompt missing attachment context: %q", lastPrompt)
	}
	if len(uploaded) != 1 || uploaded[0] != "sales.csv" {
		t.Fatalf("worker did not receive upload: %v", uploaded)
	}

	// Download and preview the archived artifact via the other replica.
	status, body, hdr := do(ts2.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID+"/files/"+outputFile.ID+"/download", "", nil)
	mustStatus(status, http.StatusOK, "download artifact", body)
	if !bytes.Contains(body, []byte("Generated for: 请分析销售数据")) || hdr.Get("Content-Disposition") == "" {
		t.Fatalf("unexpected artifact body/headers: %q %v", body, hdr)
	}
	status, body, hdr = do(ts1.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID+"/files/"+outputFile.ID+"/content?preview=1", "", nil)
	mustStatus(status, http.StatusOK, "preview artifact", body)
	if hdr.Get("X-Preview-Truncated") != "0" || !strings.Contains(string(body), "# Report") {
		t.Fatalf("unexpected preview: %v %q", hdr, body)
	}

	// Cross-user isolation: Bob cannot read Ada's session, file, or SSE.
	status, _, _ = jsonReq(ts2.URL, http.MethodGet, tokenB, "/api/sessions/"+sessView.ID, nil)
	mustStatus(status, http.StatusNotFound, "cross-user session", nil)
	status, _, _ = do(ts1.URL, http.MethodGet, tokenB, "/api/sessions/"+sessView.ID+"/files/"+outputFile.ID+"/download", "", nil)
	mustStatus(status, http.StatusNotFound, "cross-user download", nil)
	status, _, _ = jsonReq(ts1.URL, http.MethodDelete, tokenB, "/api/sessions/"+sessView.ID, nil)
	mustStatus(status, http.StatusNotFound, "cross-user delete", nil)

	// Concurrent prompts from the two replicas: exactly one is accepted.
	results := make(chan int, 2)
	var wg sync.WaitGroup
	for _, base := range []string{ts1.URL, ts2.URL} {
		wg.Add(1)
		go func(base string) {
			defer wg.Done()
			st, _, _ := jsonReq(base, http.MethodPost, tokenA, "/api/sessions/"+sessView.ID+"/prompt", map[string]any{"content": "继续分析", "file_ids": []string{csvFile.ID}})
			results <- st
		}(base)
	}
	wg.Wait()
	close(results)
	accepted, conflicted := 0, 0
	for st := range results {
		switch st {
		case http.StatusAccepted:
			accepted++
		case http.StatusConflict:
			conflicted++
		default:
			t.Fatalf("unexpected concurrent prompt status %d", st)
		}
	}
	if accepted != 1 || conflicted != 1 {
		t.Fatalf("concurrent prompts: accepted=%d conflict=%d", accepted, conflicted)
	}
	// Wait for the fake turn to finish and reconcile.
	deadline := time.Now().Add(8 * time.Second)
	for {
		status, body, _ = jsonReq(ts2.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID, nil)
		if status == http.StatusOK {
			var d SessionDetail
			_ = json.Unmarshal(body, &d)
			if !d.State.Busy && d.Session.Status == "idle" && len(d.Messages) == 12 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("second turn did not finish; last detail: %s", body)
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Change configuration (skill updated / MCP removed) -> next prompt restarts
	// the sandbox with a new config hash under the same key.
	status, body, _ = jsonReq(ts2.URL, http.MethodPatch, tokenA, "/api/sessions/"+sessView.ID, map[string]any{"selected_mcp_ids": []string{}})
	mustStatus(status, http.StatusOK, "patch selection", body)
	status, body = uploadSkill(ts1.URL, tokenA, strings.ReplaceAll(skillContent, "v1", "v3"))
	mustStatus(status, http.StatusCreated, "skill v3", body)
	ensuresBefore := sandbox.ensureCount()
	status, body, _ = jsonReq(ts1.URL, http.MethodPost, tokenA, "/api/sessions/"+sessView.ID+"/prompt", map[string]any{"content": "再总结一次", "file_ids": []string{csvFile.ID}})
	mustStatus(status, http.StatusAccepted, "prompt after config change", body)
	if sandbox.ensureCount() <= ensuresBefore {
		t.Fatal("expected sandbox ensure after config change")
	}
	specAfter := sandbox.lastEnsure()
	if specAfter.ConfigHash == firstSpec.ConfigHash {
		t.Fatal("config hash did not change after skill update and MCP removal")
	}
	if len(specAfter.Skills) != 1 || !strings.Contains(string(specAfter.Skills[0].Files["SKILL.md"]), "v3") {
		t.Fatalf("new skill package not materialized: %+v", specAfter.Skills)
	}
	if mcps, _ := specAfter.Config["mcp_servers"].(map[string]any); len(mcps) != 0 {
		t.Fatalf("removed MCP still present in config: %v", mcps)
	}

	// Wait for the turn to finish before deleting the session.
	deadline = time.Now().Add(8 * time.Second)
	for {
		status, body, _ = jsonReq(ts1.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID, nil)
		var d SessionDetail
		_ = json.Unmarshal(body, &d)
		if status == http.StatusOK && !d.State.Busy && d.Session.Status == "idle" && len(d.Messages) == 18 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("config-change turn did not finish: %s", body)
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Delete via replica B: metadata, objects, and sandbox are cleaned up.
	status, body, _ = jsonReq(ts2.URL, http.MethodDelete, tokenA, "/api/sessions/"+sessView.ID, nil)
	mustStatus(status, http.StatusNoContent, "delete session", body)
	status, _, _ = jsonReq(ts1.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID, nil)
	mustStatus(status, http.StatusNotFound, "deleted session", nil)
	sandbox.mu.Lock()
	deleted := append([]string(nil), sandbox.deletes...)
	sandbox.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != "session-"+sessView.ID {
		t.Fatalf("sandbox delete not called: %v", deleted)
	}
	status, _, _ = do(ts2.URL, http.MethodGet, tokenA, "/api/sessions/"+sessView.ID+"/files/"+outputFile.ID+"/download", "", nil)
	mustStatus(status, http.StatusNotFound, "download after delete", nil)

	// Skill deletion via other replica; invalid MCP requests are rejected.
	status, body, _ = jsonReq(ts2.URL, http.MethodDelete, tokenA, "/api/skills/"+skillView.ID, nil)
	mustStatus(status, http.StatusNoContent, "delete skill", body)
	status, body, _ = jsonReq(ts1.URL, http.MethodPost, tokenA, "/api/mcp", map[string]any{"name": "bad", "transport": "http", "url": "ftp://x"})
	mustStatus(status, http.StatusBadRequest, "invalid mcp", body)
	status, _, _ = jsonReq(ts2.URL, http.MethodDelete, tokenA, "/api/mcp/"+mcpView.ID, nil)
	mustStatus(status, http.StatusNoContent, "delete mcp", nil)
}
