package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
)

// ErrApprovalRequired is returned when a user-initiated command needs an
// explicit confirmation from the TUI.
var ErrApprovalRequired = errors.New("command requires approval")

// RunBackgroundCommand starts a user-initiated background shell job after
// evaluating the same policy used for agent tool calls. approved bypasses only
// the ask decision; deny rules, dangerous commands, and plan mode still win.
func (r *Runtime) RunBackgroundCommand(ctx context.Context, sessionID, command string, approved bool) (string, error) {
	return r.StartTerminal(ctx, sessionID, command, approved, false)
}

func (r *Runtime) StartTerminal(ctx context.Context, sessionID, command string, approved, tty bool) (string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", errors.New("command is required")
	}
	args := map[string]any{"command": command, "background": true}
	if tty {
		args["tty"] = true
		args["timeout_sec"] = 3600
	}
	decision, reason := r.Policy.Evaluate(sessionID, "run_command", protocol.RiskExec, args)
	switch decision {
	case security.DecisionDeny:
		r.recordUserCommandAudit(ctx, sessionID, "deny", reason)
		return "", fmt.Errorf("blocked: %s", reason)
	case security.DecisionAsk:
		if !approved {
			return "", ErrApprovalRequired
		}
		r.recordUserCommandAudit(ctx, sessionID, "prompt_allow", reason)
	}
	tool, ok := r.Registry.Get("run_command")
	if !ok {
		return "", errors.New("run_command tool is not available")
	}
	execCtx := tools.WithScope(ctx, sessionID, nil)
	if r.Policy.SessionMode(sessionID) == "yolo" && !r.Config.Sandbox.NoNetwork {
		execCtx = tools.WithFullAccess(execCtx, true)
	}
	out, err := tool.Execute(execCtx, args)
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	r.recordUserCommandAudit(ctx, sessionID, outcome, command)
	return out, err
}

// RunUserShell executes a user-typed foreground `!command` escape after enforcing
// hard policy denies (plan mode, catastrophic commands, explicit deny rules)
// and recording an audit trail, without nagging the user with approval prompts.
func (r *Runtime) RunUserShell(ctx context.Context, sessionID, command string) (string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", errors.New("command is required")
	}
	args := map[string]any{"command": command}
	decision, reason := r.Policy.Evaluate(sessionID, "run_command", protocol.RiskExec, args)
	if decision == security.DecisionDeny {
		r.recordUserCommandAudit(ctx, sessionID, "deny", reason)
		return "", fmt.Errorf("blocked: %s", reason)
	}
	tool, ok := r.Registry.Get("run_command")
	if !ok {
		return "", errors.New("run_command tool is not available")
	}
	execCtx := tools.WithScope(ctx, sessionID, nil)
	if r.Policy.SessionMode(sessionID) == "yolo" && !r.Config.Sandbox.NoNetwork {
		execCtx = tools.WithFullAccess(execCtx, true)
	}
	out, err := tool.Execute(execCtx, args)
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	r.recordUserCommandAudit(ctx, sessionID, outcome, command)
	return out, err
}

// RunUserGitDiff executes git_diff for TUI `/diff` and `/review` through policy and audit.
func (r *Runtime) RunUserGitDiff(ctx context.Context, sessionID string, args map[string]any) (string, error) {
	decision, reason := r.Policy.Evaluate(sessionID, "git_diff", protocol.RiskRead, args)
	if decision == security.DecisionDeny {
		if r.Auditor != nil {
			r.Auditor.Observe(ctx, protocol.AuditEvent{
				Timestamp: time.Now().UTC(), SessionID: sessionID, Category: "tool",
				Action: "git_diff", Outcome: "deny", RiskLevel: protocol.RiskRead, Actor: "user",
				Details: map[string]any{"reason": reason},
			})
		}
		return "", fmt.Errorf("blocked: %s", reason)
	}
	tool, ok := r.Registry.Get("git_diff")
	if !ok {
		return "", errors.New("git_diff tool is not available")
	}
	out, err := tool.Execute(tools.WithScope(ctx, sessionID, nil), args)
	if r.Auditor != nil {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		r.Auditor.Observe(ctx, protocol.AuditEvent{
			Timestamp: time.Now().UTC(), SessionID: sessionID, Category: "tool",
			Action: "git_diff", Outcome: outcome, RiskLevel: protocol.RiskRead, Actor: "user",
		})
	}
	return out, err
}

func (r *Runtime) recordUserCommandAudit(ctx context.Context, sessionID, outcome, detail string) {
	if r.Auditor == nil {
		return
	}
	r.Auditor.Observe(ctx, protocol.AuditEvent{
		Timestamp: time.Now().UTC(),
		SessionID: sessionID,
		Category:  "tool",
		Action:    "run_command",
		Outcome:   outcome,
		RiskLevel: protocol.RiskExec,
		Actor:     "user",
		Target:    "background",
		Details:   map[string]any{"reason": detail},
	})
}
