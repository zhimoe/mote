package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type promptRecorder struct {
	mu     sync.Mutex
	calls  int
	prompt string
	steps  []llm.Response
}

func (p *promptRecorder) Name() string { return "prompt-recorder" }

func (p *promptRecorder) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	p.mu.Lock()
	p.calls++
	if p.calls == 1 {
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == protocol.RoleUser {
				p.prompt = req.Messages[i].Content
				break
			}
		}
	}
	resp := llm.Response{Text: "ok", StopReason: "end_turn"}
	if len(p.steps) > 0 {
		resp = p.steps[0]
		p.steps = p.steps[1:]
	}
	p.mu.Unlock()
	if resp.Text != "" && onDelta != nil {
		onDelta(llm.Delta{Text: resp.Text})
	}
	return resp, nil
}

func (p *promptRecorder) snapshot() (calls int, prompt string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.prompt
}

func newPromptTestModel(t *testing.T, p llm.Provider) (*model, *runtime.Runtime, string) {
	t.Helper()
	ws := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	t.Setenv("MOTE_DATA_DIR", t.TempDir())
	rt, err := runtime.New(t.Context(), runtime.Options{
		Workspace:      ws,
		InMemoryStore:  true,
		DisableMCP:     true,
		CustomProvider: p,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	sess, err := rt.EnsureSession(t.Context(), "initial-prompt", "CLI Session", "", "")
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(t.Context(), rt, sess.ID)
	m.width, m.height = 100, 30
	m.layout()
	m.refreshViewport(true)
	return m, rt, ws
}

func waitForTurnDone(t *testing.T, m *model) turnDoneMsg {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-m.evCh:
			if done, ok := msg.(turnDoneMsg); ok {
				return done
			}
		case <-timer.C:
			t.Fatal("timeout waiting for initial turn to finish")
		}
	}
}

func TestInitialPromptRunsOnce(t *testing.T) {
	provider := &promptRecorder{}
	m, _, _ := newPromptTestModel(t, provider)
	m.initialPrompt = "检查当前项目"

	if cmd := m.Init(); cmd == nil {
		t.Fatal("Init returned nil command")
	}
	if !m.busy {
		t.Fatal("initial prompt did not start a turn")
	}
	if m.initialPrompt != "" {
		t.Fatalf("initial prompt was not consumed: %q", m.initialPrompt)
	}
	if len(m.entries) == 0 || m.entries[0].kind != entryUser || m.entries[0].text != "检查当前项目" {
		t.Fatalf("initial prompt missing from transcript: %+v", m.entries)
	}

	done := waitForTurnDone(t, m)
	if done.err != nil {
		t.Fatalf("initial turn failed: %v", done.err)
	}
	calls, prompt := provider.snapshot()
	if calls != 1 {
		t.Fatalf("provider calls = %d, want 1", calls)
	}
	if !strings.Contains(prompt, "检查当前项目") {
		t.Fatalf("initial provider prompt = %q", prompt)
	}

	// Bubble Tea calls Init once, but a repeated call must not resend the prompt.
	m.Init()
	if calls, _ := provider.snapshot(); calls != 1 {
		t.Fatalf("repeated Init sent the prompt again: calls = %d", calls)
	}
}

func TestInitialPromptDerivesSessionTitle(t *testing.T) {
	provider := &promptRecorder{}
	m, rt, _ := newPromptTestModel(t, provider)
	m.initialPrompt = "检查当前项目并修复 resume 列表"
	if cmd := m.Init(); cmd == nil {
		t.Fatal("Init returned nil command")
	}
	if done := waitForTurnDone(t, m); done.err != nil {
		t.Fatalf("initial turn failed: %v", done.err)
	}
	sess, err := rt.Store.GetSession(t.Context(), m.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Title != "检查当前项目并修复 resume 列表" {
		t.Fatalf("session title = %q, want prompt-derived title", sess.Title)
	}
}

func TestInitialPromptHonorsPlanMode(t *testing.T) {
	provider := &promptRecorder{steps: []llm.Response{
		{ToolCalls: []protocol.ToolCall{{
			ID:        "write-1",
			Name:      "write_file",
			Arguments: map[string]any{"path": "blocked.txt", "content": "no"},
		}}},
		{Text: "finished", StopReason: "end_turn"},
	}}
	m, rt, ws := newPromptTestModel(t, provider)
	if _, err := rt.SetSessionMode(t.Context(), m.sessionID, "plan"); err != nil {
		t.Fatal(err)
	}
	m.initialPrompt = "写一个文件"

	m.Init()
	done := waitForTurnDone(t, m)
	if done.err != nil {
		t.Fatalf("turn failed: %v", done.err)
	}
	if _, err := os.Stat(filepath.Join(ws, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("plan mode initial prompt wrote a file: %v", err)
	}

	msgs, err := rt.Store.ListBranch(t.Context(), m.sessionID, "")
	if err != nil {
		t.Fatal(err)
	}
	denied := false
	for _, msg := range msgs {
		if msg.Role == protocol.RoleTool && msg.ToolRes != nil && msg.ToolRes.IsError && strings.Contains(msg.ToolRes.Content, "plan mode") {
			denied = true
			break
		}
	}
	if !denied {
		t.Fatalf("expected plan mode denial in transcript: %+v", msgs)
	}
	if calls, _ := provider.snapshot(); calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (tool denial then final answer)", calls)
	}
}
