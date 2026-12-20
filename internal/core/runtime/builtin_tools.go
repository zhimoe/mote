package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/tools/browser"
	"github.com/zhimoe/mote/internal/tools/codemode"
	"github.com/zhimoe/mote/internal/tools/coding"
	"github.com/zhimoe/mote/internal/tools/web"
	"github.com/zhimoe/mote/internal/workspace"
)

func (r *Runtime) registerBuiltinTools() {
	codingOpts := coding.Options{Sandbox: r.Sandbox,
		Workspace: r.Config.Workspace,
		Journal: func(ctx context.Context, changes []workspace.Change, apply func() error) error {
			return r.Engine.Journal(ctx, sessionIDFromCtx(ctx), changes, apply)
		},
		OnPlanUpdate: func(ctx context.Context, items []protocol.PlanItem) {
			if state := engine.CurrentTurn(ctx); state != nil {
				state.Send(protocol.EventPlanUpdated, map[string]any{"items": items})
			}
		},
	}

	coding.RegisterFilesystem(r.Registry, codingOpts)
	if r.filesEnabled {
		r.registerArtifactTool()
	}
	coding.RegisterSearch(r.Registry, r.Config.Workspace)
	coding.RegisterShell(r.Registry, r.Config.Workspace, r.Sandbox, r.Shells)
	coding.RegisterGitAndPlan(r.Registry, codingOpts)
	web.Register(r.Registry, r.Config.Web, r.Config.Permissions.AllowPrivateNet)
	browserHooks := browser.Hooks{
		DataDir: r.Config.DataDir,
		Handoff: func(ctx context.Context, message string) (string, error) {
			tc := turnContextFrom(ctx)
			if tc.askHook == nil {
				return "", errors.New("browser handoff unavailable in non-interactive mode")
			}
			req := protocol.AskRequest{
				ID:        uuid.New().String(),
				SessionID: tc.sessionID,
				Question:  message,
				Options:   []string{"已完成，继续执行", "取消操作"},
				Questions: []protocol.AskQuestion{{
					ID:         "handoff",
					Header:     "浏览器人工接管",
					Question:   message,
					Options:    []protocol.AskOption{{Label: "已完成，继续执行", Description: "我已在 Chrome 窗口完成登录、扫码或验证"}, {Label: "取消操作", Description: "停止当前浏览器任务"}},
					AllowOther: true,
				}},
			}
			resp, err := tc.askHook.Ask(ctx, req)
			if err != nil {
				return "", err
			}
			answer := formatAskToolResponse(resp, false)
			if resp.Cancelled || strings.Contains(answer, "取消") {
				return "User cancelled browser handoff.", nil
			}
			return "User completed manual browser step (" + answer + "). Continue by taking a fresh snapshot.", nil
		},
		Confirm: func(ctx context.Context, summary, reason string) (bool, error) {
			tc := turnContextFrom(ctx)
			if tc.approvalHook == nil {
				return false, errors.New("browser action confirmation unavailable in non-interactive mode")
			}
			turnID := ""
			if state := engine.CurrentTurn(ctx); state != nil {
				turnID = state.ID
			}
			dec, err := tc.approvalHook.RequestApproval(ctx, protocol.ApprovalRequest{
				ID:        uuid.New().String(),
				SessionID: tc.sessionID,
				TurnID:    turnID,
				ToolName:  "browser",
				RiskLevel: string(protocol.RiskExec),
				Summary:   summary,
				Reason:    reason,
			})
			if err != nil {
				return false, err
			}
			return dec.Approved, nil
		},
	}
	if r.filesEnabled {
		browserHooks.Publish = func(ctx context.Context, path string) (string, error) {
			a, err := r.publishWorkspaceArtifact(ctx, sessionIDFromCtx(ctx), path)
			if err != nil {
				return "", err
			}
			return "Published artifact " + a.ID, nil
		}
	}
	r.Browsers = browser.RegisterWithHooks(r.Registry, r.Config.Web, r.Config.Workspace, r.Config.Permissions.AllowPrivateNet, sessionIDFromCtx, r.Sandbox, browserHooks)
	r.skillTools = r.Skills.Tools()
	if err := r.Registry.ReplaceExtensions(nil, r.skillTools, len(r.Skills.List()) == 0); err != nil {
		panic(err)
	}
	r.Registry.MustRegister(tools.NewToolSearchTool(r.Registry))

	// Register MoeJS codemode tool routed through Engine.ExecuteToolGate.
	codemode.Register(r.Registry, func(ctx context.Context, toolName string, args map[string]any) (string, error) {
		tc := turnContextFrom(ctx)
		state := engine.CurrentTurn(ctx)
		if state == nil || state.Exhausted() {
			return "", fmt.Errorf("no active turn with available budget")
		}
		res, _ := r.Engine.ExecuteToolGate(ctx, tc.sessionID, state.ID, protocol.ToolCall{
			ID:        "codemode-" + uuid.New().String(),
			Name:      toolName,
			Arguments: args,
		}, tc.readOnly, tc.approvalHook, state.Send)
		if res.IsError {
			return "", fmt.Errorf("%s", res.Content)
		}
		return security.StripUntrustedFrame(res.Content), nil
	}, r.Config.Plugins.MemoryLimitMB)

	r.Registry.MustRegister(&tools.FuncTool{
		ToolName:      "ask_question",
		PromptSnippet: "Ask the user a clarifying question", PromptGuidelines: []string{"Use ask_question only when blocked by ambiguity; otherwise proceed with reasonable assumptions."},
		ToolDesc: "Ask the user one or more clarifying questions (single/multi-choice or custom text) and wait for their answer.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"question":    map[string]any{"type": "string", "description": "Question to ask the user"},
				"options":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional choices"},
				"multiple":    map[string]any{"type": "boolean", "description": "Allow selecting multiple options"},
				"allow_other": map[string]any{"type": "boolean", "description": "Allow custom free-text answer (default true)"},
				"questions": map[string]any{
					"type":        "array",
					"description": "Optional list of structured questions to ask in one form",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":          map[string]any{"type": "string"},
							"header":      map[string]any{"type": "string"},
							"question":    map[string]any{"type": "string"},
							"multiple":    map[string]any{"type": "boolean"},
							"allow_other": map[string]any{"type": "boolean"},
							"options": map[string]any{
								"type": "array",
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"label":       map[string]any{"type": "string"},
										"description": map[string]any{"type": "string"},
									},
								},
							},
						},
						"required": []string{"question"},
					},
				},
			},
		},
		Risk:     protocol.RiskRead,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			req, structured, err := parseAskToolArgs(args)
			if err != nil {
				return "", err
			}
			tc := turnContextFrom(ctx)
			if tc.askHook == nil {
				return "", fmt.Errorf("ask_question unavailable in non-interactive mode")
			}
			req.ID = uuid.New().String()
			req.SessionID = tc.sessionID
			resp, err := tc.askHook.Ask(ctx, req)
			if err != nil {
				return "", err
			}
			return formatAskToolResponse(resp, structured), nil
		},
	})

	r.registerAgentTools()
	r.Registry.MustRegister(&tools.FuncTool{
		ToolName:      "spawn_agent",
		PromptSnippet: "Delegate a focused independent subtask to a subagent", PromptGuidelines: []string{"Use spawn_agent for well-scoped parallel work; do not spawn for trivial tasks."},
		ToolDesc: "Delegate a focused, independent subtask to a subagent profile (e.g., general, explore, reviewer). Synchronous by default; set background=true to return an agent ID immediately and use wait_agent for results or questions. In one-shot mode use synchronous delegation.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"profile":    map[string]any{"type": "string", "description": "Subagent profile name (default: general)"},
				"isolation":  map[string]any{"type": "string", "enum": []string{"worktree"}, "description": "Start a detached Git HEAD worktree. Automatic for writable background tasks in Git. Review with agent_changes. Parent must merge explicitly."},
				"task":       map[string]any{"type": "string", "description": "Clear task prompt for the subagent"},
				"background": map[string]any{"type": "boolean", "description": "Run without blocking the parent turn. Use ask_parent for clarification. No interactive approvals."},
			},
			"required": []string{"task"},
		},
		Risk:     protocol.RiskRead,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			profName, _ := args["profile"].(string)
			taskPrompt, _ := args["task"].(string)
			background, _ := args["background"].(bool)
			if strings.TrimSpace(taskPrompt) == "" {
				return "", fmt.Errorf("task is required")
			}
			parentTC := turnContextFrom(ctx)
			if background && parentTC.noBackground {
				return "", errors.New("background agents are unavailable in one-shot mode; retry with background=false")
			}
			nextDepth := parentTC.depth + 1
			maxDepth := r.Config.Agent.MaxSubagentDepth
			if nextDepth > maxDepth {
				return "", fmt.Errorf("subagent max depth (%d) exceeded", maxDepth)
			}

			r.mu.RLock()
			prof, ok := r.Subagents[cmp.Or(profName, "general")]
			r.mu.RUnlock()
			if !ok || prof.MaxTurns < 0 {
				return "", fmt.Errorf("unknown or invalid subagent profile %q", profName)
			}
			parent := engine.CurrentTurn(ctx)
			if parent == nil || parent.Exhausted() {
				return "", fmt.Errorf("no active turn with available budget")
			}
			release, ok := parent.Budget().TrySubagent()
			if !ok {
				return "", fmt.Errorf("parallel subagent limit reached")
			}
			detached := false
			defer func() {
				if !detached {
					release()
				}
			}()
			allowed := intersectTools(parentTC.allowed, prof.AllowedTools)
			childReadOnly := parentTC.readOnly || prof.ReadOnly
			isolation, _ := args["isolation"].(string)
			if isolation != "" && isolation != "worktree" {
				return "", errors.New("unknown agent isolation")
			}
			var tree *agentTree
			if !childReadOnly && !config.IsReadOnlyMode(parent.Mode) && (background || isolation == "worktree") {
				if _, err := os.Lstat(filepath.Join(r.Config.Workspace, ".git")); err == nil || isolation == "worktree" {
					tree, err = r.newAgentTree(ctx)
					if err != nil {
						return "", err
					}
				} else {
					childReadOnly = true
				}
			} else if isolation != "" {
				return "", errors.New("worktree requires a writable agent")
			}
			childID := "sub-" + uuid.New().String()
			input := engine.TurnInput{
				SessionID:    childID,
				Prompt:       taskPrompt,
				SystemExtra:  prof.SystemPrompt,
				ApprovalHook: parentTC.approvalHook,
				AskHook:      parentTC.askHook,
				ReadOnly:     childReadOnly,
				MaxTurns:     cmp.Or(prof.MaxTurns, 15), Model: prof.Model, AllowedTools: allowed,
				Depth: nextDepth,
			}
			childTurn := turnContext{
				sessionID: childID, allowed: allowed,
				approvalHook: parentTC.approvalHook,
				askHook:      parentTC.askHook,
				noBackground: parentTC.noBackground,
				readOnly:     childReadOnly,
				depth:        nextDepth,
			}

			if tree != nil {
				tree.bind(&input)
			}
			if err := r.prepareAgent(ctx, parent, parentTC.sessionID, prof.Name, input, background, release, tree); err != nil {
				if tree != nil {
					err = errors.Join(err, tree.remove())
				}
				return "", err
			}
			if background {
				detached = true
				r.Registry.Activate(ctx, "list_agents", "wait_agent", "answer_agent", "send_agent", "cancel_agent")
				suffix := ""
				if tree != nil {
					suffix = " in detached worktree; review with agent_changes before merging"
				} else if childReadOnly {
					suffix = " (read-only)"
				}
				return fmt.Sprintf("Started background subagent %s (%s)%s", childID, prof.Name, suffix), nil
			}

			var finalBuf strings.Builder
			childCtx := withTurnContext(ctx, childTurn)
			child, err := r.Engine.RunTurn(childCtx, input, func(ev protocol.Event) {
				switch ev.Type {
				case protocol.EventToolCallStart, protocol.EventToolOutputDelta, protocol.EventToolCallResult, protocol.EventError, protocol.EventUsage, protocol.EventPlanUpdated, protocol.EventNotice:
					ev.Payload["subagent_id"] = childID
					ev.Payload["depth"] = nextDepth
					ev.Payload["subagent_turn_id"] = ev.TurnID
					parent.Send(ev.Type, ev.Payload)
				}
				if ev.Type == protocol.EventTextDelta {
					if s, ok := ev.Payload["text"].(string); ok {
						finalBuf.WriteString(s)
					}
				}
			})
			parent.Account(child.Usage)
			if err != nil {
				return "", err
			}
			switch child.StopReason {
			case "end_turn", "stop", "stop_sequence":
			default:
				return "", fmt.Errorf("subagent %s stopped: %s", childID, child.StopReason)
			}
			return fmt.Sprintf("[Subagent %s (%s)]\n%s", prof.Name, childID, strings.TrimSpace(finalBuf.String())), nil
		},
	})

	// Defer specialized and low-frequency tools so default turns keep a lean
	// tool schema. They remain callable via tool_search or context-aware activation.
	r.Registry.Defer(
		"apply_patch", "read_image", "bash_output", "kill_shell", "write_stdin",
		"git_log", "git_commit", "update_plan",
		"web_fetch", "web_search", "browser", "codemode",
		"ask_question", "spawn_agent",
		"agent_changes", "merge_agent", "list_agents", "wait_agent", "ask_parent", "answer_agent", "send_agent", "cancel_agent",
	)
}
