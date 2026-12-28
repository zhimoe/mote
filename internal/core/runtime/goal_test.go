package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

type goalScriptProvider struct {
	cycleCalls   int
	targetPath   string
	sawLedger    bool
	sawVerifyErr bool
}

func (*goalScriptProvider) Name() string { return "goal-script" }
func (p *goalScriptProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.cycleCalls++
	if strings.Contains(req.System, "[Active Goal Ledger]") {
		p.sawLedger = true
	}
	for _, m := range req.Messages {
		if strings.Contains(m.Content, "Verification command") && strings.Contains(m.Content, "FAILED") {
			p.sawVerifyErr = true
		}
	}
	switch p.cycleCalls {
	case 1:
		// Cycle 1: write a broken marker file so verification fails.
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:        "g1",
				Name:      "write_file",
				Arguments: map[string]any{"path": p.targetPath, "content": "broken\n"},
			}},
		}, nil
	case 2:
		return llm.Response{Text: "Initial write complete.", StopReason: "end_turn"}, nil
	case 3:
		// Cycle 2: fix the file after verification failure feedback.
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:        "g2",
				Name:      "write_file",
				Arguments: map[string]any{"path": p.targetPath, "content": "ok\n"},
			}},
		}, nil
	default:
		return llm.Response{Text: "Fixed target file.", StopReason: "end_turn"}, nil
	}
}

func TestRunGoalVerificationGateAndLedger(t *testing.T) {
	ws := t.TempDir()
	prov := &goalScriptProvider{targetPath: "status.txt"}
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: prov,
	})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	defer rt.Close()

	state, err := rt.RunGoal(t.Context(), GoalSpec{
		SessionID:     "sess-goal-1",
		Goal:          "Make status.txt contain ok",
		VerifyCommand: "grep -qx ok status.txt",
		MaxCycles:     4,
	}, nil)
	if err != nil {
		t.Fatalf("RunGoal: %v", err)
	}
	if state.Status != GoalCompleted {
		t.Fatalf("goal status = %s (err=%q), want completed", state.Status, state.LastError)
	}
	if state.Cycle != 2 {
		t.Fatalf("goal cycles = %d, want 2", state.Cycle)
	}
	if !state.LastVerifyOK {
		t.Fatalf("expected LastVerifyOK=true: %+v", state)
	}
	if !prov.sawLedger {
		t.Fatal("expected [Active Goal Ledger] to be injected into system prompt")
	}
	if !prov.sawVerifyErr {
		t.Fatal("expected Cycle 1 verification failure to be fed back into Cycle 2")
	}
	data, err := os.ReadFile(filepath.Join(ws, "status.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("status.txt = %q err=%v", string(data), err)
	}
}

type noProgressProvider struct{}

func (*noProgressProvider) Name() string { return "no-progress" }
func (*noProgressProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return llm.Response{Text: "I think it is done.", StopReason: "end_turn"}, nil
}

func TestRunGoalBlocksOnNoProgress(t *testing.T) {
	ws := t.TempDir()
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: &noProgressProvider{},
	})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	defer rt.Close()

	state, err := rt.RunGoal(t.Context(), GoalSpec{
		SessionID:       "sess-goal-stuck",
		Goal:            "Make missing file pass",
		VerifyCommand:   "test -f never_created.txt",
		MaxCycles:       5,
		NoProgressLimit: 2,
	}, nil)
	if err != nil {
		t.Fatalf("RunGoal: %v", err)
	}
	if state.Status != GoalBlocked {
		t.Fatalf("goal status = %s, want blocked", state.Status)
	}
	if state.Cycle != 2 {
		t.Fatalf("expected breaker at cycle 2, got %d", state.Cycle)
	}
	if len(state.DeadEnds) == 0 {
		t.Fatalf("expected dead-end entries recorded: %+v", state)
	}
}

func TestRunGoalRejectsPolicyDeniedVerify(t *testing.T) {
	ws := t.TempDir()
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "auto",
		DisableMCP:     true,
		CustomProvider: &noProgressProvider{},
	})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	defer rt.Close()

	_, err = rt.RunGoal(t.Context(), GoalSpec{
		SessionID:     "sess-goal-deny",
		Goal:          "dangerous check",
		VerifyCommand: "rm -rf /",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "blocked by policy") {
		t.Fatalf("expected policy denial for dangerous verify command, got %v", err)
	}
}

type openAIStopGoalProvider struct {
	calls    int
	sawTools map[string]bool
}

func (*openAIStopGoalProvider) Name() string { return "deepseek" }
func (p *openAIStopGoalProvider) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.calls++
	if p.sawTools == nil {
		p.sawTools = make(map[string]bool, len(req.Tools))
	}
	for _, spec := range req.Tools {
		p.sawTools[spec.Name] = true
	}
	return llm.Response{Text: "All done.", StopReason: "stop"}, nil
}

func TestRunGoalCompletesOnOpenAIStopReasonAndActivatesSubagents(t *testing.T) {
	ws := t.TempDir()
	prov := &openAIStopGoalProvider{}
	rt, err := New(t.Context(), Options{
		Workspace:      ws,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: prov,
	})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	defer rt.Close()

	state, err := rt.RunGoal(t.Context(), GoalSpec{
		SessionID: "sess-goal-openai-stop",
		Goal:      "Audit and finish cleanly",
		MaxCycles: 4,
	}, nil)
	if err != nil {
		t.Fatalf("RunGoal: %v", err)
	}
	if state.Status != GoalCompleted {
		t.Fatalf("goal status = %s (err=%q), want completed", state.Status, state.LastError)
	}
	if state.Cycle != 1 || prov.calls != 1 {
		t.Fatalf("expected single-cycle completion on stop_reason=stop, got cycle=%d calls=%d", state.Cycle, prov.calls)
	}
	for _, want := range []string{"update_plan", "spawn_agent", "codemode"} {
		if !prov.sawTools[want] {
			t.Fatalf("expected /goal to activate %q upfront, saw tools=%v", want, prov.sawTools)
		}
	}
}

type readOnlyCodemodeGoalProvider struct {
	step int
}

func (*readOnlyCodemodeGoalProvider) Name() string { return "ro-codemode" }
func (p *readOnlyCodemodeGoalProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.step++
	if p.step%2 == 1 {
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:   "cm-ro",
				Name: "codemode",
				Arguments: map[string]any{
					"code": `return callTool("read_file", { path: "note.txt" });`,
				},
			}},
		}, nil
	}
	return llm.Response{Text: "Still checking.", StopReason: "end_turn"}, nil
}

type mutatingCodemodeGoalProvider struct {
	step int
}

func (*mutatingCodemodeGoalProvider) Name() string { return "mut-codemode" }
func (p *mutatingCodemodeGoalProvider) Stream(_ context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	p.step++
	if p.step == 1 {
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:   "cm-mut",
				Name: "codemode",
				Arguments: map[string]any{
					"code": `return callTool("write_file", { path: "status.txt", content: "ok\n" });`,
				},
			}},
		}, nil
	}
	return llm.Response{Text: "Updated via codemode.", StopReason: "end_turn"}, nil
}

func TestRunGoalCodemodeMutationAccuracyAndUnattendedTimeout(t *testing.T) {
	t.Run("read-only codemode does not bypass no-progress breaker", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "note.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rt, err := New(t.Context(), Options{
			Workspace:      ws,
			InMemoryStore:  true,
			ApprovalMode:   "yolo",
			DisableMCP:     true,
			CustomProvider: &readOnlyCodemodeGoalProvider{},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		if got := rt.UnattendedTurnTimeoutSec(); got != 2700 {
			t.Fatalf("UnattendedTurnTimeoutSec() = %d, want 2700", got)
		}
		rt.Config.Agent.TurnTimeoutSec = 1200
		if got := rt.UnattendedTurnTimeoutSec(); got != 0 {
			t.Fatalf("UnattendedTurnTimeoutSec() with explicit config = %d, want 0", got)
		}
		rt.Config.Agent.TurnTimeoutSec = 0

		st, err := rt.RunGoal(t.Context(), GoalSpec{
			SessionID:       "sess-goal-cm-ro",
			Goal:            "Create missing file",
			VerifyCommand:   "test -f never_created.txt",
			MaxCycles:       5,
			NoProgressLimit: 2,
		}, nil)
		if err != nil {
			t.Fatalf("RunGoal: %v", err)
		}
		if st.Status != GoalBlocked || st.Cycle != 2 {
			t.Fatalf("expected GoalBlocked at cycle 2, got status=%s cycle=%d milestones=%v", st.Status, st.Cycle, st.Milestones)
		}
		if len(st.ChangedFiles) != 0 {
			t.Fatalf("expected no ChangedFiles for read-only codemode, got %v", st.ChangedFiles)
		}
	})

	t.Run("mutating codemode records nested write_file trace and ChangedFiles", func(t *testing.T) {
		ws := t.TempDir()
		rt, err := New(t.Context(), Options{
			Workspace:      ws,
			InMemoryStore:  true,
			ApprovalMode:   "yolo",
			DisableMCP:     true,
			CustomProvider: &mutatingCodemodeGoalProvider{},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		st, err := rt.RunGoal(t.Context(), GoalSpec{
			SessionID:     "sess-goal-cm-mut",
			Goal:          "Write ok to status.txt",
			VerifyCommand: "grep -qx ok status.txt",
			MaxCycles:     3,
		}, nil)
		if err != nil {
			t.Fatalf("RunGoal: %v", err)
		}
		if st.Status != GoalCompleted {
			t.Fatalf("expected GoalCompleted, got %s (%s)", st.Status, st.LastError)
		}
		if len(st.ChangedFiles) != 1 || st.ChangedFiles[0] != "status.txt" {
			t.Fatalf("ChangedFiles = %v, want [status.txt]", st.ChangedFiles)
		}
	})
}
