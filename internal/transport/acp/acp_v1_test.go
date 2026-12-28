package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

func decodeNDJSON(t *testing.T, raw string) []rpcFrame {
	t.Helper()
	var frames []rpcFrame
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var f rpcFrame
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("decode frame %q: %v", line, err)
		}
		frames = append(frames, f)
	}
	return frames
}

func TestInitializeNegotiatesVersionAndCapabilities(t *testing.T) {
	t.Run("v2 client downgrades cleanly to v1", func(t *testing.T) {
		var out bytes.Buffer
		srv := NewServer(nil, nil, &out)
		srv.handle(t.Context(), rpcFrame{
			ID:     1,
			Method: "initialize",
			Params: map[string]any{
				"protocolVersion": 2,
				"clientInfo":      map[string]any{"name": "zed", "version": "1.0.0"},
				"clientCapabilities": map[string]any{
					"fs":       map[string]any{"readTextFile": true, "writeTextFile": true},
					"terminal": true,
				},
			},
		})
		frames := decodeNDJSON(t, out.String())
		if len(frames) != 1 || frames[0].Error != nil {
			t.Fatalf("unexpected frames: %+v", frames)
		}
		res, _ := frames[0].Result.(map[string]any)
		if int(res["protocolVersion"].(float64)) != 1 {
			t.Fatalf("expected negotiated protocolVersion=1, got %v", res["protocolVersion"])
		}
		if srv.ProtocolVersion() != ProtocolVersionV1 {
			t.Fatalf("server protocolVersion = %v", srv.ProtocolVersion())
		}
		caps := srv.ClientCapabilities()
		if !caps.FS.ReadTextFile || !caps.FS.WriteTextFile || !caps.Terminal {
			t.Fatalf("unexpected client caps: %+v", caps)
		}
		agentCaps, _ := res["agentCapabilities"].(map[string]any)
		if load, _ := agentCaps["loadSession"].(bool); !load {
			t.Fatalf("loadSession should be true: %+v", agentCaps)
		}
		promptCaps, _ := agentCaps["promptCapabilities"].(map[string]any)
		if emb, _ := promptCaps["embeddedContext"].(bool); !emb {
			t.Fatalf("embeddedContext should be true: %+v", promptCaps)
		}
		sessCaps, _ := agentCaps["sessionCapabilities"].(map[string]any)
		if _, ok := sessCaps["list"].(map[string]any); !ok {
			t.Fatalf("sessionCapabilities.list missing: %+v", sessCaps)
		}
		if _, ok := sessCaps["resume"].(map[string]any); !ok {
			t.Fatalf("sessionCapabilities.resume missing: %+v", sessCaps)
		}
	})

	t.Run("rejects invalid protocolVersion", func(t *testing.T) {
		for _, bad := range []any{0, -1, 1.5, "1"} {
			var out bytes.Buffer
			NewServer(nil, nil, &out).handle(t.Context(), rpcFrame{
				ID:     1,
				Method: "initialize",
				Params: map[string]any{"protocolVersion": bad},
			})
			frames := decodeNDJSON(t, out.String())
			if len(frames) != 1 || frames[0].Error == nil || frames[0].Error.Code != errCodeInvalidParams {
				t.Fatalf("bad=%v expected -32602, got %+v", bad, frames)
			}
		}
	})

	t.Run("v2 seam is reserved and unimplemented", func(t *testing.T) {
		var out bytes.Buffer
		srv := NewServer(nil, nil, &out)
		h := srv.handlerFor(ProtocolVersionV2)
		if h.Version() != ProtocolVersionV2 {
			t.Fatalf("expected v2 handler version, got %v", h.Version())
		}
		h.Handle(t.Context(), rpcFrame{ID: 9, Method: "session/new"})
		frames := decodeNDJSON(t, out.String())
		if len(frames) != 1 || frames[0].Error == nil || frames[0].Error.Code != errCodeMethodNotFound {
			t.Fatalf("expected reserved v2 -32601 error, got %+v", frames)
		}
	})
}

func TestAuthenticateMethod(t *testing.T) {
	var out bytes.Buffer
	srv := NewServer(nil, nil, &out)
	srv.handle(t.Context(), rpcFrame{ID: 1, Method: "authenticate", Params: map[string]any{"methodId": "configured"}})
	srv.handle(t.Context(), rpcFrame{ID: 2, Method: "authenticate", Params: map[string]any{"methodId": "unknown"}})
	srv.handle(t.Context(), rpcFrame{ID: 3, Method: "authenticate", Params: map[string]any{}})
	frames := decodeNDJSON(t, out.String())
	if len(frames) != 3 {
		t.Fatalf("expected 3 frames, got %d", len(frames))
	}
	if frames[0].Error != nil {
		t.Fatalf("configured auth failed: %+v", frames[0])
	}
	if frames[1].Error == nil || frames[1].Error.Code != errCodeInvalidParams {
		t.Fatalf("unknown auth expected -32602: %+v", frames[1])
	}
	if frames[2].Error == nil || frames[2].Error.Code != errCodeInvalidParams {
		t.Fatalf("empty auth expected -32602: %+v", frames[2])
	}
}

func TestSessionLifecycleConfigAndHistoryReplay(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("DEEPSEEK_API_KEY", "sk-acp-lifecycle-test")
	ws := t.TempDir()
	provider := &acpRecordingProvider{}
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace: ws, InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	var out bytes.Buffer
	srv := NewServer(rt, nil, &out)

	// Relative cwd, missing command, unadvertised http/sse transport, and broken stdio MCP servers are rejected.
	srv.handle(t.Context(), rpcFrame{ID: 1, Method: "session/new", Params: map[string]any{"cwd": "relative/path"}})
	srv.handle(t.Context(), rpcFrame{ID: 2, Method: "session/new", Params: map[string]any{
		"cwd":        ws,
		"mcpServers": []any{map[string]any{"name": "bad"}},
	}})
	srv.handle(t.Context(), rpcFrame{ID: 21, Method: "session/new", Params: map[string]any{
		"cwd":        ws,
		"mcpServers": []any{map[string]any{"name": "remote", "type": "http", "url": "https://example.com/mcp"}},
	}})
	srv.handle(t.Context(), rpcFrame{ID: 22, Method: "session/new", Params: map[string]any{
		"cwd":        ws,
		"mcpServers": []any{map[string]any{"name": "not-mcp", "command": "/bin/echo"}},
	}})
	errFrames := decodeNDJSON(t, out.String())
	if len(errFrames) != 4 || errFrames[0].Error == nil || errFrames[0].Error.Code != errCodeInvalidParams ||
		errFrames[1].Error == nil || errFrames[1].Error.Code != errCodeInvalidParams ||
		errFrames[2].Error == nil || errFrames[2].Error.Code != errCodeInvalidParams ||
		errFrames[3].Error == nil {
		t.Fatalf("expected MCP validation & handshake errors, got %+v", errFrames)
	}
	out.Reset()

	// Valid session/new returns sessionId, modes, configOptions and emits available_commands_update.
	srv.handle(t.Context(), rpcFrame{ID: 3, Method: "session/new", Params: map[string]any{
		"cwd":        ws,
		"title":      "Demo Session",
		"mcpServers": []any{},
	}})
	newFrames := decodeNDJSON(t, out.String())
	if len(newFrames) < 2 {
		t.Fatalf("expected response + available_commands_update, got %+v", newFrames)
	}
	res := newFrames[0].Result.(map[string]any)
	sid := res["sessionId"].(string)
	if sid == "" {
		t.Fatal("empty sessionId")
	}
	if _, ok := res["configOptions"].([]any); !ok {
		t.Fatalf("missing configOptions in session/new: %+v", res)
	}
	if newFrames[1].Method != "session/update" {
		t.Fatalf("expected available_commands_update notification, got %+v", newFrames[1])
	}
	out.Reset()

	// session/set_mode emits current_mode_update + config_option_update.
	srv.handle(t.Context(), rpcFrame{ID: 4, Method: "session/set_mode", Params: map[string]any{
		"sessionId": sid, "modeId": "plan",
	}})
	modeFrames := decodeNDJSON(t, out.String())
	if len(modeFrames) != 3 || modeFrames[0].Error != nil {
		t.Fatalf("expected reply + 2 updates for set_mode, got %+v", modeFrames)
	}
	out.Reset()

	// session/set_config_option changes thought_level and returns updated configOptions.
	srv.handle(t.Context(), rpcFrame{ID: 5, Method: "session/set_config_option", Params: map[string]any{
		"sessionId": sid, "configId": "thought_level", "value": "low",
	}})
	cfgFrames := decodeNDJSON(t, out.String())
	if len(cfgFrames) != 2 || cfgFrames[0].Error != nil {
		t.Fatalf("expected reply + config_option_update, got %+v", cfgFrames)
	}
	if _, ok := cfgFrames[0].Result.(map[string]any)["configOptions"].([]any); !ok {
		t.Fatalf("missing configOptions in set_config_option result: %+v", cfgFrames[0].Result)
	}
	out.Reset()

	// Seed history messages + plan, then verify session/load replays them.
	if err := rt.Store.AppendMessage(t.Context(), protocol.Message{
		ID: "m1", SessionID: sid, Role: protocol.RoleUser, Content: "hello user",
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Store.AppendMessage(t.Context(), protocol.Message{
		ID: "m2", ParentID: "m1", SessionID: sid, Role: protocol.RoleAssistant, Thinking: "pondering", Content: "hello assistant",
		ToolCalls: []protocol.ToolCall{{ID: "tc1", Name: "read_file", Arguments: map[string]any{"path": "README.md"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Store.AppendMessage(t.Context(), protocol.Message{
		ID: "m3", ParentID: "m2", SessionID: sid, Role: protocol.RoleTool,
		ToolRes: &protocol.ToolResult{ToolCallID: "tc1", Name: "read_file", Content: "readme body"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.UpdateSessionSettings(t.Context(), sid, func(st *protocol.SessionSettings) error {
		st.PlanItems = []protocol.PlanItem{{ID: "1", Title: "Check README", Status: "completed"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	srv.handle(t.Context(), rpcFrame{ID: 6, Method: "session/load", Params: map[string]any{"sessionId": sid}})
	loadFrames := decodeNDJSON(t, out.String())
	var updateKinds []string
	var sawLoadResult bool
	for _, f := range loadFrames {
		if f.ID != nil && f.Result != nil {
			sawLoadResult = true
		}
		if f.Method == "session/update" {
			upd := f.Params["update"].(map[string]any)
			updateKinds = append(updateKinds, upd["sessionUpdate"].(string))
		}
	}
	if !sawLoadResult {
		t.Fatalf("missing session/load response")
	}
	for _, want := range []string{"user_message_chunk", "agent_thought_chunk", "agent_message_chunk", "tool_call", "tool_call_update", "plan", "available_commands_update"} {
		found := false
		for _, got := range updateKinds {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("session/load missing update %q; got %v", want, updateKinds)
		}
	}
	out.Reset()

	// session/load on unknown session returns -32002 Resource not found.
	srv.handle(t.Context(), rpcFrame{ID: 7, Method: "session/load", Params: map[string]any{"sessionId": "does-not-exist"}})
	notFoundFrames := decodeNDJSON(t, out.String())
	if len(notFoundFrames) != 1 || notFoundFrames[0].Error == nil || notFoundFrames[0].Error.Code != errCodeResourceNotFound {
		t.Fatalf("expected -32002 for missing session, got %+v", notFoundFrames)
	}
	out.Reset()

	// session/list returns ACP SessionInfo entries and supports cwd filter.
	srv.handle(t.Context(), rpcFrame{ID: 8, Method: "session/list", Params: map[string]any{"cwd": ws}})
	listFrames := decodeNDJSON(t, out.String())
	if len(listFrames) != 1 || listFrames[0].Error != nil {
		t.Fatalf("session/list failed: %+v", listFrames)
	}
	sessions := listFrames[0].Result.(map[string]any)["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session for cwd=%s, got %+v", ws, sessions)
	}
	s0 := sessions[0].(map[string]any)
	if s0["sessionId"] != sid || filepath.Clean(s0["cwd"].(string)) != filepath.Clean(ws) {
		t.Fatalf("unexpected SessionInfo: %+v", s0)
	}
}

func TestPromptEmbeddedResourceAndResourceLink(t *testing.T) {
	rawPNG := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nimg"))
	text, images, err := parseACPPrompt([]any{
		map[string]any{"type": "text", "text": "Inspect these:"},
		map[string]any{
			"type": "resource",
			"resource": map[string]any{
				"uri":      "file:///tmp/demo.go",
				"mimeType": "text/x-go",
				"text":     "package demo",
			},
		},
		map[string]any{
			"type": "resource",
			"resource": map[string]any{
				"uri":      "file:///tmp/pic.png",
				"mimeType": "image/png",
				"blob":     rawPNG,
			},
		},
		map[string]any{
			"type":        "resource_link",
			"uri":         "file:///tmp/README.md",
			"name":        "README.md",
			"description": "Project overview",
		},
	})
	if err != nil {
		t.Fatalf("parseACPPrompt error: %v", err)
	}
	if !strings.Contains(text, "package demo") || !strings.Contains(text, "file:///tmp/README.md") {
		t.Fatalf("unexpected prompt text: %q", text)
	}
	if len(images) != 1 || images[0].MIMEType != "image/png" {
		t.Fatalf("unexpected images: %+v", images)
	}
}

type blockingProvider struct {
	started chan struct{}
}

func (p *blockingProvider) Name() string { return "blocking" }
func (p *blockingProvider) Stream(ctx context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	select {
	case p.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func TestSessionCancelNotificationReturnsCancelledStopReason(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{}, 1)}
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace: t.TempDir(), InMemoryStore: true, DisableMCP: true,
		ApprovalMode: "auto", CustomProvider: prov,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	sess, err := rt.NewSession(t.Context(), "cancel-test")
	if err != nil {
		t.Fatal(err)
	}

	in, send := io.Pipe()
	output, out := io.Pipe()
	defer output.Close()
	srv := NewServer(rt, in, out)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(t.Context()); out.Close() }()

	_, _ = fmt.Fprintf(send, `{"jsonrpc":"2.0","id":10,"method":"session/prompt","params":{"sessionId":%q,"prompt":"wait"}}`+"\n", sess.ID)
	select {
	case <-prov.started:
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not start")
	}

	// Send session/cancel as a JSON-RPC notification (no id).
	_, _ = fmt.Fprintf(send, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":%q}}`+"\n", sess.ID)

	sc := bufio.NewScanner(output)
	var stopReason string
	for sc.Scan() {
		var f rpcFrame
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			t.Fatal(err)
		}
		if f.ID != nil {
			res, _ := f.Result.(map[string]any)
			stopReason, _ = res["stopReason"].(string)
			break
		}
	}
	_ = send.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if stopReason != "cancelled" {
		t.Fatalf("expected stopReason=cancelled, got %q", stopReason)
	}
}

func TestClientCapabilityMethodsAndGating(t *testing.T) {
	in, send := io.Pipe()
	output, out := io.Pipe()
	defer output.Close()
	srv := NewServer(nil, in, out)

	path := filepath.Join(t.TempDir(), "a.txt")

	// Before initialize advertises fs/terminal, calls are gated.
	if _, err := srv.ReadTextFile(t.Context(), "s1", path, 0, 0); !errors.Is(err, ErrClientCapabilityUnsupported) {
		t.Fatalf("expected unsupported error, got %v", err)
	}
	if _, err := srv.CreateTerminal(t.Context(), TerminalCreateRequest{SessionID: "s1", Command: "echo"}); !errors.Is(err, ErrClientCapabilityUnsupported) {
		t.Fatalf("expected unsupported error, got %v", err)
	}

	// Advertise fs + terminal capabilities and test round-trip over stdio pipes.
	srv.recordInitialize(ProtocolVersionV1, ClientInfo{Name: "editor"}, ClientCapabilities{
		FS:       ClientFSCapabilities{ReadTextFile: true, WriteTextFile: true},
		Terminal: true,
	})

	done := make(chan error, 1)
	go func() { done <- srv.Serve(t.Context()); out.Close() }()

	// Fake editor client responding to agent reverse-RPC calls.
	go func() {
		sc := bufio.NewScanner(output)
		for sc.Scan() {
			var req rpcFrame
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				return
			}
			var result any
			switch req.Method {
			case "fs/read_text_file":
				result = map[string]any{"content": "hello from editor"}
			case "fs/write_text_file":
				result = map[string]any{}
			case "terminal/create":
				result = map[string]any{"terminalId": "term-1"}
			case "terminal/output":
				result = map[string]any{"output": "ok\n", "truncated": false, "exitStatus": map[string]any{"exitCode": 0}}
			case "terminal/wait_for_exit":
				result = map[string]any{"exitCode": 0}
			case "terminal/kill", "terminal/release":
				result = map[string]any{}
			case "session/request_permission":
				result = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}}
			}
			b, _ := json.Marshal(rpcFrame{JSONRPC: "2.0", ID: req.ID, Result: result})
			_, _ = fmt.Fprintln(send, string(b))
		}
	}()

	content, err := srv.ReadTextFile(t.Context(), "s1", path, 1, 10)
	if err != nil || content != "hello from editor" {
		t.Fatalf("ReadTextFile = %q, %v", content, err)
	}
	if err := srv.WriteTextFile(t.Context(), "s1", path, "new"); err != nil {
		t.Fatalf("WriteTextFile: %v", err)
	}
	termID, err := srv.CreateTerminal(t.Context(), TerminalCreateRequest{SessionID: "s1", Command: "echo", Args: []string{"ok"}})
	if err != nil || termID != "term-1" {
		t.Fatalf("CreateTerminal = %q, %v", termID, err)
	}
	termOut, err := srv.TerminalOutput(t.Context(), "s1", termID)
	if err != nil || termOut.Output != "ok\n" || termOut.ExitStatus == nil || termOut.ExitStatus.ExitCode == nil || *termOut.ExitStatus.ExitCode != 0 {
		t.Fatalf("TerminalOutput = %+v, %v", termOut, err)
	}
	exitSt, err := srv.WaitForTerminalExit(t.Context(), "s1", termID)
	if err != nil || exitSt.ExitCode == nil || *exitSt.ExitCode != 0 {
		t.Fatalf("WaitForTerminalExit = %+v, %v", exitSt, err)
	}
	if err := srv.KillTerminal(t.Context(), "s1", termID); err != nil {
		t.Fatalf("KillTerminal: %v", err)
	}
	if err := srv.ReleaseTerminal(t.Context(), "s1", termID); err != nil {
		t.Fatalf("ReleaseTerminal: %v", err)
	}
	outcome, err := srv.RequestPermission(t.Context(), "s1", map[string]any{"toolCallId": "c1"}, []PermissionOption{{OptionID: "allow_once", Name: "Allow", Kind: "allow_once"}})
	if err != nil || outcome.Outcome != "selected" || outcome.OptionID != "allow_once" {
		t.Fatalf("RequestPermission = %+v, %v", outcome, err)
	}

	_ = send.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
