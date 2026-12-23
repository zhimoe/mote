package acp

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/version"
)

const (
	maxACPPromptImages    = 4
	maxACPPromptImageSize = 20 << 20
)

type rpcFrame struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id,omitempty"`
	Method  string         `json:"method,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
	Result  any            `json:"result,omitempty"`
	Error   *rpcError      `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Server implements Agent Client Protocol (ACP v1/v2) over stdio JSON-RPC 2.0.
type Server struct {
	rt        *runtime.Runtime
	in        io.Reader
	out       io.Writer
	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[string]chan rpcFrame
	nextID    atomic.Int64
}

func NewServer(rt *runtime.Runtime, in io.Reader, out io.Writer) *Server {
	return &Server{
		rt:      rt,
		in:      in,
		out:     out,
		pending: make(map[string]chan rpcFrame),
	}
}

func (s *Server) send(f rpcFrame) error {
	f.JSONRPC = "2.0"
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = fmt.Fprintln(s.out, string(b))
	return err
}

func (s *Server) callClient(ctx context.Context, method string, params map[string]any) (rpcFrame, error) {
	id := fmt.Sprintf("acp-%d", s.nextID.Add(1))
	ch := make(chan rpcFrame, 1)
	s.pendingMu.Lock()
	s.pending[id] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, id)
		s.pendingMu.Unlock()
	}()
	if err := s.send(rpcFrame{ID: id, Method: method, Params: params}); err != nil {
		return rpcFrame{}, err
	}
	select {
	case <-ctx.Done():
		return rpcFrame{}, ctx.Err()
	case resp := <-ch:
		return resp, nil
	}
}

// Serve runs the ACP stdio loop.
func (s *Server) Serve(ctx context.Context) error {
	conn, cancel := context.WithCancel(ctx)
	defer cancel()
	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	var wg sync.WaitGroup
	for sc.Scan() {
		if ctx.Err() != nil {
			break
		}
		raw := sc.Bytes()
		if len(raw) == 0 {
			continue
		}
		var f rpcFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			_ = s.send(rpcFrame{Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		if f.Method == "" && f.ID != nil {
			key := fmt.Sprint(f.ID)
			s.pendingMu.Lock()
			ch, ok := s.pending[key]
			s.pendingMu.Unlock()
			if ok {
				select {
				case ch <- f:
				default:
				}
			}
			continue
		}
		req := f
		wg.Go(func() { s.handle(conn, req) })
	}
	cancel()
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sc.Err()
}

func (s *Server) handle(ctx context.Context, req rpcFrame) {
	reply := func(res any, err error) {
		if req.ID == nil {
			return
		}
		if err != nil {
			_ = s.send(rpcFrame{ID: req.ID, Error: &rpcError{Code: -32000, Message: err.Error()}})
			return
		}
		_ = s.send(rpcFrame{ID: req.ID, Result: res})
	}
	p := req.Params
	str := func(k string) string {
		v, _ := p[k].(string)
		return v
	}

	switch req.Method {
	case "initialize":
		protoVer := cmp.Or(p["protocolVersion"], any(1))
		reply(map[string]any{
			"protocolVersion": protoVer,
			"agentInfo": map[string]any{
				"name":    "mote",
				"version": version.Version,
			},
			"agentCapabilities": map[string]any{
				"loadSession": true,
				"promptCapabilities": map[string]any{
					"image": true,
				},
			},
		}, nil)

	case "session/new":
		sid := uuid.New().String()
		sess, err := s.rt.EnsureSession(ctx, sid, str("title"), "", "")
		if err != nil {
			reply(nil, err)
			return
		}
		reply(map[string]any{
			"sessionId": sess.ID,
			"modes": map[string]any{
				"currentModeId":  s.rt.Policy.SessionMode(sess.ID),
				"availableModes": acpPermissionModes(),
			},
		}, nil)

	case "session/list":
		sessions, err := s.rt.Store.ListSessions(ctx, 50)
		reply(map[string]any{"sessions": sessions}, err)

	case "session/load", "session/resume":
		sid := cmp.Or(str("sessionId"), str("session_id"))
		sess, msgs, err := s.rt.LoadSession(ctx, sid)
		if err != nil {
			reply(nil, err)
			return
		}

		for _, m := range msgs {
			if m.Role == protocol.RoleAssistant && m.Content != "" {
				_ = s.send(rpcFrame{
					Method: "session/update",
					Params: map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": m.Content},
						},
					},
				})
			}
		}
		reply(map[string]any{"sessionId": sess.ID, "mode": s.rt.Policy.SessionMode(sess.ID)}, nil)

	case "session/set_mode":
		mode := cmp.Or(str("modeId"), str("mode"))
		if mode != "" {
			if _, err := s.rt.SetSessionMode(ctx, str("sessionId"), mode); err != nil {
				reply(nil, err)
				return
			}
		}
		reply(map[string]any{"modeId": s.rt.Policy.SessionMode(str("sessionId"))}, nil)

	case "session/set_config_option":
		opt := str("configId")
		val := str("value")
		if opt == "model" && val != "" {
			if err := s.rt.SwitchSessionModel(str("sessionId"), "", val); err != nil {
				reply(nil, err)
				return
			}
		}
		reply(map[string]any{"ok": true}, nil)

	case "session/cancel":
		sid := cmp.Or(str("sessionId"), str("session_id"))
		s.rt.Engine.Cancel(sid)
		_, _ = s.rt.CancelTurn(ctx, sid, "")
		reply(map[string]any{"ok": true}, nil)

	case "session/prompt":
		sid := cmp.Or(str("sessionId"), str("session_id"))
		promptText, images, promptErr := parseACPPrompt(p["prompt"])
		if promptErr != nil {
			reply(nil, promptErr)
			return
		}
		if strings.TrimSpace(promptText) == "" && len(images) == 0 {
			reply(nil, fmt.Errorf("prompt is required"))
			return
		}
		approvalHook := protocol.ApprovalHookFunc(func(aCtx context.Context, aReq protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
			toolCall := map[string]any{
				"toolCallId": aReq.ID,
				"title":      aReq.ToolName,
				"kind":       aReq.RiskLevel,
				"rawInput":   aReq.Args,
				"diff":       aReq.Diff,
				"reason":     aReq.Reason,
				"provenance": aReq.Provenance,
			}
			if s.rt.Redactor != nil {
				toolCall = s.rt.Redactor.RedactMap(toolCall)
			}
			resp, err := s.callClient(aCtx, "session/request_permission", map[string]any{
				"sessionId": sid,
				"toolCall":  toolCall,
				"options": []map[string]string{
					{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
					{"optionId": "allow_always", "name": "Allow identical arguments this session", "kind": "allow_always"},
					{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
				},
			})
			if err != nil {
				return protocol.ApprovalDecision{Approved: false, Reason: err.Error()}, err
			}
			m, _ := resp.Result.(map[string]any)
			outcome, _ := m["outcome"].(map[string]any)
			optID, _ := outcome["optionId"].(string)
			switch optID {
			case "allow_once":
				return protocol.ApprovalDecision{Approved: true}, nil
			case "allow_always":
				return protocol.ApprovalDecision{Approved: true, AlwaysAllow: true}, nil
			default:
				return protocol.ApprovalDecision{Approved: false, Reason: "rejected via ACP"}, nil
			}
		})

		outputSchema := engine.SchemaText(p["output_schema"])
		decision, subErr := s.rt.SubmitInput(ctx, runtime.SubmitInput{
			SessionID:    sid,
			Text:         promptText,
			Images:       images,
			OutputSchema: outputSchema,
			Mode:         runtime.SubmitStartOrReject,
		})
		if subErr != nil {
			reply(nil, fmt.Errorf("turn rejected: %s", cmp.Or(decision.Reason, subErr.Error())))
			return
		}
		defer s.rt.FinishTurn(sid, decision.TurnID)
		turnCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		s.rt.AttachTurnCancel(sid, decision.TurnID, cancel)
		trace, err := s.rt.RunTurn(turnCtx, engine.TurnInput{
			SessionID:    sid,
			TurnID:       decision.TurnID,
			Prompt:       promptText,
			Images:       images,
			OutputSchema: outputSchema,
			ApprovalHook: approvalHook,
		}, func(ev protocol.Event) {
			switch ev.Type {
			case protocol.EventTextDelta:
				_ = s.send(rpcFrame{
					Method: "session/update",
					Params: map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": ev.Payload["text"]},
						},
					},
				})
			case protocol.EventThinkingDelta:
				_ = s.send(rpcFrame{
					Method: "session/update",
					Params: map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_thought_chunk",
							"content":       map[string]any{"type": "text", "text": ev.Payload["text"]},
						},
					},
				})
			case protocol.EventToolCallStart:
				_ = s.send(rpcFrame{
					Method: "session/update",
					Params: map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    ev.Payload["call_id"],
							"title":         ev.Payload["tool_name"],
							"status":        "in_progress",
						},
					},
				})
			case protocol.EventToolCallResult:
				status := "completed"
				if isErr, _ := ev.Payload["is_error"].(bool); isErr {
					status = "failed"
				}
				_ = s.send(rpcFrame{
					Method: "session/update",
					Params: map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    ev.Payload["call_id"],
							"status":        status,
						},
					},
				})
			}
		})
		if err != nil {
			reply(nil, err)
			return
		}
		reply(map[string]any{"stopReason": cmp.Or(trace.StopReason, "end_turn")}, nil)

	case "_mote/audit":
		audits, err := s.rt.Store.ListAudit(ctx, str("sessionId"), 100)
		reply(map[string]any{"audit_events": audits}, err)

	case "_mote/rewind":
		n, err := s.rt.Engine.Rewind(ctx, str("sessionId"), str("messageId"))
		reply(map[string]any{"restored_files": n}, err)

	case "_mote/doctor":
		reply(s.rt.Doctor(), nil)

	default:
		reply(nil, fmt.Errorf("unsupported ACP method %q", req.Method))
	}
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
				return "", nil, fmt.Errorf("prompt block %d must be an object", idx+1)
			}
			blockType, _ := m["type"].(string)
			switch blockType {
			case "", "text":
				if t, _ := m["text"].(string); t != "" {
					texts = append(texts, t)
				}
			case "image":
				if len(images) >= maxACPPromptImages {
					return "", nil, fmt.Errorf("at most %d images are supported", maxACPPromptImages)
				}
				mime, _ := m["mimeType"].(string)
				if mime == "" {
					mime, _ = m["mime_type"].(string)
				}
				if !strings.HasPrefix(mime, "image/") || len(mime) == len("image/") {
					return "", nil, fmt.Errorf("image block requires an image/* mimeType")
				}
				data, _ := m["data"].(string)
				data = strings.TrimSpace(data)
				if data == "" {
					return "", nil, fmt.Errorf("image block requires base64 data")
				}
				decoded, err := base64.StdEncoding.DecodeString(data)
				if err != nil {
					return "", nil, fmt.Errorf("image block has invalid base64 data")
				}
				totalBytes += len(decoded)
				if totalBytes > maxACPPromptImageSize {
					return "", nil, fmt.Errorf("image attachments exceed %d MiB", maxACPPromptImageSize>>20)
				}
				images = append(images, protocol.ImageAttachment{
					MIMEType: mime,
					Data:     base64.StdEncoding.EncodeToString(decoded),
				})
			default:
				return "", nil, fmt.Errorf("unsupported ACP prompt content block type %q", blockType)
			}
		}
		return strings.Join(texts, "\n"), images, nil
	default:
		return "", nil, fmt.Errorf("invalid ACP prompt")
	}
}

func acpPermissionModes() []map[string]string {
	out := make([]map[string]string, 0, len(config.PermissionModes))
	for _, mode := range config.PermissionModes {
		name := mode.Name
		if name != "" {
			name = strings.ToUpper(name[:1]) + name[1:]
		}
		out = append(out, map[string]string{"id": mode.Name, "name": name})
	}
	return out
}
