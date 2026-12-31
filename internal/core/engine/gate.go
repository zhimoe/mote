package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

type registryKey struct{}

func (e *Engine) turnRegistry(ctx context.Context) *tools.Registry {
	if reg, ok := ctx.Value(registryKey{}).(*tools.Registry); ok {
		return reg
	}
	return e.registry
}

// ExecuteToolGate runs a single tool call through plugins, policy, approval, redaction, and audit.
// Also used by codemode so inner script calls are subject to the exact same security gate.
func (e *Engine) ExecuteToolGate(
	ctx context.Context,
	sessionID, turnID string,
	tc protocol.ToolCall,
	readOnly bool,
	approvalHook protocol.ApprovalHook,
	send func(protocol.EventType, map[string]any),
) (result protocol.ToolResult, trace protocol.ToolTrace) {
	requestedName := tc.Name
	if reg := e.turnRegistry(ctx); tc.Name == "bash" {
		if _, ok := reg.Get("bash"); !ok {
			if _, hasRun := reg.Get("run_command"); hasRun {
				tc.Name = "run_command"
			}
		}
	}
	if e.plugins != nil {
		defer func() {
			event := ""
			if result.IsError {
				event = "tool_failure"
			} else if paths := protocol.ExtractToolPaths(tc.Name, tc.Arguments, true); len(paths) > 0 {
				event = "file_changed"
			}
			if event != "" {
				hookCtx := ctx
				if event == "tool_failure" {
					hookCtx = context.WithoutCancel(ctx)
				}
				var hookPath any = tc.Arguments["path"]
				if paths := protocol.ExtractToolPaths(tc.Name, tc.Arguments, true); len(paths) > 0 {
					hookPath = paths[0]
				}
				e.plugins.RunHooks(hookCtx, event, map[string]any{"session_id": sessionID, "tool": tc.Name, "path": hookPath})
			}
		}()
	}
	if send != nil {
		defer func() {
			send(protocol.EventToolCallResult, protocol.ResultPayload(tc, result, trace.Status))
		}()
	}
	defer func() {
		if requestedName != "" && requestedName != tc.Name {
			result.Name = requestedName
		}
		e.recordAudit(ctx, sessionID, turnID, "tool", tc.Name, string(trace.Status), string(trace.RiskLevel), trace.Error, tc.Arguments)
	}()
	start := time.Now()
	tTrace := protocol.ToolTrace{
		CallID:   tc.ID,
		ToolName: tc.Name,
		Args:     maps.Clone(tc.Arguments),
	}

	tool, ok := e.turnRegistry(ctx).Get(tc.Name)
	if !ok || !tools.Allowed(ctx, tc.Name) {
		errMsg := fmt.Sprintf("unknown tool %q", tc.Name)
		tTrace.Status = "error"
		tTrace.Error = errMsg
		tTrace.DurationMS = time.Since(start).Milliseconds()
		return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: errMsg, IsError: true, DurationMS: tTrace.DurationMS}, tTrace
	}
	effectiveRisk := tools.EffectiveRisk(tool, tc.Arguments)
	tTrace.RiskLevel = protocol.RiskLevel(effectiveRisk)

	if e.plugins != nil {
		hookPayload := map[string]any{
			"session_id": sessionID,
			"tool":       tc.Name,
			"args":       maps.Clone(tc.Arguments),
		}
		var (
			blocked     bool
			reason      string
			updatedArgs map[string]any
		)
		if dh, ok := e.plugins.(DetailedHooks); ok {
			blocked, _, reason, updatedArgs, _ = dh.RunHooksDetailed(ctx, "before_tool", hookPayload)
		} else {
			blocked, reason = e.plugins.RunHooks(ctx, "before_tool", hookPayload)
		}
		if blocked {
			e.recordAudit(ctx, sessionID, turnID, "plugin", tc.Name, "deny", effectiveRisk, reason, tc.Arguments)
			tTrace.Status = "denied"
			tTrace.Error = reason
			tTrace.DurationMS = time.Since(start).Milliseconds()
			return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: "Blocked by plugin: " + reason, IsError: true, DurationMS: tTrace.DurationMS}, tTrace
		}
		if len(updatedArgs) > 0 {
			cloned := maps.Clone(tc.Arguments)
			if cloned == nil {
				cloned = make(map[string]any, len(updatedArgs))
			}
			maps.Copy(cloned, updatedArgs)
			tc.Arguments = cloned
			tTrace.Args = maps.Clone(cloned)
			effectiveRisk = tools.EffectiveRisk(tool, tc.Arguments)
			tTrace.RiskLevel = protocol.RiskLevel(effectiveRisk)
		}
	}

	if readOnly && !security.IsReadOnlyAllowed(effectiveRisk) {
		reason := "read-only subagent cannot invoke mutating/exec tool"
		e.recordAudit(ctx, sessionID, turnID, "permission", tc.Name, "deny", effectiveRisk, reason, tc.Arguments)
		tTrace.Status = "denied"
		tTrace.Error = reason
		tTrace.DurationMS = time.Since(start).Milliseconds()
		return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: "Denied: " + reason, IsError: true, DurationMS: tTrace.DurationMS}, tTrace
	}

	cp, ok := tool.(tools.ConfirmationPolicy)
	skipConfirm := ok && cp.SkipConfirmation()
	state := CurrentTurn(ctx)
	mode := ""
	if state != nil {
		mode = state.Mode
	}
	effectiveMode := mode
	if effectiveMode == "" {
		effectiveMode = e.policy.SessionMode(sessionID)
	}
	parsedMode, modeErr := config.ParsePermissionMode(effectiveMode)
	if modeErr != nil {
		reason := "invalid permission mode"
		e.recordAudit(ctx, sessionID, turnID, "permission", tc.Name, "deny", effectiveRisk, reason, tc.Arguments, map[string]any{"provenance_stage": "invalid_mode", "provenance_detail": effectiveMode})
		tTrace.Status = "denied"
		tTrace.Error = reason
		tTrace.DurationMS = time.Since(start).Milliseconds()
		return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: "Permission denied: " + reason, IsError: true, DurationMS: tTrace.DurationMS}, tTrace
	}
	effectiveMode = parsedMode
	if effectiveMode == "yolo" && !readOnly && !e.cfg.Sandbox.NoNetwork {
		ctx = tools.WithFullAccess(ctx, true)
	}
	decision, reason, provenance := e.policy.EvaluateModeDetailed(effectiveMode, sessionID, tc.Name, effectiveRisk, tc.Arguments, skipConfirm)
	searchRead := tc.Name == "web_fetch" && effectiveMode == "auto" && !readOnly && !e.cfg.Permissions.AllowPrivateNet && state.matchesSearchLinks(tc.Arguments)
	if decision == security.DecisionAllow && !searchRead && effectiveMode != "yolo" && state.Tainted() && !skipConfirm && !e.policy.HasSessionGrant(sessionID, tc.Name, tc.Arguments) && !isReadOnlyBrowserAction(tc.Name, tc.Arguments) && !isApprovedReadOnlyWebFetchRetry(tc.Name, tc.Arguments, state) {
		egress := false
		if et, ok := tool.(tools.EgressTool); ok {
			egress = et.Egress()
		}
		needsReapproval := false
		detail := "consumed untrusted content"
		if egress {
			needsReapproval = true
		} else if effectiveRisk == protocol.RiskExec {
			if tc.Name == "run_command" || tc.Name == "shell" || tc.Name == "bash" {
				cmdStr, _ := tc.Arguments["command"].(string)
				noNet := e.cfg.Sandbox.NoNetwork && e.cfg.Sandbox.Mode != "" && e.cfg.Sandbox.Mode != "off"
				if why, risky := security.ClassifyShellTaintRisk(cmdStr, noNet); risky {
					needsReapproval = true
					detail = cmp.Or(why, detail)
				}
			} else if tc.Name != "project_check" {
				// project_check delegates to run_command through ExecuteToolGate,
				// which enforces ClassifyShellTaintRisk on the resolved command.
				needsReapproval = true
			}
		}
		if needsReapproval {
			decision = security.DecisionAsk
			reason = "session consumed untrusted content; approval required for execution or external actions"
			provenance = protocol.PermissionProvenance{Stage: "taint_reapproval", Detail: detail}
		}
	}
	provDetails := map[string]any{"provenance_stage": provenance.Stage}
	if provenance.Rule != "" {
		provDetails["provenance_rule"] = provenance.Rule
	}
	if provenance.Detail != "" {
		provDetails["provenance_detail"] = provenance.Detail
	}
	switch decision {
	case security.DecisionDeny:
		e.recordAudit(ctx, sessionID, turnID, "permission", tc.Name, "deny", effectiveRisk, reason, tc.Arguments, provDetails)
		tTrace.Status = "denied"
		tTrace.Error = reason
		tTrace.DurationMS = time.Since(start).Milliseconds()
		return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: "Permission denied: " + reason, IsError: true, DurationMS: tTrace.DurationMS}, tTrace

	case security.DecisionAsk:
		var diffStr string
		if dp, ok := tool.(tools.DiffPreviewer); ok {
			diffStr = dp.PreviewDiff(tc.Arguments)
		}
		req := protocol.ApprovalRequest{
			ID:         uuid.New().String(),
			SessionID:  sessionID,
			TurnID:     turnID,
			ToolName:   tc.Name,
			RiskLevel:  effectiveRisk,
			Summary:    fmt.Sprintf("Allow %s (%s)?", tc.Name, effectiveRisk),
			Reason:     reason,
			Provenance: provenance,
			Diff:       diffStr,
			Args:       tc.Arguments,
		}
		if send != nil {
			send(protocol.EventApprovalRequired, map[string]any{
				"approval_id": req.ID,
				"tool_name":   req.ToolName,
				"risk_level":  req.RiskLevel,
				"summary":     req.Summary,
				"reason":      req.Reason,
				"provenance": map[string]any{
					"stage":  provenance.Stage,
					"rule":   provenance.Rule,
					"detail": provenance.Detail,
				},
				"diff": req.Diff,
				"args": req.Args,
			})
		}
		if approvalHook == nil {
			detail := "approval required but no interactive approval handler is attached"
			if reason != "" {
				detail = fmt.Sprintf("approval required (%s) but no interactive approval handler is attached; run interactively, switch to auto/yolo, or configure a permission rule", reason)
			}
			e.recordAudit(ctx, sessionID, turnID, "permission", tc.Name, "deny", effectiveRisk, detail, tc.Arguments, provDetails)
			tTrace.Status = "denied"
			tTrace.Error = detail
			tTrace.DurationMS = time.Since(start).Milliseconds()
			return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: "Permission denied: " + detail, IsError: true, DurationMS: tTrace.DurationMS}, tTrace
		}
		if e.plugins != nil {
			e.plugins.RunHooks(ctx, "permission_request", map[string]any{"session_id": sessionID, "tool": tc.Name})
		}
		approvalStart := time.Now()
		dec, err := approvalHook.RequestApproval(ctx, req)
		CurrentTurn(ctx).AddApprovalWait(time.Since(approvalStart).Milliseconds())
		if send != nil {
			send(protocol.EventApprovalResolved, map[string]any{
				"approval_id": req.ID,
				"approved":    dec.Approved && err == nil,
				"always":      dec.AlwaysAllow,
			})
		}
		if err != nil || !dec.Approved {
			r := cmp.Or(dec.Reason, "user rejected tool execution")
			prefix := "Denied by user: "
			outcome := "prompt_deny"
			if err != nil {
				r = err.Error()
				if cause := context.Cause(ctx); cause != nil {
					r = cause.Error()
				}
				// The approval prompt was interrupted (turn timeout or cancel), not rejected.
				prefix = "Approval not completed: "
				outcome = "prompt_interrupted"
			}
			e.recordAudit(ctx, sessionID, turnID, "permission", tc.Name, outcome, effectiveRisk, r, tc.Arguments, provDetails)
			tTrace.Status = "denied"
			tTrace.Error = r
			tTrace.DurationMS = time.Since(start).Milliseconds()
			return protocol.ToolResult{ToolCallID: tc.ID, Name: tc.Name, Content: prefix + r, IsError: true, DurationMS: tTrace.DurationMS}, tTrace
		}
		if dec.AlwaysAllow {
			e.policy.GrantSession(sessionID, tc.Name, tc.Arguments)
		}
		if tc.Name == "web_fetch" {
			state.RecordApprovedFetchURLs(extractFetchURLs(tc.Arguments))
		}
		e.recordAudit(ctx, sessionID, turnID, "permission", tc.Name, "prompt_allow", effectiveRisk, cmp.Or(dec.Reason, "approved by user"), tc.Arguments, provDetails)

	case security.DecisionAllow:
		if tc.Name == "web_fetch" && !searchRead {
			state.RecordApprovedFetchURLs(extractFetchURLs(tc.Arguments))
		}
		e.recordAudit(ctx, sessionID, turnID, "permission", tc.Name, "allow", effectiveRisk, reason, tc.Arguments, provDetails)
	}

	if send != nil {
		send(protocol.EventToolCallStart, protocol.CallPayload(tc, effectiveRisk))
	}

	ctx = tools.WithReadOnly(ctx, readOnly || config.IsReadOnlyMode(effectiveMode))
	if tools.FileStateCacheFrom(ctx) == nil && sessionID != "" {
		ctx = tools.WithFileStateCache(ctx, e.FileState(sessionID))
	}

	if tc.Name == "run_command" && send != nil {
		var streamMu sync.Mutex
		streamClosed := false
		streams := map[string]*security.Stream{"stdout": e.redactor.Stream(), "stderr": e.redactor.Stream()}
		publish := func(channel, text string) {
			if text != "" {
				send(protocol.EventToolOutputDelta, map[string]any{"call_id": tc.ID, "stream": channel, "text": text})
			}
		}
		ctx = tools.WithOutput(ctx, func(channel, text string) {
			streamMu.Lock()
			if streamClosed {
				streamMu.Unlock()
				return
			}
			st := streams[channel]
			if st == nil {
				st = e.redactor.Stream()
				streams[channel] = st
			}
			out := st.Push(text)
			streamMu.Unlock()
			publish(channel, out)
		})
		defer func() {
			streamMu.Lock()
			streamClosed = true
			flushed := make(map[string]string, len(streams))
			for channel, stream := range streams {
				flushed[channel] = stream.Flush()
			}
			streamMu.Unlock()
			for channel, text := range flushed {
				publish(channel, text)
			}
		}()
	}
	var baseline map[string]workspace.Image
	var scanErr error
	if e.cfg.Agent.ShellSnapshots && tc.Name == "run_command" && tc.Arguments["background"] != true && e.turnRegistry(ctx) == e.registry && ctx.Value(messageKey{}) != nil {
		scanCtx, cancelScan := context.WithTimeout(ctx, 10*time.Second)
		baseline, scanErr = e.shellImages(scanCtx, sessionID, effectiveMode)
		cancelScan()
	}
	if tc.Name == "web_search" && state != nil && effectiveMode == "auto" {
		ctx = tools.WithSearchLinkRecorder(ctx, state.recordSearchLink)
	}
	var out tools.Output
	var execErr error
	if st, ok := tool.(tools.StructuredTool); ok {
		out, execErr = st.ExecuteOutput(ctx, tc.Arguments)
	} else {
		out.Text, execErr = tool.Execute(ctx, tc.Arguments)
	}
	dur := time.Since(start).Milliseconds()
	tTrace.DurationMS = dur

	res := protocol.ToolResult{
		ToolCallID: tc.ID,
		Name:       tc.Name,
		Tainted:    (tool.Tainted() && execErr == nil) || out.Tainted,
		DurationMS: dur,
	}
	if execErr != nil {
		res.IsError = true
		res.Content = execErr.Error()
		tTrace.Status = "error"
		tTrace.Error = execErr.Error()
		if ce, ok := errors.AsType[interface {
			error
			CommandStatus() (string, int)
		}](execErr); ok {
			status, code := ce.CommandStatus()
			parsed, parseErr := protocol.ParseToolStatus(status)
			res.Status = parsed
			if parseErr != nil {
				res.Status = "error"
			}
			res.ExitCode = new(code)
			res.TimedOut = status == "timeout"
			tTrace.Status = res.Status
			tTrace.ExitCode = res.ExitCode
			tTrace.TimedOut = res.TimedOut
		}
	} else {
		tTrace.Status = "ok"
		res.Content = out.Text
		res.Images = out.Images
		if tc.Name == "run_command" && tc.Arguments["background"] == true {
			res.Status = "started"
			tTrace.Status = res.Status
		} else if tc.Name == "run_command" {
			res.Status = "ok"
			res.ExitCode = new(0)
			tTrace.ExitCode = res.ExitCode
		}
	}
	if !res.IsError && e.turnRegistry(ctx) == e.registry {
		path, _ := tc.Arguments["path"].(string)
		if path != "" && e.ScopedInstructions != nil && (tc.Name == "read_file" || tc.Name == "list_dir") {
			if rules := e.ScopedInstructions(path); rules != "" && !state.MarkScopedRulesSeen(rules) {
				res.Content += "\n" + rules
			}
		}
		if e.Diagnostics != nil && (tc.Name == "edit_file" || tc.Name == "write_file" || tc.Name == "apply_patch") && tools.Allowed(ctx, "lsp") && tools.Allowed(ctx, "read_file") {
			for _, mutatedPath := range protocol.ExtractToolPaths(tc.Name, tc.Arguments, true) {
				args := map[string]any{"path": mutatedPath, "action": "diagnostics"}
				d, _ := e.policy.Evaluate(sessionID, "lsp", protocol.RiskRead, args)
				read, _ := e.policy.Evaluate(sessionID, "read_file", protocol.RiskRead, args)
				if d == security.DecisionAllow && read == security.DecisionAllow {
					if diag := e.Diagnostics(ctx, mutatedPath); diag != "" {
						res.Content += diag
					}
				}
			}
		}
	}
	if baseline != nil && scanErr == nil {
		var n int
		n, scanErr = e.recordShell(ctx, sessionID, effectiveMode, baseline)
		if scanErr == nil && n > 0 {
			res.Content += fmt.Sprintf("\nRecorded %d workspace file changes during command.", n)
		}
	}
	if scanErr != nil {
		res.Content += "\nWARNING: shell snapshots unavailable: " + scanErr.Error()
	}
	res.Content = strings.ToValidUTF8(res.Content, "\uFFFD")
	tTrace.Error = strings.ToValidUTF8(tTrace.Error, "\uFFFD")
	if e.redactor != nil {
		var changed bool
		res.Content, changed = e.redactor.RedactString(res.Content)
		if changed {
			e.recordAudit(ctx, sessionID, turnID, "redaction", tc.Name, "redacted", effectiveRisk, "scrubbed secret from tool output", nil)
		}
		if tTrace.Error != "" {
			tTrace.Error, _ = e.redactor.RedactString(tTrace.Error)
		}
	}
	tTrace.Error = security.TruncateAuditDetail(tTrace.Error)
	res.Content, res.SpillPath = tools.SpillOutputLimit(e.cfg.DataDir, sessionID, res.Content, cmp.Or(e.cfg.Agent.MaxToolOutputBytes, 65536))
	if res.Tainted {
		res.Content = security.FrameUntrusted(tc.Name, res.Content)
		state.MarkTainted()
	}

	if e.plugins != nil {
		afterPayload := map[string]any{
			"session_id": sessionID,
			"tool":       tc.Name,
			"args":       maps.Clone(tc.Arguments),
			"is_error":   res.IsError,
			"duration":   dur,
		}
		var extraCtx string
		if dh, ok := e.plugins.(DetailedHooks); ok {
			_, _, _, _, extraCtx = dh.RunHooksDetailed(ctx, "after_tool", afterPayload)
		} else {
			e.plugins.RunHooks(ctx, "after_tool", afterPayload)
		}
		if !res.IsError && e.turnRegistry(ctx) == e.registry {
			// Refresh FileStateCache for any workspace files mutated by this tool in
			// case an after_tool auto-formatter (e.g. gofmt/prettier) rewrote them.
			if mutated := protocol.ExtractToolPaths(tc.Name, tc.Arguments, true); len(mutated) > 0 {
				if cache := e.FileState(sessionID); cache != nil && e.cfg.Workspace != "" {
					if root, rErr := os.OpenRoot(e.cfg.Workspace); rErr == nil {
						for _, mp := range mutated {
							if rel, relErr := workspace.Relative(e.cfg.Workspace, mp); relErr == nil {
								if img, imgErr := workspace.Read(root, rel); imgErr == nil && img.Exists {
									modTime := time.Now().UTC()
									if info, stErr := root.Lstat(rel); stErr == nil {
										modTime = info.ModTime()
									}
									cache.RecordWrite(rel, img.Data, modTime)
								}
							}
						}
						if closeErr := root.Close(); closeErr != nil {
							e.recordAudit(ctx, sessionID, turnID, "tool", "close_workspace", "error", protocol.RiskRead, closeErr.Error(), nil)
						}
					}
				}
			}
		}
		if extraCtx != "" {
			if e.redactor != nil {
				extraCtx, _ = e.redactor.RedactString(extraCtx)
			}
			res.Content += "\n[Hook context]\n" + extraCtx
		}
	}

	return res, tTrace
}

// isApprovedReadOnlyWebFetchRetry reports whether a web_fetch call targets only
// HTTP(S) origin(s) already approved in this turn (for example, follow-up API
// item fetches on the same site or re-running select/max_chars), so same-origin
// read-only fetches do not trigger redundant taint_reapproval prompts. Any new
// origin still requires fresh approval.
func isApprovedReadOnlyWebFetchRetry(toolName string, args map[string]any, state *TurnState) bool {
	if toolName != "web_fetch" || state == nil {
		return false
	}
	urls := extractFetchURLs(args)
	return len(urls) > 0 && state.HasApprovedFetchURLs(urls)
}

func extractFetchURLs(args map[string]any) []string {
	var urls []string
	if raw, ok := args["url"].(string); ok {
		if u := strings.TrimSpace(raw); u != "" {
			urls = append(urls, u)
		}
	}
	if rawList, ok := args["urls"].([]any); ok {
		for _, item := range rawList {
			if s, ok := item.(string); ok {
				if u := strings.TrimSpace(s); u != "" {
					urls = append(urls, u)
				}
			}
		}
	}
	if rawList, ok := args["urls"].([]string); ok {
		for _, s := range rawList {
			if u := strings.TrimSpace(s); u != "" {
				urls = append(urls, u)
			}
		}
	}
	return urls
}

// isReadOnlyBrowserAction identifies non-mutating browser inspection and
// lifecycle actions that do not navigate to new origins, submit forms, execute
// arbitrary JS, or download files, so they do not trigger redundant
// taint_reapproval popups on every step after open.
func isReadOnlyBrowserAction(toolName string, args map[string]any) bool {
	if toolName != "browser" {
		return false
	}
	action, _ := args["action"].(string)
	switch action {
	case "styles", "box", "errors", "network", "console", "diff", "tabs", "snapshot", "get_text", "wait", "screenshot", "back", "reload", "handoff", "close":
		return true
	default:
		return false
	}
}

func (e *Engine) executeToolBatch(
	ctx context.Context,
	sessionID, turnID, msgID string,
	calls []protocol.ToolCall,
	in TurnInput,
	send func(protocol.EventType, map[string]any),
) ([]protocol.ToolResult, []protocol.ToolTrace) {
	ctx = context.WithValue(ctx, messageKey{}, msgID)

	results := make([]protocol.ToolResult, len(calls))
	traces := make([]protocol.ToolTrace, len(calls))

	maxPar := e.cfg.Agent.MaxParallelTools
	if maxPar <= 0 {
		maxPar = 8
	}
	sem := make(chan struct{}, maxPar)

	i := 0
	for i < len(calls) {
		if ctx.Err() != nil || CurrentTurn(ctx).Exhausted() {
			reason := "cost limit reached"
			if ctx.Err() != nil {
				reason = ctx.Err().Error()
			}
			results[i] = missingResult(calls[i], reason)
			traces[i] = protocol.ToolTrace{CallID: calls[i].ID, ToolName: calls[i].Name, Status: "error", Error: reason}
			i++
			continue
		}
		// Group consecutive parallel-safe read-only tools.
		if t, ok := e.turnRegistry(ctx).Get(calls[i].Name); ok && tools.IsParallelSafe(t, calls[i].Arguments) && tools.EffectiveRisk(t, calls[i].Arguments) == protocol.RiskRead {
			j := i
			for j < len(calls) {
				if tj, ok := e.turnRegistry(ctx).Get(calls[j].Name); ok && tools.IsParallelSafe(tj, calls[j].Arguments) && tools.EffectiveRisk(tj, calls[j].Arguments) == protocol.RiskRead {
					j++
				} else {
					break
				}
			}
			var wg sync.WaitGroup
			for k := i; k < j; k++ {
				idx := k
				wg.Go(func() {
					sem <- struct{}{}
					defer func() { <-sem }()
					results[idx], traces[idx] = e.ExecuteToolGate(ctx, sessionID, turnID, calls[idx], in.ReadOnly, in.ApprovalHook, send)
				})
			}
			wg.Wait()
			i = j
			continue
		}
		results[i], traces[i] = e.ExecuteToolGate(ctx, sessionID, turnID, calls[i], in.ReadOnly, in.ApprovalHook, send)
		i++
	}
	return results, traces
}

func (e *Engine) recordAudit(ctx context.Context, sessionID, turnID, category, action, outcome, risk, reason string, args map[string]any, extra ...map[string]any) {
	if e.auditor == nil {
		return
	}
	details := map[string]any{}
	if reason != "" {
		details["reason"] = reason
	}
	if len(args) > 0 {
		details["argument_count"] = len(args)
	}
	for _, m := range extra {
		for k, v := range m {
			details[k] = v
		}
	}
	e.auditor.Observe(ctx, protocol.AuditEvent{
		SessionID: sessionID,
		TurnID:    turnID,
		Category:  category,
		Action:    action,
		Outcome:   outcome,
		RiskLevel: risk,
		Actor:     "agent",
		Details:   details,
	})
}
