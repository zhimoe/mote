package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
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
