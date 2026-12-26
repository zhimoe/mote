package rpc

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"uuid"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/core/sessionbus"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

type jsonRPCMessage struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id,omitempty"`
	Method  string         `json:"method,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
	Result  any            `json:"result,omitempty"`
	Error   *jsonRPCError  `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Data    any    `json:"data,omitempty"`
	Message string `json:"message"`
}

// Server serves bidirectional JSON-RPC 2.0 over stdio for desktop hosts, Python SDK, and subprocess embedding.
type Server struct {
	rt      *runtime.Runtime
	in      io.Reader
	out     io.Writer
	bus     *sessionbus.Bus
	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan jsonRPCMessage
	nextID    atomic.Int64
}

func NewServer(rt *runtime.Runtime, in io.Reader, out io.Writer) *Server {
	var st store.Store
	if rt != nil {
		st = rt.Store
	}
	return &Server{
		rt:      rt,
		in:      in,
		out:     out,
		bus:     sessionbus.New(context.Background(), st),
		pending: make(map[string]chan jsonRPCMessage),
	}
}

func (s *Server) send(msg jsonRPCMessage) error {
	msg.JSONRPC = "2.0"
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = fmt.Fprintln(s.out, string(b))
	return err
}

func (s *Server) sendEvent(ev protocol.Event) {
	_ = s.send(jsonRPCMessage{
		Method: "event",
		Params: map[string]any{"event": ev},
	})
}

func (s *Server) publishEvent(sid string, ev protocol.Event) protocol.Event {
	published := s.bus.For(sid).Publish(ev)
	s.sendEvent(published)
	return published
}

func (s *Server) callClient(ctx context.Context, method string, params map[string]any) (jsonRPCMessage, error) {
	id := fmt.Sprintf("srv-%d", s.nextID.Add(1))
	ch := make(chan jsonRPCMessage, 1)
	s.pendingMu.Lock()
	s.pending[id] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, id)
		s.pendingMu.Unlock()
	}()

	if err := s.send(jsonRPCMessage{ID: id, Method: method, Params: params}); err != nil {
		return jsonRPCMessage{}, err
	}
	select {
	case <-ctx.Done():
		return jsonRPCMessage{}, ctx.Err()
	case resp := <-ch:
		return resp, nil
	}
}

// Serve runs the stdio JSON-RPC 2.0 loop until EOF or context cancellation.
func (s *Server) Serve(ctx context.Context) error {
	conn, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.bus.Clear()

	if a := s.rt.Auditor; a != nil {
		prevOnEvent := a.OnEvent
		prevOnError := a.OnError
		publishAudit := func(ev protocol.AuditEvent, status string) {
			s.sendEvent(protocol.Event{
				SessionID: ev.SessionID,
				TurnID:    ev.TurnID,
				Timestamp: ev.Timestamp,
				Type:      protocol.EventAudit,
				Payload: map[string]any{
					"id":           ev.ID,
					"category":     ev.Category,
					"action":       ev.Action,
					"outcome":      status,
					"risk_level":   ev.RiskLevel,
					"actor":        ev.Actor,
					"target":       ev.Target,
					"sandbox_mode": ev.SandboxMode,
					"details":      ev.Details,
				},
			})
		}
		a.OnEvent = func(ev protocol.AuditEvent) {
			if prevOnEvent != nil {
				prevOnEvent(ev)
			}
			publishAudit(ev, ev.Outcome)
		}
		a.OnError = func(ev protocol.AuditEvent, err error) {
			if prevOnError != nil {
				prevOnError(ev, err)
			}
			publishAudit(ev, "audit_error")
		}
		defer func() {
			a.OnEvent = prevOnEvent
			a.OnError = prevOnError
		}()
	}

	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var wg sync.WaitGroup
	for scanner.Scan() {
		if ctx.Err() != nil {
			break
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg jsonRPCMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			_ = s.send(jsonRPCMessage{Error: &jsonRPCError{Code: -32700, Message: "parse error: " + err.Error()}})
			continue
		}
		// Response to a server->client callback (approval/ask).
		if msg.Method == "" && msg.ID != nil {
			key := fmt.Sprint(msg.ID)
			s.pendingMu.Lock()
			ch, ok := s.pending[key]
			s.pendingMu.Unlock()
			if ok {
				select {
				case ch <- msg:
				default:
				}
			}
			continue
		}
		// Handle client request concurrently so turn.run can receive approval responses & cancel/steer!
		req := msg
		wg.Go(func() { s.handleRequest(conn, req) })
	}
	cancel()
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return scanner.Err()
}

func (s *Server) handleRequest(ctx context.Context, req jsonRPCMessage) {
	reply := func(res any, err error) {
		if req.ID == nil {
			return
		}
		if err != nil {
			var progress any
			if req.Method == "session.rewind" {
				progress = res
			}
			_ = s.send(jsonRPCMessage{ID: req.ID, Error: &jsonRPCError{Code: -32000, Message: err.Error(), Data: progress}})
			return
		}
		_ = s.send(jsonRPCMessage{ID: req.ID, Result: res})
	}

	p := req.Params
	str := func(k string) string {
		v, _ := p[k].(string)
		return v
	}
	boolParam := func(k string) bool {
		v, _ := p[k].(bool)
		return v
	}
	intParam := func(k string) int {
		switch v := p[k].(type) {
		case float64:
			return int(v)
		case int64:
			return int(v)
		case int:
			return v
		default:
			return 0
		}
	}
	int64Param := func(k string) int64 {
		switch v := p[k].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		case int:
			return int64(v)
		default:
			return 0
		}
	}

	switch req.Method {
	case "initialize", "capabilities":
		reply(s.rt.Capabilities(runtime.CapabilitySurfaceRPC), nil)

	case "models.list":
		if sid := str("session_id"); sid != "" {
			_ = s.rt.HydrateSession(ctx, sid)
		}
		reply(s.rt.ModelsCatalog(str("session_id")), nil)

	case "session.create":
		sess, err := s.rt.EnsureSession(ctx, str("session_id"), str("title"), "", "")
		reply(sess, err)

	case "session.list":
		list, err := s.rt.ListSessionsFiltered(ctx, intParam("limit"), boolParam("include_subagents"))
		reply(map[string]any{"sessions": list}, err)

	case "session.rename":
		sid := str("session_id")
		if err := s.rt.RenameSession(ctx, sid, str("title")); err != nil {
			reply(nil, err)
			return
		}
		sess, err := s.rt.Store.GetSession(ctx, sid)
		reply(map[string]any{"session": sess}, err)

	case "session.delete":
		sid := str("session_id")
		err := s.bus.CloseSession(sid, func() error {
			return s.rt.DeleteSession(ctx, sid)
		})
		reply(map[string]any{"ok": err == nil}, err)

	case "session.mode":
		mode, err := s.rt.SetSessionMode(ctx, str("session_id"), str("mode"))
		reply(map[string]any{"mode": mode}, err)

	case "session.effort":
		level, err := s.rt.SetThinkingLevel(str("session_id"), str("level"))
		reply(map[string]any{"level": level}, err)

	case "session.usage":
		usage, turns, err := s.rt.SessionUsage(ctx, str("session_id"))
		reply(map[string]any{"usage": usage, "turns": turns}, err)

	case "session.search":
		hits, err := s.rt.Store.SearchMessages(ctx, str("query"), intParam("limit"))
		if hits == nil {
			hits = []protocol.SearchHit{}
		}
		reply(map[string]any{"hits": hits}, err)

	case "session.changes":
		snaps, err := s.rt.SessionChanges(ctx, str("session_id"), str("message_id"))
		reply(map[string]any{"changes": snaps}, err)

	case "session.diff":
		diff, err := s.rt.SessionDiff(ctx, str("session_id"), str("message_id"), intParam("max_preview_bytes"))
		reply(diff, err)

	case "session.rewind_preview":
		preview, err := s.rt.PreviewRewind(ctx, str("session_id"), str("message_id"))
		reply(preview, err)

	case "session.export":
		content, err := s.rt.ExportSession(ctx, str("session_id"), str("format"))
		reply(map[string]any{"content": content, "format": cmp.Or(str("format"), "markdown")}, err)

	case "session.history":
		sid := str("session_id")
		broker := s.bus.For(sid)
		broker.Lock()
		msgs, err := s.rt.Store.ListBranch(ctx, sid, "")
		lastSeq := broker.LastSeqLocked()
		draft := broker.DraftLocked()
		if len(msgs) > 0 && msgs[len(msgs)-1].Role == protocol.RoleAssistant {
			draft = ""
		}
		broker.Unlock()
		reply(map[string]any{"messages": msgs, "last_seq": lastSeq, "draft": draft}, err)

	case "session.state":
		sid := str("session_id")
		if _, err := s.rt.Store.GetSession(ctx, sid); err != nil {
			reply(nil, err)
			return
		}
		if err := s.rt.HydrateSession(ctx, sid); err != nil {
			reply(nil, err)
			return
		}
		state := s.bus.For(sid).State()
		prov, model := s.rt.Engine.SessionModel(sid)
		state.Provider = prov
		state.Model = model
		state.ThinkingLevel = s.rt.ThinkingLevel(sid)
		state.Mode = s.rt.Policy.SessionMode(sid)
		if steering, followUp, err := s.rt.ListQueue(ctx, sid); err == nil {
			state.Steering = steering
			state.FollowUp = followUp
			state.PendingQueueCount = len(steering) + len(followUp)
		}
		if traces, err := s.rt.Store.ListTraces(ctx, sid, 1); err == nil && len(traces) > 0 {
			tr := traces[0]
			state.LastTurn = &sessionbus.TurnSummary{TurnID: tr.TurnID, StopReason: tr.StopReason, FinishedAt: tr.FinishedAt, DurationMS: tr.DurationMS}
		}
		if run, err := s.rt.Store.GetTurnRun(ctx, sid, ""); err == nil {
			if run.Status == protocol.TurnRunRunning && !state.Busy {
				run.Status = protocol.TurnRunInterrupted
			}
			state.LatestRun = &run
		}
		reply(state, nil)

	case "session.events":
		sid := str("session_id")
		events, lastSeq, resync := s.bus.For(sid).EventsAfter(ctx, int64Param("from_seq"))
		if events == nil {
			events = []protocol.Event{}
		}
		reply(map[string]any{"events": events, "last_seq": lastSeq, "resync_required": resync}, nil)

	case "goal.status":
		sid := str("session_id")
		if sid == "" {
			reply(nil, errors.New("session_id required"))
			return
		}
		if _, err := s.rt.Store.GetSession(ctx, sid); err != nil {
			reply(nil, err)
			return
		}
		st, ok := s.rt.GoalStatus(sid)
		if !ok {
			reply(nil, errors.New("no goal"))
			return
		}
		reply(st, nil)
	case "goal.stop":
		sid := str("session_id")
		if sid == "" {
			reply(nil, errors.New("session_id required"))
			return
		}
		if _, err := s.rt.Store.GetSession(ctx, sid); err != nil {
			reply(nil, err)
			return
		}
		reply(map[string]any{"stopped": s.rt.StopGoal(sid)}, nil)
	case "goal.run":
		sid := str("session_id")
		if sid == "" {
			reply(nil, errors.New("session_id required"))
			return
		}
		maxCycles := intParam("max_cycles")
		if maxCycles < 0 {
			reply(nil, errors.New("max_cycles must be >= 0"))
			return
		}
		if sess, err := s.rt.Store.GetSession(ctx, sid); err != nil || sess.AgentProfile != "" {
			reply(nil, errors.New("parent session required"))
			return
		}
		broker := s.bus.For(sid)
		id := uuid.New().String()
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		broker.Lock()
		if broker.ClosedLocked() || broker.ActiveTurnLocked() != "" {
			broker.Unlock()
			reply(nil, engine.ErrSessionBusy)
			return
		}
		broker.SetTurnLocked(id, cancel)
		broker.Unlock()
		defer func() {
			broker.Lock()
			if broker.ActiveTurnLocked() == id {
				broker.ClearTurnLocked()
			}
			broker.Unlock()
		}()
		approval, ask := s.interactionHooks(sid, id, broker)
		st, err := s.rt.RunGoal(runCtx, runtime.GoalSpec{ApprovalHook: approval, AskHook: ask, SessionID: sid, Goal: str("goal"), VerifyCommand: str("verify"), MaxCycles: maxCycles}, func(ev protocol.Event) {
			if ev.Type != protocol.EventApprovalRequired && ev.Type != protocol.EventApprovalResolved {
				s.publishEvent(sid, ev)
			}
		})
		reply(st, err)
	case "turn.run":
		sid := str("session_id")
		if sid == "" {
			sid = uuid.New().String()
		}
		images, err := rpcImages(p["images"])
		if err != nil {
			reply(nil, err)
			return
		}
		trace, err := s.runTurnLoop(ctx, sid, str("prompt"), engine.SchemaText(req.Params["output_schema"]), images)
		reply(map[string]any{"session_id": sid, "trace": trace}, err)

	case "turn.steer":
		sid := str("session_id")
		text := cmp.Or(str("instruction"), str("text"))
		item, err := s.rt.QueueSteer(ctx, sid, text)
		if err != nil {
			reply(nil, err)
			return
		}
		s.publishEvent(sid, protocol.Event{SessionID: sid, Type: protocol.EventQueueUpdate, Payload: s.rt.QueueUpdatePayload(ctx, sid)})
		reply(map[string]any{"ok": true, "item": item}, nil)

	case "turn.followup":
		sid := str("session_id")
		text := cmp.Or(str("prompt"), str("text"))
		images, err := rpcImages(p["images"])
		if err != nil {
			reply(nil, err)
			return
		}
		item, err := s.rt.QueueFollowUp(ctx, sid, text, images)
		if err != nil {
			reply(nil, err)
			return
		}
		s.publishEvent(sid, protocol.Event{SessionID: sid, Type: protocol.EventQueueUpdate, Payload: s.rt.QueueUpdatePayload(ctx, sid)})
		reply(map[string]any{"ok": true, "item": item}, nil)

	case "queue.list":
		sid := str("session_id")
		state, err := s.rt.QueueState(ctx, sid)
		if err != nil {
			reply(nil, err)
			return
		}
		reply(map[string]any{"revision": state.Revision, "steering": state.Steering, "followup": state.FollowUp}, nil)

	case "queue.update":
		sid := str("session_id")
		var patch runtime.QueuePatch
		if _, ok := p["text"]; ok {
			text := str("text")
			patch.Text = &text
		}
		if _, ok := p["images"]; ok {
			images, err := rpcImages(p["images"])
			if err != nil {
				reply(nil, err)
				return
			}
			patch.Images = &images
		}
		var expected *int64
		if raw, ok := p["expected_revision"]; ok {
			rev := int64Param("expected_revision")
			if raw != float64(rev) && raw != rev && raw != int(rev) {
				reply(nil, fmt.Errorf("expected_revision must be an integer"))
				return
			}
			expected = &rev
		}
		item, revision, err := s.rt.EditQueue(ctx, sid, str("id"), patch, expected)
		if err != nil {
			reply(nil, err)
			return
		}
		s.publishEvent(sid, protocol.Event{SessionID: sid, Type: protocol.EventQueueUpdate, Payload: s.rt.QueueUpdatePayload(ctx, sid)})
		reply(map[string]any{"item": item, "revision": revision}, nil)

	case "queue.remove":
		sid := str("session_id")
		removed, err := s.rt.RemoveQueued(ctx, sid, str("id"))
		if err == nil && removed {
			s.publishEvent(sid, protocol.Event{SessionID: sid, Type: protocol.EventQueueUpdate, Payload: s.rt.QueueUpdatePayload(ctx, sid)})
		}
		reply(map[string]any{"removed": removed}, err)

	case "queue.clear":
		sid := str("session_id")
		err := s.rt.ClearQueue(ctx, sid)
		if err == nil {
			s.publishEvent(sid, protocol.Event{SessionID: sid, Type: protocol.EventQueueUpdate, Payload: s.rt.QueueUpdatePayload(ctx, sid)})
		}
		reply(map[string]any{"ok": err == nil}, err)

	case "turn.cancel":
		sid := str("session_id")
		ok := false
		if broker := s.bus.Get(sid); broker != nil && broker.Cancel() {
			ok = true
		}
		if s.rt.Engine.Cancel(sid) {
			ok = true
		}
		reply(map[string]any{"cancelled": ok}, nil)

	case "session.compact":
		headID, err := s.rt.Engine.Compact(ctx, str("session_id"), nil)
		reply(map[string]any{"head_event_id": headID}, err)

	case "session.rewind":
		n, err := s.rt.Engine.Rewind(ctx, str("session_id"), str("message_id"))
		reply(map[string]any{"restored_files": n}, err)

	case "session.fork":
		forked, err := s.rt.Engine.Fork(ctx, str("session_id"), str("message_id"), str("title"))
		reply(forked, err)

	case "model.switch":
		err := s.rt.SwitchSessionModel(str("session_id"), str("provider"), str("model"))
		reply(map[string]any{"ok": err == nil}, err)

	case "skills.list":
		reply(map[string]any{"skills": s.rt.ListSkills()}, nil)

	case "mcp.status":
		reply(map[string]any{"servers": s.rt.MCP.Status()}, nil)

	case "mcp.reload":
		reply(map[string]any{"servers": s.rt.MCP.Reload(ctx)}, nil)

	case "plugins.list":
		reply(map[string]any{"plugins": s.rt.Plugins.List()}, nil)

	case "agents.list":
		agents, err := s.rt.ListAgents(ctx, str("session_id"))
		reply(map[string]any{"agents": agents}, err)

	case "agents.report":
		sess, msgs, err := s.rt.AgentReport(ctx, str("session_id"), str("agent_id"))
		reply(map[string]any{"session": sess, "messages": msgs}, err)

	case "agents.steer":
		err := s.rt.SteerAgent(ctx, str("session_id"), str("agent_id"), cmp.Or(str("instruction"), str("text")))
		reply(map[string]any{"ok": err == nil}, err)

	case "agents.stop":
		stopped, err := s.rt.StopAgent(ctx, str("session_id"), str("agent_id"))
		reply(map[string]any{"stopped": stopped}, err)

	case "audit.list":
		limit := intParam("limit")
		if limit <= 0 {
			limit = 100
		}
		audits, err := s.rt.Store.ListAudit(ctx, str("session_id"), limit)
		reply(map[string]any{"audit_events": audits}, err)

	case "doctor":
		reply(s.rt.Doctor(), nil)

	default:
		reply(nil, fmt.Errorf("unknown method %q", req.Method))
	}
}

func (s *Server) runTurnLoop(ctx context.Context, sid, prompt, outputSchema string, images []protocol.ImageAttachment) (protocol.TurnTrace, error) {
	curPrompt := prompt
	curSchema := outputSchema
	curImages := images
	var lastTrace protocol.TurnTrace
	for {
		trace, err := s.runSingleTurn(ctx, sid, curPrompt, curSchema, curImages)
		lastTrace = trace
		if err != nil || ctx.Err() != nil {
			return lastTrace, err
		}
		next, ok, popErr := s.rt.PopFollowUp(ctx, sid)
		if popErr != nil {
			return lastTrace, popErr
		}
		if !ok {
			return lastTrace, nil
		}
		s.publishEvent(sid, protocol.Event{
			SessionID: sid,
			Type:      protocol.EventQueueUpdate,
			Payload:   s.rt.QueueUpdatePayload(ctx, sid),
		})
		curPrompt = next.Text
		curSchema = ""
		curImages = next.Images
	}
}

func (s *Server) runSingleTurn(ctx context.Context, sid, prompt, outputSchema string, images []protocol.ImageAttachment) (protocol.TurnTrace, error) {
	broker := s.bus.For(sid)
	turnID := uuid.New().String()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	broker.Lock()
	if broker.ClosedLocked() {
		broker.Unlock()
		return protocol.TurnTrace{}, errors.New("session closed")
	}
	if broker.ActiveTurnLocked() != "" {
		broker.Unlock()
		return protocol.TurnTrace{}, engine.ErrSessionBusy
	}
	broker.SetTurnLocked(turnID, cancel)
	broker.Unlock()

	defer func() {
		broker.Lock()
		if broker.ActiveTurnLocked() == turnID {
			broker.ClearTurnLocked()
		}
		broker.Unlock()
	}()

	approvalHook, askHook := s.interactionHooks(sid, turnID, broker)
	trace, err := s.rt.RunTurn(runCtx, engine.TurnInput{
		SessionID:    sid,
		TurnID:       turnID,
		OutputSchema: outputSchema,
		Prompt:       prompt,
		Images:       images,
		ApprovalHook: approvalHook,
		AskHook:      askHook,
	}, func(ev protocol.Event) {
		switch ev.Type {
		case protocol.EventApprovalRequired, protocol.EventApprovalResolved:
			return
		}
		published := broker.Publish(ev)
		s.sendEvent(published)
	})
	return trace, err
}

func parseAskClientResult(raw any) protocol.AskResponse {
	m, ok := raw.(map[string]any)
	if !ok {
		return protocol.AskResponse{}
	}
	var resp protocol.AskResponse
	resp.Answer, _ = m["answer"].(string)
	resp.Cancelled, _ = m["cancelled"].(bool)
	if list, ok := m["answers"].([]any); ok && len(list) > 0 {
		b, err := json.Marshal(list)
		if err == nil {
			if err := json.Unmarshal(b, &resp.Answers); err != nil {
				resp.Answers = nil
			}
		}
	}
	return resp
}

func rpcImages(v any) ([]protocol.ImageAttachment, error) {
	raw, _ := v.([]any)
	if len(raw) > 4 {
		return nil, fmt.Errorf("at most 4 images are supported")
	}
	out := make([]protocol.ImageAttachment, 0, len(raw))
	for _, item := range raw {
		m, _ := item.(map[string]any)
		img := protocol.ImageAttachment{}
		img.MIMEType, _ = m["mime_type"].(string)
		img.Data, _ = m["data"].(string)
		img.Path, _ = m["path"].(string)
		if !strings.HasPrefix(img.MIMEType, "image/") || strings.TrimSpace(img.Data) == "" {
			return nil, fmt.Errorf("each image needs image/* mime_type and base64 data")
		}
		if _, err := base64.StdEncoding.DecodeString(img.Data); err != nil {
			return nil, fmt.Errorf("invalid base64 image data: %w", err)
		}
		out = append(out, img)
	}
	return out, nil
}

func (s *Server) interactionHooks(sid, turnID string, broker *sessionbus.Session) (protocol.ApprovalHook, protocol.AskHook) {
	approvalHook := protocol.ApprovalHookFunc(func(aCtx context.Context, aReq protocol.ApprovalRequest) (decision protocol.ApprovalDecision, err error) {
		payload := map[string]any{
			"approval_id": aReq.ID,
			"session_id":  aReq.SessionID,
			"turn_id":     cmp.Or(aReq.TurnID, turnID),
			"tool_name":   aReq.ToolName,
			"risk_level":  aReq.RiskLevel,
			"summary":     aReq.Summary,
			"diff":        aReq.Diff,
			"args":        aReq.Args,
		}
		if s.rt.Redactor != nil {
			payload = s.rt.Redactor.RedactMap(payload)
		}
		pub := broker.PublishPending(aReq.ID, protocol.Event{
			SessionID: sid,
			TurnID:    cmp.Or(aReq.TurnID, turnID),
			Type:      protocol.EventApprovalRequired,
			Payload:   payload,
		})
		s.sendEvent(pub)
		defer func() {
			resolved := broker.ResolvePending(aReq.ID, protocol.Event{
				SessionID: sid,
				TurnID:    cmp.Or(aReq.TurnID, turnID),
				Type:      protocol.EventApprovalResolved,
				Payload: map[string]any{
					"approval_id": aReq.ID,
					"approved":    err == nil && decision.Approved,
					"always":      decision.AlwaysAllow,
				},
			})
			s.sendEvent(resolved)
		}()
		resp, err := s.callClient(aCtx, "approval.request", payload)
		if err != nil {
			return protocol.ApprovalDecision{Approved: false, Reason: err.Error()}, err
		}
		m, _ := resp.Result.(map[string]any)
		approved, _ := m["approved"].(bool)
		always, _ := m["always_allow"].(bool)
		reason, _ := m["reason"].(string)
		return protocol.ApprovalDecision{Approved: approved, AlwaysAllow: always, Reason: reason}, nil
	})

	askHook := protocol.AskHookFunc(func(aCtx context.Context, aReq protocol.AskRequest) (answer protocol.AskResponse, err error) {
		payload := map[string]any{
			"ask_id":      aReq.ID,
			"session_id":  aReq.SessionID,
			"turn_id":     turnID,
			"question":    aReq.Question,
			"options":     aReq.Options,
			"multiple":    aReq.Multiple,
			"allow_other": aReq.AllowOther,
			"questions":   aReq.Questions,
		}
		if s.rt.Redactor != nil {
			payload = s.rt.Redactor.RedactMap(payload)
		}
		pub := broker.PublishPending(aReq.ID, protocol.Event{
			SessionID: sid,
			TurnID:    turnID,
			Type:      protocol.EventAskRequired,
			Payload:   payload,
		})
		s.sendEvent(pub)
		defer func() {
			resolved := broker.ResolvePending(aReq.ID, protocol.Event{
				SessionID: sid,
				TurnID:    turnID,
				Type:      protocol.EventAskResolved,
				Payload: map[string]any{
					"ask_id":    aReq.ID,
					"cancelled": err != nil || answer.Cancelled,
				},
			})
			s.sendEvent(resolved)
		}()
		resp, err := s.callClient(aCtx, "ask.request", payload)
		if err != nil {
			return protocol.AskResponse{Cancelled: true}, err
		}
		if resp.Error != nil {
			return protocol.AskResponse{Cancelled: true}, nil
		}
		return parseAskClientResult(resp.Result), nil
	})

	return approvalHook, askHook
}
