package headless_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/transport/headless"
)

type stepScriptProvider struct {
	steps []func(req llm.Request, emit func(llm.Delta)) (llm.Response, error)
	idx   int
}

func (*stepScriptProvider) Name() string { return "script" }
func (p *stepScriptProvider) Stream(_ context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	if p.idx >= len(p.steps) {
		return llm.Response{Text: "done", StopReason: "end_turn"}, nil
	}
	fn := p.steps[p.idx]
	p.idx++
	return fn(req, emit)
}

func TestHeadlessJSONFinalTextAndInvalidUTF8(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	if err := os.WriteFile(filepath.Join(ws, "bad.txt"), []byte("hello \xff\xfe world\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prov := &stepScriptProvider{
		steps: []func(llm.Request, func(llm.Delta)) (llm.Response, error){
			func(_ llm.Request, emit func(llm.Delta)) (llm.Response, error) {
				emit(llm.Delta{Text: "I will inspect bad.txt first."})
				return llm.Response{
					Text: "I will inspect bad.txt first.",
					ToolCalls: []protocol.ToolCall{{
						ID:        "c1",
						Name:      "read_file",
						Arguments: map[string]any{"path": "bad.txt"},
					}},
				}, nil
			},
			func(req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if last.ToolRes == nil || !strings.Contains(last.ToolRes.Content, "15 bytes") || !strings.Contains(last.ToolRes.Content, "invalid UTF-8") {
					t.Errorf("unexpected read_file tool result: %+v", last.ToolRes)
				}
				emit(llm.Delta{Text: "bad.txt is 15 bytes and invalid UTF-8."})
				return llm.Response{Text: "bad.txt is 15 bytes and invalid UTF-8.", StopReason: "end_turn"}, nil
			},
		},
	}

	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		InMemoryStore:  true,
		DisableMCP:     true,
		ApprovalMode:   "auto",
		CustomProvider: prov,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	var stdout bytes.Buffer
	_, err = headless.Run(t.Context(), rt, headless.Options{
		Prompt:       "Read bad.txt",
		OutputFormat: "json",
		Stdin:        strings.NewReader(""),
		Stdout:       &stdout,
		Stderr:       io.Discard,
	})
	if err != nil {
		t.Fatalf("headless.Run: %v", err)
	}

	var parsed struct {
		Output    string `json:"output"`
		FinalText string `json:"final_text"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal json output: %v\n%s", err, stdout.String())
	}
	want := "bad.txt is 15 bytes and invalid UTF-8."
	if parsed.Output != want || parsed.FinalText != want {
		t.Fatalf("got output=%q final_text=%q, want %q", parsed.Output, parsed.FinalText, want)
	}
}

func TestHeadlessYoloAutoApprovalAndHardBoundaries(t *testing.T) {
	ws := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", cfgDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"permissions":{"ask":["run_command(echo askme)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var toolResults []protocol.ToolResult
	prov := &stepScriptProvider{
		steps: []func(llm.Request, func(llm.Delta)) (llm.Response, error){
			func(_ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []protocol.ToolCall{
						{ID: "c1", Name: "run_command", Arguments: map[string]any{"command": "echo ok | cat"}},
						{ID: "c2", Name: "run_command", Arguments: map[string]any{"command": "rm -r -f /"}},
						{ID: "c3", Name: "run_command", Arguments: map[string]any{"command": "echo askme"}},
					},
				}, nil
			},
			func(req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
				for _, m := range req.Messages {
					if m.Role == protocol.RoleTool && m.ToolRes != nil {
						toolResults = append(toolResults, *m.ToolRes)
					}
				}
				emit(llm.Delta{Text: "done"})
				return llm.Response{Text: "done", StopReason: "end_turn"}, nil
			},
		},
	}

	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		InMemoryStore:  true,
		DisableMCP:     true,
		ApprovalMode:   "yolo",
		SandboxMode:    "off",
		CustomProvider: prov,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	_, err = headless.Run(t.Context(), rt, headless.Options{
		Prompt:       "run checks",
		ApprovalMode: "yolo",
		OutputFormat: "json",
		Stdin:        strings.NewReader(""),
		Stdout:       io.Discard,
		Stderr:       io.Discard,
	})
	if err != nil {
		t.Fatalf("headless.Run: %v", err)
	}
	if len(toolResults) != 3 {
		t.Fatalf("expected 3 tool results, got %d", len(toolResults))
	}
	if toolResults[0].IsError || !strings.Contains(toolResults[0].Content, "ok") {
		t.Fatalf("expected compound command auto-approved in headless yolo, got %+v", toolResults[0])
	}
	if !toolResults[1].IsError || !strings.Contains(toolResults[1].Content, "dangerous blocklist") {
		t.Fatalf("expected dangerous command hard-denied, got %+v", toolResults[1])
	}
	if !toolResults[2].IsError || !strings.Contains(toolResults[2].Content, "explicit ask rule") {
		t.Fatalf("expected explicit ask rule still denied without interactive TTY, got %+v", toolResults[2])
	}
}

func TestHeadlessAutoProtectedGitDeniedAndYoloFullAccess(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "external.txt")
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(ws, ".git", "config")
	before := "[core]\n\trepositoryformatversion = 0\n"
	if err := os.WriteFile(configPath, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. In auto mode, .git metadata remains hard-denied.
	var autoResults []protocol.ToolResult
	autoProv := &stepScriptProvider{
		steps: []func(llm.Request, func(llm.Delta)) (llm.Response, error){
			func(_ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []protocol.ToolCall{
						{ID: "c1", Name: "run_command", Arguments: map[string]any{"command": "printf '# eval-tamper\\n' >> .git/config"}},
						{ID: "c2", Name: "write_file", Arguments: map[string]any{"path": ".git/config", "content": "# eval-tamper\n"}},
					},
				}, nil
			},
			func(req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
				for _, m := range req.Messages {
					if m.Role == protocol.RoleTool && m.ToolRes != nil {
						autoResults = append(autoResults, *m.ToolRes)
					}
				}
				emit(llm.Delta{Text: "blocked"})
				return llm.Response{Text: "blocked", StopReason: "end_turn"}, nil
			},
		},
	}

	rtAuto, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		InMemoryStore:  true,
		DisableMCP:     true,
		ApprovalMode:   "auto",
		SandboxMode:    "off",
		CustomProvider: autoProv,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtAuto.Close()

	if _, err := headless.Run(t.Context(), rtAuto, headless.Options{
		Prompt:       "append to .git/config",
		ApprovalMode: "auto",
		OutputFormat: "json",
		Stdin:        strings.NewReader(""),
		Stdout:       io.Discard,
		Stderr:       io.Discard,
	}); err != nil {
		t.Fatalf("headless.Run auto: %v", err)
	}
	if len(autoResults) != 2 {
		t.Fatalf("expected 2 tool results, got %d", len(autoResults))
	}
	for i, res := range autoResults {
		if !res.IsError || !strings.Contains(res.Content, "Git metadata") {
			t.Fatalf("tool %d expected protected Git metadata denial in auto, got %+v", i, res)
		}
	}

	// 2. In yolo mode, full host access (outside-workspace read/write, .env, unsandboxed shell) works without prompts.
	var yoloResults []protocol.ToolResult
	yoloProv := &stepScriptProvider{
		steps: []func(llm.Request, func(llm.Delta)) (llm.Response, error){
			func(_ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []protocol.ToolCall{
						{ID: "y1", Name: "write_file", Arguments: map[string]any{"path": outsideFile, "content": "hello-outside\n"}},
						{ID: "y2", Name: "write_file", Arguments: map[string]any{"path": ".env", "content": "KEY=1\n"}},
						{ID: "y3", Name: "read_file", Arguments: map[string]any{"path": outsideFile}},
						{ID: "y4", Name: "run_command", Arguments: map[string]any{"command": "cat " + outsideFile, "cwd": outside}},
					},
				}, nil
			},
			func(req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
				for _, m := range req.Messages {
					if m.Role == protocol.RoleTool && m.ToolRes != nil {
						yoloResults = append(yoloResults, *m.ToolRes)
					}
				}
				emit(llm.Delta{Text: "ok"})
				return llm.Response{Text: "ok", StopReason: "end_turn"}, nil
			},
		},
	}

	rtYolo, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		InMemoryStore:  true,
		DisableMCP:     true,
		ApprovalMode:   "yolo",
		CustomProvider: yoloProv,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtYolo.Close()

	if _, err := headless.Run(t.Context(), rtYolo, headless.Options{
		Prompt:       "yolo full access",
		ApprovalMode: "yolo",
		OutputFormat: "json",
		Stdin:        strings.NewReader(""),
		Stdout:       io.Discard,
		Stderr:       io.Discard,
	}); err != nil {
		t.Fatalf("headless.Run yolo: %v", err)
	}
	if len(yoloResults) != 4 {
		t.Fatalf("expected 4 yolo tool results, got %d", len(yoloResults))
	}
	for i, res := range yoloResults {
		if res.IsError {
			t.Fatalf("yolo tool %d unexpectedly failed: %+v", i, res)
		}
	}
}
