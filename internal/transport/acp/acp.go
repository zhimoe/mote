package acp

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/zhimoe/mote/internal/core/runtime"
)

type sessionCancelEntry struct {
	turnID string
	cancel context.CancelFunc
}

// Server implements Agent Client Protocol (ACP v1) over stdio JSON-RPC 2.0,
// with a versioned protocolHandler seam reserving ACP v2 (v2.go) for future use.
type Server struct {
	rt        *runtime.Runtime
	in        io.Reader
	out       io.Writer
	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[string]chan rpcFrame
	nextID    atomic.Int64

	stateMu         sync.RWMutex
	protocolVersion ProtocolVersion
	initialized     bool
	clientInfo      ClientInfo
	clientCaps      ClientCapabilities
	sessionCWD      map[string]string
	sessionCancels  map[string]sessionCancelEntry
	closed          chan struct{}
	closeOnce       sync.Once

	v1 *v1Handler
	v2 *v2Handler // Reserved for future ACP v2 implementation.
}

func NewServer(rt *runtime.Runtime, in io.Reader, out io.Writer) *Server {
	s := &Server{
		rt:              rt,
		in:              in,
		out:             out,
		pending:         make(map[string]chan rpcFrame),
		protocolVersion: ProtocolVersionV1,
		sessionCWD:      make(map[string]string),
		sessionCancels:  make(map[string]sessionCancelEntry),
		closed:          make(chan struct{}),
	}
	s.v1 = newV1Handler(s)
	s.v2 = newV2Handler(s)
	return s
}

func (s *Server) handlerFor(ver ProtocolVersion) protocolHandler {
	switch ver {
	case ProtocolVersionV2:
		return s.v2
	default:
		return s.v1
	}
}

func (s *Server) activeHandler() protocolHandler {
	s.stateMu.RLock()
	ver := s.protocolVersion
	s.stateMu.RUnlock()
	return s.handlerFor(ver)
}

// ProtocolVersion returns the currently negotiated ACP protocol version.
func (s *Server) ProtocolVersion() ProtocolVersion {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.protocolVersion
}

// ClientCapabilities returns the client capabilities negotiated during initialize.
func (s *Server) ClientCapabilities() ClientCapabilities {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.clientCaps
}

func (s *Server) recordInitialize(ver ProtocolVersion, info ClientInfo, caps ClientCapabilities) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.protocolVersion = ver
	s.initialized = true
	s.clientInfo = info
	s.clientCaps = caps
}

func (s *Server) setSessionMeta(sid, cwd string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if cwd != "" {
		s.sessionCWD[sid] = cwd
	}
}

func (s *Server) sessionCWDFor(sid string) string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.sessionCWD[sid]
}

func (s *Server) registerSessionCancel(sid, turnID string, cancel context.CancelFunc) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.sessionCancels[sid] = sessionCancelEntry{turnID: turnID, cancel: cancel}
}

func (s *Server) clearSessionCancel(sid, turnID string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if cur, ok := s.sessionCancels[sid]; ok && cur.turnID == turnID {
		delete(s.sessionCancels, sid)
	}
}

func (s *Server) cancelSession(sid string) {
	s.stateMu.Lock()
	cancel := s.sessionCancels[sid].cancel
	s.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) redactMap(m map[string]any) map[string]any {
	if s.rt != nil && s.rt.Redactor != nil {
		return s.rt.Redactor.RedactMap(m)
	}
	return maps.Clone(m)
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

func (s *Server) notify(f rpcFrame) {
	if err := s.send(f); err != nil {
		slog.Debug("ACP output failed")
	}
}
func (s *Server) sendUpdate(sessionID string, update map[string]any) {
	s.notify(rpcFrame{
		Method: "session/update",
		Params: map[string]any{
			"sessionId": sessionID,
			"update":    update,
		},
	})
}

func (s *Server) replyResult(id, res any) {
	if id == nil {
		return
	}
	s.notify(rpcFrame{ID: id, Result: res})
}

func (s *Server) replyError(id any, err error) {
	if id == nil || err == nil {
		return
	}
	code := errCodeInternal
	msg := err.Error()
	var data any
	if ae, ok := errors.AsType[*acpError](err); ok {
		code = ae.Code
		msg = ae.Message
		data = ae.Data
	}
	s.notify(rpcFrame{ID: id, Error: &rpcError{Code: code, Message: msg, Data: data}})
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
	case <-s.closed:
		return rpcFrame{}, io.EOF
	case resp := <-ch:
		return resp, nil
	}
}

// Serve runs the ACP stdio loop.
func (s *Server) Serve(ctx context.Context) error {
	conn, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.closeOnce.Do(func() { close(s.closed) })
	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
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
			s.notify(rpcFrame{Error: &rpcError{Code: errCodeParse, Message: "parse error"}})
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
				continue
			}
			if f.Result != nil || f.Error != nil {
				// Late or unmatched JSON-RPC response; ignore.
				continue
			}
			s.replyError(f.ID, &acpError{Code: errCodeInvalidRequest, Message: "method is required"})
			continue
		}
		if f.Method == "" {
			continue
		}
		req := f
		if isAsyncACPMethod(req.Method) {
			select {
			case sem <- struct{}{}:
				wg.Go(func() {
					defer func() { <-sem }()
					s.handle(conn, req)
				})
			case <-conn.Done():
			}
		} else {
			// Execute fast state-mutating control methods inline so pipelined
			// requests (e.g. session/set_mode followed by session/prompt) observe
			// strict wire order.
			s.handle(conn, req)
		}
	}
	cancel()
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sc.Err()
}

func isAsyncACPMethod(method string) bool {
	switch method {
	case "session/prompt", "session/load":
		return true
	default:
		return false
	}
}

func (s *Server) handle(ctx context.Context, req rpcFrame) {
	if req.Method == "initialize" {
		s.v1.Handle(ctx, req)
		return
	}
	s.activeHandler().Handle(ctx, req)
}
