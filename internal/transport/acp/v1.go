package acp

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/version"
)

const (
	maxACPPromptImages    = 4
	maxACPPromptImageSize = 20 << 20
	sessionListPageSize   = 50
)

type v1Handler struct {
	server *Server
}

func newV1Handler(s *Server) *v1Handler {
	return &v1Handler{server: s}
}

func (*v1Handler) Version() ProtocolVersion {
	return ProtocolVersionV1
}

func (*v1Handler) InitializeResult(_ ClientCapabilities) map[string]any {
	return map[string]any{
		"protocolVersion": int(ProtocolVersionV1),
		"agentInfo": AgentInfo{
			Name:    "mote",
			Title:   "Mote",
			Version: version.Version,
		},
		"agentCapabilities": map[string]any{
			"loadSession": true,
			"promptCapabilities": map[string]any{
				"image":           true,
				"audio":           false,
				"embeddedContext": true,
			},
			"mcpCapabilities": map[string]any{
				"http": false,
				"sse":  false,
			},
			"sessionCapabilities": map[string]any{
				"list":   map[string]any{},
				"resume": map[string]any{},
			},
		},
		"authMethods": []AuthMethod{},
	}
}

func (h *v1Handler) Handle(ctx context.Context, req rpcFrame) {
	s := h.server
	p := req.Params
	str := func(k string) string { return stringField(p, k) }

	switch req.Method {
	case "initialize":
		ver, err := NegotiateProtocolVersion(p["protocolVersion"])
		if err != nil {
			s.replyError(req.ID, err)
			return
		}
		clientInfo := parseClientInfo(p["clientInfo"])
		clientCaps := parseClientCapabilities(p["clientCapabilities"])
		s.recordInitialize(ver, clientInfo, clientCaps)
		handler := s.handlerFor(ver)
		s.replyResult(req.ID, handler.InitializeResult(clientCaps))

	case "authenticate":
		methodID := strings.TrimSpace(str("methodId"))
		if methodID == "" {
			s.replyError(req.ID, invalidParams("methodId is required"))
			return
		}
		switch methodID {
		case "none", "env", "configured":
			s.replyResult(req.ID, map[string]any{})
		default:
			s.replyError(req.ID, invalidParams(fmt.Sprintf("unsupported auth method %q", methodID)))
		}

	case "session/new":
		cwd, err := validateOptionalCWD(str("cwd"))
		if err != nil {
			s.replyError(req.ID, err)
			return
		}
		if cwd != "" && s.rt != nil && s.rt.Config.Workspace != "" && canonicalCWD(cwd) != canonicalCWD(s.rt.Config.Workspace) {
			s.replyError(req.ID, invalidParams("cwd must match server workspace"))
			return
		}
		mcpServers, err := parseMCPServers(p["mcpServers"])
		if err != nil {
			s.replyError(req.ID, err)
			return
		}
		if err := h.connectSessionMCPServers(ctx, mcpServers); err != nil {
			s.replyError(req.ID, err)
			return
		}
		sid := uuid.New().String()
		sess, err := s.rt.EnsureSession(ctx, sid, str("title"), "", "")
		if err != nil {
			s.replyError(req.ID, err)
			return
		}
		s.setSessionMeta(sess.ID, cmp.Or(cwd, s.sessionCWDFor(sess.ID), sess.Workspace))
		s.replyResult(req.ID, map[string]any{
			"sessionId":     sess.ID,
			"modes":         h.sessionModeState(sess.ID),
			"configOptions": h.sessionConfigOptions(sess.ID),
		})
		h.emitAvailableCommands(sess.ID)

	case "session/list":
		h.handleSessionList(ctx, req)

	case "session/load":
		h.handleSessionLoad(ctx, req, true)

	case "session/resume":
		h.handleSessionLoad(ctx, req, false)

	case "session/set_mode":
		sid := cmp.Or(str("sessionId"), str("session_id"))
		if sid == "" {
			s.replyError(req.ID, invalidParams("sessionId is required"))
			return
		}
		mode := cmp.Or(str("modeId"), str("mode"))
		if mode == "" {
			s.replyError(req.ID, invalidParams("modeId is required"))
			return
		}
		effective, err := s.rt.SetSessionMode(ctx, sid, mode)
		if err != nil {
			s.replyError(req.ID, invalidParams(err.Error()))
			return
		}
		s.replyResult(req.ID, map[string]any{"modeId": effective})
		h.emitModeUpdate(sid, effective)
		h.emitConfigOptionsUpdate(sid)

	case "session/set_config_option":
		h.handleSetConfigOption(ctx, req)

	case "session/cancel":
		sid := cmp.Or(str("sessionId"), str("session_id"))
		if sid == "" {
			s.replyError(req.ID, invalidParams("sessionId is required"))
			return
		}
		s.cancelSession(sid)
		if _, err := s.rt.CancelTurn(ctx, sid, ""); err != nil {
			s.replyError(req.ID, err)
			return
		}
		if req.ID != nil {
			s.replyResult(req.ID, map[string]any{})
		}

	case "session/prompt":
		h.handleSessionPrompt(ctx, req)

	case "_mote/audit":
		sid := cmp.Or(str("sessionId"), str("session_id"))
		if sid == "" {
			s.replyError(req.ID, invalidParams("sessionId is required"))
			return
		}
		audits, err := s.rt.Store.ListAudit(ctx, sid, 100)
		if err != nil {
			s.replyError(req.ID, err)
			return
		}
		s.replyResult(req.ID, map[string]any{"audit_events": audits})

	case "_mote/rewind":
		sid := cmp.Or(str("sessionId"), str("session_id"))
		mid := cmp.Or(str("messageId"), str("message_id"))
		if sid == "" || mid == "" {
			s.replyError(req.ID, invalidParams("sessionId and messageId are required"))
			return
		}
		n, err := s.rt.Rewind(ctx, sid, mid)
		if err != nil {
			s.replyError(req.ID, err)
			return
		}
		s.replyResult(req.ID, map[string]any{"restored_files": n})

	case "_mote/doctor":
		s.replyResult(req.ID, s.rt.Doctor())

	default:
		s.replyError(req.ID, methodNotFound(req.Method))
	}
}

func (h *v1Handler) handleSessionList(ctx context.Context, req rpcFrame) {
	s := h.server
	p := req.Params
	cwdFilter := strings.TrimSpace(stringField(p, "cwd"))
	if cwdFilter != "" {
		if _, err := validateOptionalCWD(cwdFilter); err != nil {
			s.replyError(req.ID, err)
			return
		}
		cwdFilter = canonicalCWD(cwdFilter)
	}
	offset := 0
	if cursor := strings.TrimSpace(stringField(p, "cursor")); cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 0 {
			s.replyError(req.ID, invalidParams("invalid cursor"))
			return
		}
		offset = n
	}

	rawSessions, err := s.rt.Store.ListSessions(ctx, 500)
	if err != nil {
		s.replyError(req.ID, err)
		return
	}
	filtered := make([]SessionInfo, 0, len(rawSessions))
	for _, sess := range rawSessions {
		cwd := cmp.Or(s.sessionCWDFor(sess.ID), sess.Workspace, s.rt.Config.Workspace)
		if cwdFilter != "" && canonicalCWD(cwd) != cwdFilter {
			continue
		}
		updatedAt := ""
		if !sess.UpdatedAt.IsZero() {
			updatedAt = sess.UpdatedAt.UTC().Format(time.RFC3339)
		}
		filtered = append(filtered, SessionInfo{
			SessionID: sess.ID,
			CWD:       cwd,
			Title:     sess.Title,
			UpdatedAt: updatedAt,
		})
	}
	if offset > len(filtered) {
		offset = len(filtered)
	}
	end := min(offset+sessionListPageSize, len(filtered))
	page := filtered[offset:end]
	result := map[string]any{
		"sessions": page,
	}
	if end < len(filtered) {
		result["nextCursor"] = strconv.Itoa(end)
	}
	s.replyResult(req.ID, result)
}

func (h *v1Handler) handleSessionLoad(ctx context.Context, req rpcFrame, replayHistory bool) {
	s := h.server
	p := req.Params
	sid := cmp.Or(stringField(p, "sessionId"), stringField(p, "session_id"))
	if sid == "" {
		s.replyError(req.ID, invalidParams("sessionId is required"))
		return
	}
	cwd, err := validateOptionalCWD(stringField(p, "cwd"))
	if err != nil {
		s.replyError(req.ID, err)
		return
	}
	if cwd != "" && s.rt != nil && s.rt.Config.Workspace != "" && canonicalCWD(cwd) != canonicalCWD(s.rt.Config.Workspace) {
		s.replyError(req.ID, invalidParams("cwd must match server workspace"))
		return
	}
	mcpServers, err := parseMCPServers(p["mcpServers"])
	if err != nil {
		s.replyError(req.ID, err)
		return
	}
	if err := h.connectSessionMCPServers(ctx, mcpServers); err != nil {
		s.replyError(req.ID, err)
		return
	}

	sess, msgs, err := s.rt.LoadSession(ctx, sid)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			s.replyError(req.ID, resourceNotFound(err.Error()))
			return
		}
		s.replyError(req.ID, err)
		return
	}
	s.setSessionMeta(sess.ID, cmp.Or(cwd, s.sessionCWDFor(sess.ID), sess.Workspace))

	if replayHistory {
		h.replayHistory(sess.ID, sess, msgs)
	}

	mode := s.rt.Policy.SessionMode(sess.ID)
	s.replyResult(req.ID, map[string]any{
		"sessionId":     sess.ID,
		"mode":          mode,
		"modes":         h.sessionModeState(sess.ID),
		"configOptions": h.sessionConfigOptions(sess.ID),
	})
	h.emitAvailableCommands(sess.ID)
}

func (h *v1Handler) replayHistory(sid string, sess protocol.Session, msgs []protocol.Message) {
	s := h.server
	for _, m := range msgs {
		switch m.Role {
		case protocol.RoleUser:
			if m.Content != "" {
				s.sendUpdate(sid, map[string]any{
					"sessionUpdate": "user_message_chunk",
					"content":       map[string]any{"type": "text", "text": m.Content},
				})
			}
			for _, img := range m.Images {
				s.sendUpdate(sid, map[string]any{
					"sessionUpdate": "user_message_chunk",
					"content": map[string]any{
						"type":     "image",
						"mimeType": img.MIMEType,
						"data":     img.Data,
					},
				})
			}
		case protocol.RoleAssistant:
			if m.Thinking != "" {
				s.sendUpdate(sid, map[string]any{
					"sessionUpdate": "agent_thought_chunk",
					"content":       map[string]any{"type": "text", "text": m.Thinking},
				})
			}
			if m.Content != "" {
				s.sendUpdate(sid, map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": m.Content},
				})
			}
			for _, tc := range m.ToolCalls {
				update := map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    tc.ID,
					"title":         tc.Name,
					"kind":          acpToolKind(tc.Name, ""),
					"status":        "in_progress",
				}
				if len(tc.Arguments) > 0 {
					update["rawInput"] = s.redactMap(tc.Arguments)
				}
				if locs := extractToolLocations(tc.Arguments); len(locs) > 0 {
					update["locations"] = locs
				}
				s.sendUpdate(sid, update)
			}
		case protocol.RoleTool:
			if m.ToolRes != nil {
				status := "completed"
				if m.ToolRes.IsError {
					status = "failed"
				}
				update := map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    m.ToolRes.ToolCallID,
					"status":        status,
				}
				if m.ToolRes.Content != "" {
					update["content"] = []map[string]any{
						{
							"type":    "content",
							"content": map[string]any{"type": "text", "text": m.ToolRes.Content},
						},
					}
					update["rawOutput"] = map[string]any{"content": m.ToolRes.Content}
				}
				s.sendUpdate(sid, update)
			}
		}
	}
	if len(sess.Settings.PlanItems) > 0 {
		h.emitPlanUpdate(sid, sess.Settings.PlanItems)
	}
}

func (h *v1Handler) handleSetConfigOption(ctx context.Context, req rpcFrame) {
	s := h.server
	p := req.Params
	sid := cmp.Or(stringField(p, "sessionId"), stringField(p, "session_id"))
	if sid == "" {
		s.replyError(req.ID, invalidParams("sessionId is required"))
		return
	}
	configID := strings.TrimSpace(cmp.Or(stringField(p, "configId"), stringField(p, "id")))
	val := strings.TrimSpace(stringField(p, "value"))
	if configID == "" || val == "" {
		s.replyError(req.ID, invalidParams("configId and value are required"))
		return
	}

	switch configID {
	case "mode":
		effective, err := s.rt.SetSessionMode(ctx, sid, val)
		if err != nil {
			s.replyError(req.ID, invalidParams(err.Error()))
			return
		}
		h.emitModeUpdate(sid, effective)

	case "model":
		prov, model := h.splitModelSelection(val)
		if err := s.rt.SwitchSessionModel(sid, prov, model); err != nil {
			s.replyError(req.ID, invalidParams(err.Error()))
			return
		}

	case "thought_level":
		if _, err := s.rt.SetThinkingLevel(sid, val); err != nil {
			s.replyError(req.ID, invalidParams(err.Error()))
			return
		}

	default:
		s.replyError(req.ID, invalidParams(fmt.Sprintf("unsupported configId %q", configID)))
		return
	}

	opts := h.sessionConfigOptions(sid)
	s.replyResult(req.ID, map[string]any{"configOptions": opts})
	s.sendUpdate(sid, map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": opts,
	})
}

func (h *v1Handler) handleSessionPrompt(ctx context.Context, req rpcFrame) {
	s := h.server
	p := req.Params
	sid := cmp.Or(stringField(p, "sessionId"), stringField(p, "session_id"))
	if sid == "" {
		s.replyError(req.ID, invalidParams("sessionId is required"))
		return
	}
	promptText, images, promptErr := parseACPPrompt(p["prompt"])
	if promptErr != nil {
		s.replyError(req.ID, promptErr)
		return
	}
	if strings.TrimSpace(promptText) == "" && len(images) == 0 {
		s.replyError(req.ID, invalidParams("prompt is required"))
		return
	}

	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	approvalHook := protocol.ApprovalHookFunc(func(aCtx context.Context, aReq protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
		toolCall := map[string]any{
			"toolCallId": aReq.ID,
			"title":      cmp.Or(aReq.Summary, aReq.ToolName),
			"kind":       acpToolKind(aReq.ToolName, aReq.RiskLevel),
			"status":     "pending",
			"rawInput":   aReq.Args,
		}
		if locs := extractToolLocations(aReq.Args); len(locs) > 0 {
			toolCall["locations"] = locs
		}
		if aReq.Diff != "" {
			toolCall["content"] = []map[string]any{
				{
					"type":    "content",
					"content": map[string]any{"type": "text", "text": aReq.Diff},
				},
			}
			toolCall["diff"] = aReq.Diff
		}
		if aReq.Reason != "" {
			toolCall["reason"] = aReq.Reason
		}
		if aReq.Provenance.Stage != "" {
			toolCall["provenance"] = aReq.Provenance
		}
		toolCall = s.redactMap(toolCall)

		outcome, err := s.RequestPermission(aCtx, sid, toolCall, []PermissionOption{
			{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"},
			{OptionID: "allow_always", Name: "Allow identical arguments this session", Kind: "allow_always"},
			{OptionID: "reject_once", Name: "Reject", Kind: "reject_once"},
		})
		if err != nil {
			return protocol.ApprovalDecision{Approved: false, Reason: err.Error()}, err
		}
		if outcome.Outcome == "cancelled" {
			return protocol.ApprovalDecision{Approved: false, Reason: "cancelled via ACP"}, nil
		}
		switch outcome.OptionID {
		case "allow_once":
			return protocol.ApprovalDecision{Approved: true}, nil
		case "allow_always":
			return protocol.ApprovalDecision{Approved: true, AlwaysAllow: true}, nil
		default:
			return protocol.ApprovalDecision{Approved: false, Reason: "rejected via ACP"}, nil
		}
	})

	outputSchema := runtime.SchemaText(p["output_schema"])
	decision, subErr := s.rt.SubmitInput(turnCtx, runtime.SubmitInput{
		SessionID:    sid,
		Text:         promptText,
		Images:       images,
		OutputSchema: outputSchema,
		Mode:         runtime.SubmitStartOrReject,
	})
	if subErr != nil {
		s.replyError(req.ID, fmt.Errorf("turn rejected: %s", cmp.Or(decision.Reason, subErr.Error())))
		return
	}
	defer s.rt.FinishTurn(sid, decision.TurnID)
	s.registerSessionCancel(sid, decision.TurnID, cancel)
	defer s.clearSessionCancel(sid, decision.TurnID)
	s.rt.AttachTurnCancel(sid, decision.TurnID, cancel)

	trace, err := s.rt.RunTurn(turnCtx, runtime.TurnInput{
		SessionID:    sid,
		TurnID:       decision.TurnID,
		Prompt:       promptText,
		Images:       images,
		OutputSchema: outputSchema,
		ApprovalHook: approvalHook,
	}, func(ev protocol.Event) {
		h.emitTurnEvent(sid, ev)
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || turnCtx.Err() != nil {
			s.replyResult(req.ID, map[string]any{"stopReason": "cancelled"})
			return
		}
		s.replyError(req.ID, err)
		return
	}
	s.replyResult(req.ID, map[string]any{"stopReason": mapACPStopReason(trace.StopReason)})
}

func (h *v1Handler) connectSessionMCPServers(ctx context.Context, servers []MCPServerConfig) error {
	if len(servers) == 0 {
		return nil
	}
	if h.server == nil || h.server.rt == nil {
		return errors.New("runtime unavailable for MCP servers")
	}
	for _, srv := range servers {
		cfg := config.MCPServerConfig{
			Enabled:   true,
			Transport: cmp.Or(srv.Type, "stdio"),
			Command:   srv.Command,
			Args:      srv.Args,
			Env:       srv.Env,
			URL:       srv.URL,
		}
		if err := h.server.rt.ConnectDynamicMCP(ctx, srv.Name, cfg); err != nil {
			return err
		}
	}
	return nil
}

func (h *v1Handler) emitTurnEvent(sid string, ev protocol.Event) {
	s := h.server
	isSubagent := protocol.PayloadSubagentID(ev.Payload) != ""
	switch ev.Type {
	case protocol.EventTextDelta:
		if isSubagent {
			return
		}
		s.sendUpdate(sid, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": ev.Payload["text"]},
		})
	case protocol.EventThinkingDelta:
		if isSubagent {
			return
		}
		s.sendUpdate(sid, map[string]any{
			"sessionUpdate": "agent_thought_chunk",
			"content":       map[string]any{"type": "text", "text": ev.Payload["text"]},
		})
	case protocol.EventToolCallStart:
		if isSubagent {
			return
		}
		toolName := stringField(ev.Payload, "tool_name")
		riskLevel := stringField(ev.Payload, "risk_level")
		args, _ := ev.Payload["args"].(map[string]any)
		update := map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    ev.Payload["call_id"],
			"title":         toolName,
			"kind":          acpToolKind(toolName, riskLevel),
			"status":        "in_progress",
		}
		if len(args) > 0 {
			update["rawInput"] = s.redactMap(args)
		}
		if locs := extractToolLocations(args); len(locs) > 0 {
			update["locations"] = locs
		}
		s.sendUpdate(sid, update)
	case protocol.EventToolOutputDelta:
		if isSubagent {
			return
		}
		text := stringField(ev.Payload, "text")
		if text == "" {
			return
		}
		s.sendUpdate(sid, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    ev.Payload["call_id"],
			"status":        "in_progress",
			"content": []map[string]any{
				{
					"type":    "content",
					"content": map[string]any{"type": "text", "text": text},
				},
			},
		})
	case protocol.EventToolCallResult:
		if isSubagent {
			return
		}
		status := "completed"
		if isErr, _ := ev.Payload["is_error"].(bool); isErr {
			status = "failed"
		}
		update := map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    ev.Payload["call_id"],
			"status":        status,
		}
		if content := stringField(ev.Payload, "content"); content != "" {
			update["content"] = []map[string]any{
				{
					"type":    "content",
					"content": map[string]any{"type": "text", "text": content},
				},
			}
			update["rawOutput"] = map[string]any{
				"content":  content,
				"is_error": ev.Payload["is_error"],
			}
		}
		s.sendUpdate(sid, update)
	case protocol.EventPlanUpdated:
		if isSubagent {
			return
		}
		if items, ok := ev.Payload["items"].([]protocol.PlanItem); ok {
			h.emitPlanUpdate(sid, items)
		}
	}
}

func (h *v1Handler) emitPlanUpdate(sid string, items []protocol.PlanItem) {
	entries := make([]PlanEntry, 0, len(items))
	for _, it := range items {
		status := "pending"
		switch it.Status {
		case "in_progress":
			status = "in_progress"
		case "completed":
			status = "completed"
		}
		entries = append(entries, PlanEntry{
			Content:  it.Title,
			Priority: "medium",
			Status:   status,
		})
	}
	h.server.sendUpdate(sid, map[string]any{
		"sessionUpdate": "plan",
		"entries":       entries,
	})
}

func (h *v1Handler) emitModeUpdate(sid, modeID string) {
	h.server.sendUpdate(sid, map[string]any{
		"sessionUpdate": "current_mode_update",
		"currentModeId": modeID,
	})
}

func (h *v1Handler) emitConfigOptionsUpdate(sid string) {
	h.server.sendUpdate(sid, map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": h.sessionConfigOptions(sid),
	})
}

func (h *v1Handler) emitAvailableCommands(sid string) {
	cmds := h.availableCommands()
	if len(cmds) == 0 {
		return
	}
	h.server.sendUpdate(sid, map[string]any{
		"sessionUpdate":     "available_commands_update",
		"availableCommands": cmds,
	})
}

func (h *v1Handler) availableCommands() []AvailableCommand {
	cmds := []AvailableCommand{
		{Name: "plan", Description: "Switch to read-only planning and review mode"},
		{Name: "compact", Description: "Compact conversation history to free context window"},
		{Name: "changes", Description: "Review file changes made in this session"},
		{Name: "rewind", Description: "Rewind workspace files to a previous message"},
	}
	if h.server.rt != nil && h.server.rt.Skills != nil {
		for _, sk := range h.server.rt.ListSkills() {
			if sk.Name == "" {
				continue
			}
			cmds = append(cmds, AvailableCommand{
				Name:        sk.Name,
				Description: cmp.Or(sk.Description, "Run skill "+sk.Name),
			})
		}
	}
	return cmds
}

func (h *v1Handler) sessionModeState(sid string) SessionModeState {
	current := "auto"
	if h.server.rt != nil && h.server.rt.Policy != nil {
		current = h.server.rt.Policy.SessionMode(sid)
	}
	return SessionModeState{
		CurrentModeID:  current,
		AvailableModes: acpPermissionModes(),
	}
}

func (h *v1Handler) sessionConfigOptions(sid string) []SessionConfigOption {
	modeState := h.sessionModeState(sid)
	modeOpts := make([]SessionConfigSelectOption, 0, len(modeState.AvailableModes))
	for _, m := range modeState.AvailableModes {
		modeOpts = append(modeOpts, SessionConfigSelectOption{
			Value:       m.ID,
			Name:        m.Name,
			Description: m.Description,
		})
	}
	opts := []SessionConfigOption{
		{
			ID:           "mode",
			Name:         "Mode",
			Description:  "Permission and execution mode",
			Category:     "mode",
			Type:         "select",
			CurrentValue: modeState.CurrentModeID,
			Options:      modeOpts,
		},
	}

	if h.server.rt == nil {
		return opts
	}

	catalog := h.server.rt.ModelsCatalog(sid)
	currentModel := catalog.Active.Model
	if catalog.Active.Provider != "" && catalog.Active.Model != "" {
		currentModel = catalog.Active.Provider + "/" + catalog.Active.Model
	}
	modelOpts := make([]SessionConfigSelectOption, 0)
	seenModel := map[string]bool{}
	var activeLevels []string
	for _, prov := range catalog.Providers {
		if !prov.Configured && prov.ID != catalog.Active.Provider {
			continue
		}
		for _, m := range prov.Models {
			val := prov.ID + "/" + m.ID
			if seenModel[val] {
				continue
			}
			seenModel[val] = true
			modelOpts = append(modelOpts, SessionConfigSelectOption{
				Value:       val,
				Name:        val,
				Description: prov.DisplayName,
			})
			if prov.ID == catalog.Active.Provider && m.ID == catalog.Active.Model {
				activeLevels = m.ThinkingLevels
			}
		}
	}
	if currentModel != "" && !seenModel[currentModel] {
		modelOpts = append([]SessionConfigSelectOption{{Value: currentModel, Name: currentModel}}, modelOpts...)
	}
	if len(modelOpts) > 0 {
		opts = append(opts, SessionConfigOption{
			ID:           "model",
			Name:         "Model",
			Description:  "Active LLM model",
			Category:     "model",
			Type:         "select",
			CurrentValue: currentModel,
			Options:      modelOpts,
		})
	}

	currentThought := cmp.Or(h.server.rt.ThinkingLevel(sid), "off")
	levels := activeLevels
	if len(levels) == 0 {
		levels = []string{"off", "low", "medium", "high"}
	}
	if !slices.Contains(levels, currentThought) {
		levels = append(slices.Clone(levels), currentThought)
	}
	thoughtOpts := make([]SessionConfigSelectOption, 0, len(levels))
	for _, lvl := range levels {
		thoughtOpts = append(thoughtOpts, SessionConfigSelectOption{
			Value: lvl,
			Name:  capitalizeWord(lvl),
		})
	}
	opts = append(opts, SessionConfigOption{
		ID:           "thought_level",
		Name:         "Thought Level",
		Description:  "Reasoning effort level",
		Category:     "thought_level",
		Type:         "select",
		CurrentValue: currentThought,
		Options:      thoughtOpts,
	})
	return opts
}

func (h *v1Handler) splitModelSelection(val string) (provider, model string) {
	if h.server.rt == nil {
		return "", val
	}
	prov, rest, ok := strings.Cut(val, "/")
	if !ok {
		return "", val
	}
	catalog := h.server.rt.ModelsCatalog("")
	for _, p := range catalog.Providers {
		if p.ID == prov {
			return prov, rest
		}
	}
	return "", val
}

func parseACPPrompt(v any) (string, []protocol.ImageAttachment, error) {
	switch val := v.(type) {
	case nil:
		return "", nil, nil
	case string:
		return val, nil, nil
	case []any:
		var texts []string
		var images []protocol.ImageAttachment
		totalBytes := 0
		for idx, item := range val {
			m, ok := item.(map[string]any)
			if !ok {
				return "", nil, invalidParams(fmt.Sprintf("prompt block %d must be an object", idx+1))
			}
			blockType := stringField(m, "type")
			switch blockType {
			case "", "text":
				if t := stringField(m, "text"); t != "" {
					texts = append(texts, t)
				}
			case "image":
				img, size, err := decodeImageBlock(m, len(images), totalBytes)
				if err != nil {
					return "", nil, err
				}
				totalBytes += size
				images = append(images, img)
			case "resource":
				resMap, ok := m["resource"].(map[string]any)
				if !ok {
					return "", nil, invalidParams(fmt.Sprintf("prompt block %d resource must be an object", idx+1))
				}
				uri := stringField(resMap, "uri")
				if text := stringField(resMap, "text"); text != "" {
					if uri != "" {
						texts = append(texts, fmt.Sprintf("<context uri=%q>\n%s\n</context>", uri, text))
					} else {
						texts = append(texts, text)
					}
				} else if blob := strings.TrimSpace(stringField(resMap, "blob")); blob != "" {
					mime := cmp.Or(stringField(resMap, "mimeType"), stringField(resMap, "mime_type"))
					if !strings.HasPrefix(mime, "image/") {
						return "", nil, invalidParams(fmt.Sprintf("unsupported embedded resource blob mimeType %q", mime))
					}
					img, size, err := decodeImageData(mime, blob, len(images), totalBytes)
					if err != nil {
						return "", nil, err
					}
					totalBytes += size
					images = append(images, img)
				} else {
					return "", nil, invalidParams(fmt.Sprintf("prompt block %d resource requires text or blob", idx+1))
				}
			case "resource_link":
				uri := stringField(m, "uri")
				name := cmp.Or(stringField(m, "title"), stringField(m, "name"), uri)
				if uri == "" {
					return "", nil, invalidParams(fmt.Sprintf("prompt block %d resource_link requires uri", idx+1))
				}
				desc := stringField(m, "description")
				if desc != "" {
					texts = append(texts, fmt.Sprintf("[Resource: %s (%s) — %s]", name, uri, desc))
				} else {
					texts = append(texts, fmt.Sprintf("[Resource: %s (%s)]", name, uri))
				}
			case "audio":
				return "", nil, invalidParams("audio content blocks are not supported")
			default:
				return "", nil, invalidParams(fmt.Sprintf("unsupported ACP prompt content block type %q", blockType))
			}
		}
		return strings.Join(texts, "\n"), images, nil
	default:
		return "", nil, invalidParams("invalid ACP prompt")
	}
}

func decodeImageBlock(m map[string]any, currentCount, totalBytes int) (protocol.ImageAttachment, int, error) {
	mime := cmp.Or(stringField(m, "mimeType"), stringField(m, "mime_type"))
	data := strings.TrimSpace(stringField(m, "data"))
	return decodeImageData(mime, data, currentCount, totalBytes)
}

func decodeImageData(mime, data string, currentCount, totalBytes int) (protocol.ImageAttachment, int, error) {
	if currentCount >= maxACPPromptImages {
		return protocol.ImageAttachment{}, 0, invalidParams(fmt.Sprintf("at most %d images are supported", maxACPPromptImages))
	}
	if !strings.HasPrefix(mime, "image/") || len(mime) == len("image/") {
		return protocol.ImageAttachment{}, 0, invalidParams("image block requires an image/* mimeType")
	}
	if data == "" {
		return protocol.ImageAttachment{}, 0, invalidParams("image block requires base64 data")
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return protocol.ImageAttachment{}, 0, invalidParams("image block has invalid base64 data")
	}
	if totalBytes+len(decoded) > maxACPPromptImageSize {
		return protocol.ImageAttachment{}, 0, invalidParams(fmt.Sprintf("image attachments exceed %d MiB", maxACPPromptImageSize>>20))
	}
	return protocol.ImageAttachment{
		MIMEType: mime,
		Data:     base64.StdEncoding.EncodeToString(decoded),
	}, len(decoded), nil
}

func validateOptionalCWD(raw string) (string, error) {
	cwd := strings.TrimSpace(raw)
	if cwd == "" {
		return "", nil
	}
	if !filepath.IsAbs(cwd) {
		return "", invalidParams("cwd must be an absolute path")
	}
	return filepath.Clean(cwd), nil
}

func canonicalCWD(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

func parseMCPServers(raw any) ([]MCPServerConfig, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, invalidParams("mcpServers must be an array")
	}
	out := make([]MCPServerConfig, 0, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, invalidParams(fmt.Sprintf("mcpServers[%d] must be an object", i))
		}
		name := strings.TrimSpace(stringField(m, "name"))
		if name == "" {
			return nil, invalidParams(fmt.Sprintf("mcpServers[%d].name is required", i))
		}
		typ := strings.TrimSpace(stringField(m, "type"))
		cfg := MCPServerConfig{
			Type:    typ,
			Name:    name,
			Command: strings.TrimSpace(stringField(m, "command")),
			URL:     strings.TrimSpace(stringField(m, "url")),
		}
		if rawArgs, ok := m["args"].([]any); ok {
			for _, a := range rawArgs {
				if s, ok := a.(string); ok {
					cfg.Args = append(cfg.Args, s)
				}
			}
		}
		if rawEnv, ok := m["env"].([]any); ok {
			cfg.Env = make(map[string]string, len(rawEnv))
			for _, e := range rawEnv {
				if em, ok := e.(map[string]any); ok {
					if k := strings.TrimSpace(stringField(em, "name")); k != "" {
						cfg.Env[k] = stringField(em, "value")
					}
				}
			}
		} else if rawEnvMap, ok := m["env"].(map[string]any); ok {
			cfg.Env = make(map[string]string, len(rawEnvMap))
			for k, v := range rawEnvMap {
				if s, ok := v.(string); ok {
					cfg.Env[k] = s
				}
			}
		}
		switch typ {
		case "", "stdio":
			if cfg.Command == "" {
				return nil, invalidParams(fmt.Sprintf("mcpServers[%d].command is required for stdio server", i))
			}
		case "http", "sse":
			return nil, invalidParams(fmt.Sprintf("mcpServers[%d] transport %q is not supported (mcpCapabilities.%s=false)", i, typ, typ))
		default:
			return nil, invalidParams(fmt.Sprintf("mcpServers[%d] has unsupported type %q", i, typ))
		}
		out = append(out, cfg)
	}
	return out, nil
}

func parseClientInfo(raw any) ClientInfo {
	m, _ := raw.(map[string]any)
	return ClientInfo{
		Name:    stringField(m, "name"),
		Title:   stringField(m, "title"),
		Version: stringField(m, "version"),
	}
}

func parseClientCapabilities(raw any) ClientCapabilities {
	m, _ := raw.(map[string]any)
	fsMap, _ := m["fs"].(map[string]any)
	return ClientCapabilities{
		FS: ClientFSCapabilities{
			ReadTextFile:  boolField(fsMap, "readTextFile"),
			WriteTextFile: boolField(fsMap, "writeTextFile"),
		},
		Terminal: boolField(m, "terminal"),
	}
}

func acpPermissionModes() []SessionMode {
	out := make([]SessionMode, 0, len(config.PermissionModes))
	for _, mode := range config.PermissionModes {
		out = append(out, SessionMode{
			ID:          mode.Name,
			Name:        capitalizeWord(mode.Name),
			Description: mode.Description,
		})
	}
	return out
}

func acpToolKind(toolName, riskLevel string) string {
	switch strings.ToLower(toolName) {
	case "read_file", "read", "list_dir", "list_files":
		return "read"
	case "write_file", "write", "edit_file", "edit", "apply_patch", "patch":
		return "edit"
	case "delete_file", "remove_file":
		return "delete"
	case "move_file", "rename_file":
		return "move"
	case "grep", "glob", "search", "find_files", "web_search":
		return "search"
	case "run_command", "bash", "shell", "exec", "execute":
		return "execute"
	case "web_fetch", "fetch":
		return "fetch"
	case "update_plan", "think", "todo_write":
		return "think"
	}
	switch strings.ToLower(riskLevel) {
	case "read":
		return "read"
	case "write":
		return "edit"
	case "exec":
		return "execute"
	default:
		return "other"
	}
}

func extractToolLocations(args map[string]any) []ToolCallLocation {
	if len(args) == 0 {
		return nil
	}
	path := cmp.Or(
		stringField(args, "path"),
		stringField(args, "file_path"),
		stringField(args, "target_path"),
		stringField(args, "file"),
	)
	if path == "" {
		return nil
	}
	loc := ToolCallLocation{Path: path}
	for _, key := range []string{"line", "start_line", "offset"} {
		if v, ok := args[key]; ok {
			switch n := v.(type) {
			case float64:
				if n > 0 {
					loc.Line = int(n)
				}
			case int:
				if n > 0 {
					loc.Line = n
				}
			}
			if loc.Line > 0 {
				break
			}
		}
	}
	return []ToolCallLocation{loc}
}

func mapACPStopReason(reason protocol.StopReason) string {
	switch reason {
	case "", "end_turn", "stop", "stop_sequence":
		return "end_turn"
	case "max_tokens", "length", "model_context_window_exceeded":
		return "max_tokens"
	case "max_turns", "cost_limit", "loop_detected":
		return "max_turn_requests"
	case "refusal", "content_filter":
		return "refusal"
	case "cancelled":
		return "cancelled"
	default:
		return "end_turn"
	}
}

func capitalizeWord(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}
