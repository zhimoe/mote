package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/instructions"
	"github.com/zhimoe/mote/internal/memory"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/tools/browser"
	"github.com/zhimoe/mote/internal/tools/codemode"
	"github.com/zhimoe/mote/internal/tools/coding"
	"github.com/zhimoe/mote/internal/tools/web"
	"github.com/zhimoe/mote/internal/workspace"
)

const defaultSubagentMaxTurns = 100

func (r *Runtime) registerBuiltinTools() {
	codingOpts := coding.Options{
		Sandbox:      r.Sandbox,
		Workspace:    r.Config.Workspace,
		SpillDir:     tools.ToolOutputDir(r.Config.DataDir),
		MaxReadBytes: min(60000, max(4096, cmp.Or(r.Config.Agent.MaxToolOutputBytes, 65536)-2048)),
		Journal: func(ctx context.Context, changes []workspace.Change, apply func() error) error {
			return r.engine.Journal(ctx, sessionIDFromCtx(ctx), changes, apply)
		},
		OnPlanUpdate: func(ctx context.Context, items []protocol.PlanItem) {
			if state := engine.CurrentTurn(ctx); state != nil {
				state.Send(protocol.EventPlanUpdated, map[string]any{"items": items})
			}
		},
	}

	canReadWorkspaceFile := func(ctx context.Context, path string) bool {
		if !tools.Allowed(ctx, "read_file") {
			return false
		}
		if tools.FullAccess(ctx) {
			dec, _ := r.Policy.EvaluateMode("yolo", sessionIDFromCtx(ctx), "read_file", protocol.RiskRead, map[string]any{"path": path}, false)
			return dec == security.DecisionAllow
		}
		dec, _ := r.Policy.Evaluate(sessionIDFromCtx(ctx), "read_file", protocol.RiskRead, map[string]any{"path": path})
		return dec == security.DecisionAllow && !security.IsSensitiveWorkspacePath(r.Config.Workspace, path)
	}
	codingOpts.AllowRead = canReadWorkspaceFile
	codingOpts.AllowExternalRead = func(ctx context.Context, absPath string) bool {
		if !tools.Allowed(ctx, "read_file") {
			return false
		}
		if isProtectedExternalPath(r.Config.Workspace, r.Config.DataDir, absPath) {
			return false
		}
		dec, _ := r.Policy.Evaluate(sessionIDFromCtx(ctx), "read_file", protocol.RiskRead, map[string]any{"path": absPath})
		return dec == security.DecisionAllow
	}
	codingOpts.AllowExternalWrite = func(ctx context.Context, absPath string) bool {
		if tools.IsReadOnly(ctx) {
			return false
		}
		if isProtectedExternalPath(r.Config.Workspace, r.Config.DataDir, absPath) {
			return false
		}
		return security.IsSystemTempPath(r.Config.Workspace, absPath)
	}
	coding.RegisterFilesystem(r.Registry, codingOpts)
	if r.Trusted {
		r.engine.ScopedInstructions = func(path string) string {
			rel, err := workspace.Relative(cmp.Or(r.logicalWorkspace, r.Config.Workspace), path)
			if err != nil {
				rel = path
			}
			return instructions.Scoped(r.Config.Workspace, rel)
		}
		if r.Config.Agent.LSP {
			cfg := r.Config.Sandbox
			cfg.Mode = "read-only"
			cfg.WriteRoots = nil
			lspSB := sandbox.New(r.Config.Workspace, cfg)
			if lspSB.Detect().Available {
				cfg.NoNetwork = true
				lspSB = sandbox.New(r.Config.Workspace, cfg)
			}
			r.engine.Diagnostics, r.lspPool = coding.RegisterLSPPool(r.Registry, r.Config.Workspace, lspSB, canReadWorkspaceFile)
		}
	}
	if r.filesEnabled {
		r.registerArtifactTool()
	}
	coding.RegisterSearchWithOptions(r.Registry, codingOpts)
	coding.RegisterSymbols(r.Registry, r.Config.Workspace, canReadWorkspaceFile)
	r.registerProjectCheck()
	coding.RegisterShell(r.Registry, cmp.Or(r.logicalWorkspace, r.Config.Workspace), r.Sandbox, r.Shells)
	coding.RegisterGitAndPlan(r.Registry, codingOpts)
	web.Register(r.Registry, r.Config.Web, r.Config.Permissions.AllowPrivateNet)
	browserHooks := browser.Hooks{
		Policy: func(ctx context.Context, args map[string]any) (security.Decision, string) {
			return r.Policy.Evaluate(sessionIDFromCtx(ctx), "browser", protocol.RiskExec, args)
		},
		DataDir: r.Config.DataDir,
		Handoff: func(ctx context.Context, message string) (string, error) {
			tc := turnContextFrom(ctx)
			if tc.askHook == nil || tc.background != nil {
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
	memory.RegisterForWorkspace(r.Registry, r.Config.Workspace)
	r.registerSearchSessionsTool()
	r.skillTools = r.Skills.Tools()
	if err := r.Registry.ReplaceExtensions(nil, r.skillTools, len(r.Skills.List()) == 0); err != nil {
		panic(err)
	}
	r.Registry.MustRegister(tools.NewToolSearchTool(r.Registry))

	// Register MoeJS codemode tool routed through Engine.ExecuteToolGate.
	codemode.RegisterWithTaint(r.Registry, func(ctx context.Context, toolName string, args map[string]any) (string, bool, error) {
		tc := turnContextFrom(ctx)
		state := engine.CurrentTurn(ctx)
		if state == nil || state.Exhausted() {
			return "", false, fmt.Errorf("no active turn with available budget")
		}
		res, tr := r.engine.ExecuteToolGate(ctx, tc.sessionID, state.ID, protocol.ToolCall{
			ID:        "codemode-" + uuid.New().String(),
			Name:      toolName,
			Arguments: args,
		}, tc.readOnly, tc.approvalHook, state.Send)
		state.RecordNestedTool(tr)
		if res.IsError {
			return "", res.Tainted, fmt.Errorf("%s", res.Content)
		}
		return security.StripUntrustedFrame(res.Content), res.Tainted, nil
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
		AvailableCtxFn: func(ctx context.Context) (bool, string) {
			tc := turnContextFrom(ctx)
			if tc.askHook != nil {
				return true, ""
			}
			if avail, set := tools.HasInteractiveAsk(ctx); set {
				if avail {
					return true, ""
				}
				return false, "ask_question requires an interactive session"
			}
			if tc.sessionID != "" {
				return false, "ask_question requires an interactive session"
			}
			return true, ""
		},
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
		ToolDesc: "Delegate a focused, independent subtask to a subagent profile (e.g., general, explore, reviewer). Synchronous by default; multiple read-only (explore/reviewer) calls in the same turn run in parallel automatically without background=true. Set background=true in interactive mode to return an agent ID immediately and use wait_agent for results.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"profile":    map[string]any{"type": "string", "description": "Subagent profile name (default: general)"},
				"model":      map[string]any{"type": "string", "description": "Optional model or provider/model override for this subagent"},
				"isolation":  map[string]any{"type": "string", "enum": []string{"worktree"}, "description": "Start a detached Git HEAD worktree. Automatic for writable background tasks in Git. Review with agent_changes. Parent must merge explicitly."},
				"task":       map[string]any{"type": "string", "description": "Clear task prompt for the subagent"},
				"background": map[string]any{"type": "boolean", "description": "Run without blocking the parent turn. Completion pushes a <background-notification> automatically; use wait_agent for full results."},
			},
			"required": []string{"task"},
		},
		Risk:     protocol.RiskRead,
		Parallel: false,
		ParallelFn: func(args map[string]any) bool {
			profName, _ := args["profile"].(string)
			if prof, ok := r.SubagentProfile(profName); ok && prof.ReadOnly {
				return true
			}
			// Writable background spawns already return immediately; serialize
			// them so parallel-agent slot allocation remains deterministic.
			if bg, _ := args["background"].(bool); bg {
				return false
			}
			if iso, _ := args["isolation"].(string); strings.EqualFold(strings.TrimSpace(iso), "worktree") {
				return true
			}
			return false
		},
		OutputFn: func(ctx context.Context, args map[string]any) (tools.Output, error) {
			profName, _ := args["profile"].(string)
			modelOverride, _ := args["model"].(string)
			taskPrompt, _ := args["task"].(string)
			background, _ := args["background"].(bool)
			if strings.TrimSpace(taskPrompt) == "" {
				return tools.Output{}, fmt.Errorf("task is required")
			}
			parentTC := turnContextFrom(ctx)
			if background && parentTC.noBackground {
				// Gracefully run synchronously in one-shot mode (read-only
				// profiles still execute concurrently in the same tool batch)
				// instead of hard-failing and tripping semantic loop guards.
				background = false
			}
			nextDepth := parentTC.depth + 1
			maxDepth := r.Config.Agent.MaxSubagentDepth
			if nextDepth > maxDepth {
				return tools.Output{}, fmt.Errorf("subagent max depth (%d) exceeded", maxDepth)
			}

			r.mu.RLock()
			prof, ok := r.Subagents[cmp.Or(profName, "general")]
			r.mu.RUnlock()
			if !ok || prof.MaxTurns < 0 {
				return tools.Output{}, fmt.Errorf("unknown or invalid subagent profile %q", profName)
			}
			parent := engine.CurrentTurn(ctx)
			if parent == nil || parent.Exhausted() {
				return tools.Output{}, fmt.Errorf("no active turn with available budget")
			}
			release, ok := parent.Budget().TrySubagent()
			if !ok {
				return tools.Output{}, fmt.Errorf("parallel subagent limit reached")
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
				return tools.Output{}, errors.New("unknown agent isolation")
			}
			var tree *agentTree
			if !childReadOnly && !config.IsReadOnlyMode(parent.Mode) && (background || isolation == "worktree") {
				if _, err := os.Lstat(filepath.Join(r.Config.Workspace, ".git")); err == nil || isolation == "worktree" {
					tree, err = r.newAgentTree(ctx)
					if err != nil {
						return tools.Output{}, err
					}
				} else {
					childReadOnly = true
				}
			} else if isolation != "" {
				return tools.Output{}, errors.New("worktree requires a writable agent")
			}
			if childReadOnly {
				allowed = intersectTools(allowed, r.Registry.ReadOnlyNames())
			}
			childID := "sub-" + uuid.New().String()
			subModel := cmp.Or(strings.TrimSpace(modelOverride), prof.Model)
			input := engine.TurnInput{
				SessionID:    childID,
				Prompt:       taskPrompt,
				SystemExtra:  prof.SystemPrompt,
				ApprovalHook: parentTC.approvalHook,
				AskHook:      parentTC.askHook,
				ReadOnly:     childReadOnly,
				MaxTurns:     cmp.Or(prof.MaxTurns, defaultSubagentMaxTurns), Model: subModel, AllowedTools: allowed,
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
			if err := r.prepareAgent(ctx, parent, parentTC.sessionID, prof, &input, background, release, tree); err != nil {
				if tree != nil {
					err = errors.Join(err, tree.remove())
				}
				return tools.Output{}, err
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
				return tools.Output{Text: fmt.Sprintf("Started background subagent %s (%s)%s", childID, prof.Name, suffix)}, nil
			}

			var finalBuf strings.Builder
			childCtx := withTurnContext(ctx, childTurn)
			child, err := r.engine.RunTurn(childCtx, input, func(ev protocol.Event) {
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
			if tree != nil {
				r.persistAgentWorktreeSnapshot(childID, tree, false)
			}
			if err != nil {
				return tools.Output{}, err
			}
			switch child.StopReason {
			case "end_turn", "stop", "stop_sequence":
			default:
				return tools.Output{}, fmt.Errorf("subagent %s stopped: %s", childID, child.StopReason)
			}
			return tools.Output{
				Text:    fmt.Sprintf("[Subagent %s (%s)]\n%s", prof.Name, childID, strings.TrimSpace(finalBuf.String())),
				Tainted: child.Tainted,
			}, nil
		},
	})

	// Defer specialized and low-frequency tools so default turns keep a lean
	// tool schema. They remain callable via tool_search or context-aware activation.
	r.Registry.Defer("lsp", "repo_map", "project_check",
		"delete_file", "move_file", "apply_patch", "read_image", "bash_output", "kill_shell", "write_stdin",
		"git_status", "git_diff", "git_log", "git_commit", "update_plan",
		"browser", "codemode",
		"ask_question", "memory", "search_sessions", "spawn_agent",
		"agent_changes", "merge_agent", "list_agents", "wait_agent", "ask_parent", "answer_agent", "send_agent", "cancel_agent",
	)
}

func (r *Runtime) registerSearchSessionsTool() {
	r.Registry.MustRegister(&tools.FuncTool{
		ToolName:      "search_sessions",
		PromptSnippet: "Search past chat sessions in this workspace by keyword or read a concise summary of a specific past session",
		PromptGuidelines: []string{
			"When the user refers to prior work from an earlier session (e.g. 'last week's report', 'the error we fixed earlier', 'yesterday's draft'), call search_sessions to retrieve relevant past session snippets instead of guessing.",
		},
		ToolDesc: "Read-only search over past sessions in the current workspace. Pass query to search messages and titles (or omit query to list recent sessions), or pass session_id to read a concise user/assistant transcript summary of that session.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "Search keywords (matches message content and session titles). Omit to list recent sessions.",
				},
				"session_id": map[string]any{
					"type":        "string",
					"description": "Optional past session ID to inspect a concise transcript summary",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     10,
					"description": "Maximum sessions or snippets to return (default 5)",
				},
			},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			if r.Store == nil {
				return "Session history store is unavailable.", nil
			}
			currentSID := sessionIDFromCtx(ctx)
			targetSID, _ := args["session_id"].(string)
			targetSID = strings.TrimSpace(targetSID)
			query, _ := args["query"].(string)
			query = strings.TrimSpace(query)
			limit := 5
			switch v := args["limit"].(type) {
			case int:
				limit = v
			case float64:
				limit = int(v)
			}
			limit = min(max(limit, 1), 10)

			sessions, err := r.Store.ListSessions(ctx, 100)
			if err != nil {
				return "", err
			}
			byID := make(map[string]protocol.Session, len(sessions))
			topLevel := make([]protocol.Session, 0, len(sessions))
			for _, s := range sessions {
				if strings.TrimSpace(s.AgentProfile) != "" || s.ID == currentSID {
					continue
				}
				byID[s.ID] = s
				topLevel = append(topLevel, s)
			}

			if targetSID != "" {
				sess, ok := byID[targetSID]
				if !ok {
					return fmt.Sprintf("Past session %q not found in this workspace.", targetSID), nil
				}
				msgs, err := r.Store.ListBranch(ctx, sess.ID, "")
				if err != nil {
					return "", err
				}
				var b strings.Builder
				fmt.Fprintf(&b, "Session %s | %s | updated %s\n", sess.ID, cmp.Or(strings.TrimSpace(sess.Title), "(untitled)"), sess.UpdatedAt.Format(time.DateTime))
				const maxBudget = 4000
				written := 0
				for _, m := range msgs {
					if m.Role != protocol.RoleUser && m.Role != protocol.RoleAssistant {
						continue
					}
					text := strings.TrimSpace(m.Content)
					if text == "" {
						continue
					}
					runes := []rune(strings.ReplaceAll(text, "\n", " "))
					if len(runes) > 360 {
						runes = append(runes[:360], '…')
					}
					line := fmt.Sprintf("[%s] %s\n", m.Role, string(runes))
					if b.Len()+len(line) > maxBudget {
						b.WriteString("...(truncated)\n")
						break
					}
					b.WriteString(line)
					written++
				}
				if written == 0 {
					b.WriteString("(no user/assistant messages)\n")
				}
				return strings.TrimSpace(b.String()), nil
			}

			if query == "" {
				if len(topLevel) == 0 {
					return "No prior sessions found in this workspace.", nil
				}
				if len(topLevel) > limit {
					topLevel = topLevel[:limit]
				}
				var b strings.Builder
				b.WriteString("Recent past sessions:\n")
				for _, s := range topLevel {
					fmt.Fprintf(&b, "- %s | %s | updated %s\n", s.ID, cmp.Or(strings.TrimSpace(s.Title), "(untitled)"), s.UpdatedAt.Format(time.DateTime))
				}
				return strings.TrimSpace(b.String()), nil
			}

			hits, err := r.Store.SearchMessages(ctx, query, 60)
			if err != nil {
				return "", err
			}
			type match struct {
				sess    protocol.Session
				snippet string
			}
			matches := make([]match, 0, limit)
			seen := make(map[string]bool)
			for _, h := range hits {
				sess, ok := byID[h.SessionID]
				if !ok || seen[h.SessionID] {
					continue
				}
				seen[h.SessionID] = true
				snippet := strings.TrimSpace(strings.ReplaceAll(h.Snippet, "\n", " "))
				if runes := []rune(snippet); len(runes) > 220 {
					snippet = string(runes[:220]) + "…"
				}
				matches = append(matches, match{sess: sess, snippet: snippet})
				if len(matches) >= limit {
					break
				}
			}
			if len(matches) < limit {
				lowerQ := strings.ToLower(query)
				for _, s := range topLevel {
					if seen[s.ID] || !strings.Contains(strings.ToLower(s.Title), lowerQ) {
						continue
					}
					seen[s.ID] = true
					matches = append(matches, match{sess: s, snippet: "(matched title)"})
					if len(matches) >= limit {
						break
					}
				}
			}
			if len(matches) == 0 {
				return fmt.Sprintf("No past sessions matched %q.", query), nil
			}
			slices.SortStableFunc(matches, func(a, b match) int {
				return b.sess.UpdatedAt.Compare(a.sess.UpdatedAt)
			})
			var b strings.Builder
			fmt.Fprintf(&b, "Past sessions matching %q:\n", query)
			for _, m := range matches {
				fmt.Fprintf(&b, "- %s | %s | updated %s\n  %s\n", m.sess.ID, cmp.Or(strings.TrimSpace(m.sess.Title), "(untitled)"), m.sess.UpdatedAt.Format(time.DateTime), m.snippet)
			}
			b.WriteString("Use search_sessions(session_id=\"...\") to read more context from a matched session.")
			return strings.TrimSpace(b.String()), nil
		},
	})
}

// BrowserControl deliberately ignores project overrides for global profile operations.
func BrowserControl(ctx context.Context, op, arg string) (browser.Status, error) {
	cfg, err := config.GlobalBrowserSettings()
	if err != nil {
		return browser.Status{}, err
	}
	return browser.Control(ctx, cfg, op, arg)
}

func canonicalExternalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(config.ExpandHome(p))
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			return filepath.Join(append([]string{real}, tail...)...)
		}
	}
}

func pathWithinRoot(root, cand string) bool {
	if root == "" || cand == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(cand))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func isProtectedExternalPath(ws, dataDir, absPath string) bool {
	if strings.TrimSpace(absPath) == "" {
		return true
	}
	if security.IsSensitiveWorkspacePath(ws, absPath) {
		return true
	}
	canon := canonicalExternalPath(absPath)
	if security.IsSensitiveWorkspacePath(ws, canon) {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		realHome := canonicalExternalPath(home)
		for _, rel := range []string{".ssh", ".aws", ".gnupg", ".kube", ".config/mote", ".config/git", ".netrc", ".gitconfig"} {
			if pathWithinRoot(filepath.Join(realHome, rel), canon) {
				return true
			}
		}
	}
	if cfgDir := config.ConfigDir(); cfgDir != "" {
		if pathWithinRoot(canonicalExternalPath(cfgDir), canon) {
			return true
		}
	}
	if dataDir != "" {
		if pathWithinRoot(canonicalExternalPath(dataDir), canon) {
			return true
		}
	}
	return false
}
