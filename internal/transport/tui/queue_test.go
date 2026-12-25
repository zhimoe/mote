package tui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestInteractionQueue(t *testing.T) {
	m := &model{}
	replies := make(chan protocol.ApprovalDecision, 2)
	for _, id := range []string{"first", "second"} {
		m.Update(approvalPromptMsg{reply: replies, req: protocol.ApprovalRequest{ID: id}})
	}
	if m.pendingApproval.req.ID != "first" {
		t.Fatal("first approval lost")
	}
	m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	if m.pendingApproval == nil || m.pendingApproval.req.ID != "second" {
		t.Fatal("second approval lost")
	}
	m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	if len(replies) != 2 || !(<-replies).Approved || (<-replies).Approved || m.pendingApproval != nil {
		t.Fatal("incorrect decision order")
	}
	m.Update(eventMsg{Type: protocol.EventTextDelta, Payload: protocol.TextPayload("fixture")})
	if m.streamBuf.String() != "fixture" {
		t.Fatal("missing delta")
	}
}

func TestApprovalQueueBadgeAndAlwaysAllowDrainsSameOrigin(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	r1 := make(chan protocol.ApprovalDecision, 1)
	r2 := make(chan protocol.ApprovalDecision, 1)
	r3 := make(chan protocol.ApprovalDecision, 1)
	r4 := make(chan protocol.ApprovalDecision, 1)

	prompts := []approvalPromptMsg{
		{
			reply: r1,
			req: protocol.ApprovalRequest{
				ID:         "hn-1",
				ToolName:   "web_fetch",
				RiskLevel:  "read",
				Summary:    "Allow web_fetch (read)?",
				Provenance: protocol.PermissionProvenance{Stage: "taint_reapproval"},
				Args:       map[string]any{"url": "https://hacker-news.firebaseio.com/v0/item/1.json"},
			},
		},
		{
			reply: r2,
			req: protocol.ApprovalRequest{
				ID:         "hn-2",
				ToolName:   "web_fetch",
				RiskLevel:  "read",
				Summary:    "Allow web_fetch (read)?",
				Provenance: protocol.PermissionProvenance{Stage: "taint_reapproval"},
				Args:       map[string]any{"url": "https://hacker-news.firebaseio.com/v0/item/2.json"},
			},
		},
		{
			reply: r3,
			req: protocol.ApprovalRequest{
				ID:         "other-1",
				ToolName:   "web_fetch",
				RiskLevel:  "read",
				Summary:    "Allow web_fetch (read)?",
				Provenance: protocol.PermissionProvenance{Stage: "taint_reapproval"},
				Args:       map[string]any{"url": "https://other.example.com/page"},
			},
		},
		{
			reply: r4,
			req: protocol.ApprovalRequest{
				ID:         "sens-1",
				ToolName:   "write_file",
				RiskLevel:  "write",
				Summary:    "Allow write_file (write)?",
				Provenance: protocol.PermissionProvenance{Stage: "sensitive_path"},
				Args:       map[string]any{"path": ".env"},
			},
		},
	}
	for _, p := range prompts {
		m.Update(p)
	}

	plain := xansi.Strip(m.View().Content)
	for _, want := range []string{"[1/4 · +3 queued]", "Approval required (1/4)", "[a] Always (this origin)"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("modal missing %q:\n%s", want, plain)
		}
	}

	// Pressing 'a' approves hn-1, records the origin session grant, and drains hn-2 automatically,
	// while leaving other-1 (different origin) and sens-1 (sensitive_path) intact.
	m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if len(r1) != 1 || !(<-r1).AlwaysAllow {
		t.Fatal("expected hn-1 to be approved with AlwaysAllow")
	}
	if len(r2) != 1 || !(<-r2).AlwaysAllow {
		t.Fatal("expected queued same-origin hn-2 to be auto-approved")
	}
	if len(r3) != 0 || len(r4) != 0 {
		t.Fatalf("unexpected auto-approval: r3=%d r4=%d", len(r3), len(r4))
	}
	if m.pendingApproval == nil || m.pendingApproval.req.ID != "other-1" {
		t.Fatalf("pendingApproval = %+v, want other-1", m.pendingApproval)
	}
	afterPlain := xansi.Strip(m.View().Content)
	if !strings.Contains(afterPlain, "[1/2 · +1 queued]") {
		t.Fatalf("expected updated queue badge [1/2 · +1 queued]:\n%s", afterPlain)
	}

	// Deny other-1, then verify pressing 'a' on sensitive_path does not drain another sensitive_path.
	m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	r5 := make(chan protocol.ApprovalDecision, 1)
	m.Update(approvalPromptMsg{
		reply: r5,
		req: protocol.ApprovalRequest{
			ID:         "sens-2",
			ToolName:   "write_file",
			RiskLevel:  "write",
			Provenance: protocol.PermissionProvenance{Stage: "sensitive_path"},
			Args:       map[string]any{"path": ".env"},
		},
	})
	m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if len(r4) != 1 || len(r5) != 0 || m.pendingApproval == nil || m.pendingApproval.req.ID != "sens-2" {
		t.Fatalf("sensitive_path must never auto-drain queued sensitive_path: r4=%d r5=%d pending=%+v", len(r4), len(r5), m.pendingApproval)
	}
}

type gatedQueueProvider struct {
	mu      sync.Mutex
	calls   int
	started chan int
	release chan struct{}
	replies []string
}

func (p *gatedQueueProvider) Name() string { return "gated-queue" }

func (p *gatedQueueProvider) Stream(ctx context.Context, _ llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	reply := "done"
	if call-1 < len(p.replies) {
		reply = p.replies[call-1]
	}
	p.mu.Unlock()
	select {
	case p.started <- call:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	if onDelta != nil {
		onDelta(llm.Delta{Text: reply})
	}
	return llm.Response{Text: reply, StopReason: "end_turn"}, nil
}

func drainTurnEvents(t *testing.T, m *model) turnDoneMsg {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-m.evCh:
			m.Update(msg)
			if done, ok := msg.(turnDoneMsg); ok {
				return done
			}
		case <-timer.C:
			t.Fatal("timeout draining turn events")
		}
	}
}

func TestQueuedMessagesDockLayoutSteerAndMultilineHistory(t *testing.T) {
	provider := &gatedQueueProvider{
		started: make(chan int, 4),
		release: make(chan struct{}, 4),
		replies: []string{"first reply", "steer reply", "followup reply"},
	}
	m, rt, _ := newPromptTestModel(t, provider)

	// Start first turn and verify startup banner hides immediately.
	m.input.SetValue("initial question")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case call := <-provider.started:
		if call != 1 {
			t.Fatalf("first call = %d, want 1", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first turn did not start")
	}

	// Queue a pasted multiline steer via Enter while busy, and a multiline follow-up via Tab.
	m.Update(tea.PasteMsg{Content: "steer line one\r\nsteer line two"})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.toast != "" {
		t.Fatalf("expected no green toast for queued steer, got %q", m.toast)
	}
	m.Update(tea.PasteMsg{Content: "follow line one\r\nfollow line two\r\nfollow line three"})
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if m.toast != "" {
		t.Fatalf("expected no green toast for queued follow-up, got %q", m.toast)
	}

	// Verify queued strip renders below Thinking and above the input box, one line per message.
	lines := assertFrameWidth(t, m)
	thinkingRow, steerRow, followRow, inputRuleRow := -1, -1, -1, -1
	for i, raw := range lines {
		plain := xansi.Strip(raw)
		switch {
		case strings.Contains(plain, "Thinking"):
			thinkingRow = i
		case strings.Contains(plain, "▸ steer line one (+1 line)"):
			steerRow = i
		case strings.Contains(plain, "▸ follow line one (+2 lines)"):
			followRow = i
		case inputRuleRow == -1 && strings.TrimSpace(plain) == strings.Repeat("─", m.contentWidth()):
			inputRuleRow = i
		}
	}
	if thinkingRow < 0 || steerRow < 0 || followRow < 0 || inputRuleRow < 0 {
		t.Fatalf("missing dock rows (thinking=%d steer=%d follow=%d rule=%d):\n%s",
			thinkingRow, steerRow, followRow, inputRuleRow, xansi.Strip(strings.Join(lines, "\n")))
	}
	if !(thinkingRow < steerRow && steerRow < followRow && followRow < inputRuleRow) {
		t.Fatalf("wrong vertical order (thinking=%d steer=%d follow=%d rule=%d)",
			thinkingRow, steerRow, followRow, inputRuleRow)
	}
	if strings.Contains(xansi.Strip(strings.Join(lines, "\n")), "◆ mote") {
		t.Fatal("startup banner should remain hidden during active conversation")
	}

	// Release step 1; engine must continue into step 2 for the pending steer even without tool calls.
	provider.release <- struct{}{}
	select {
	case call := <-provider.started:
		if call != 2 {
			t.Fatalf("steer call = %d, want 2", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending steer did not trigger step 2")
	}
	// Release step 2 (steer reply) and drain turn 1 (which automatically promotes the follow-up turn).
	provider.release <- struct{}{}
	done1 := drainTurnEvents(t, m)
	if done1.err != nil {
		t.Fatalf("turn 1 failed: %v", done1.err)
	}

	// Release follow-up turn and drain turn 2.
	select {
	case call := <-provider.started:
		if call != 3 {
			t.Fatalf("follow-up call = %d, want 3", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up turn did not start")
	}
	provider.release <- struct{}{}
	done2 := drainTurnEvents(t, m)
	if done2.err != nil {
		t.Fatalf("turn 2 failed: %v", done2.err)
	}

	if len(m.queuedItems) != 0 {
		t.Fatalf("expected empty queued items after delivery, got %+v", m.queuedItems)
	}

	// Live transcript must contain both sent queued messages with full multiline expansion.
	transcript := xansi.Strip(m.vp.GetContent())
	for _, want := range []string{
		"❯ initial question",
		"first reply",
		"❯ steer line one",
		"  steer line two",
		"steer reply",
		"❯ follow line one",
		"  follow line two",
		"  follow line three",
		"followup reply",
	} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("live transcript missing %q:\n%s", want, transcript)
		}
	}

	// Reloading persisted history must also expand both multiline steer and follow-up messages.
	sess, msgs, err := rt.LoadSession(t.Context(), m.sessionID)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	m.applySession(sess, msgs)
	reloaded := xansi.Strip(m.vp.GetContent())
	for _, want := range []string{
		"❯ steer line one",
		"  steer line two",
		"❯ follow line one",
		"  follow line two",
		"  follow line three",
	} {
		if !strings.Contains(reloaded, want) {
			t.Fatalf("reloaded history missing %q:\n%s", want, reloaded)
		}
	}
	if strings.Contains(reloaded, "[User Steer]") || strings.Contains(reloaded, "Steer:") {
		t.Fatalf("reloaded steer should render as clean expanded user message:\n%s", reloaded)
	}
	if strings.Contains(reloaded, "◆ mote") {
		t.Fatalf("reloaded non-empty session should not show startup banner:\n%s", reloaded)
	}
}
