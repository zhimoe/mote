package coding

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

type lspObject = map[string]any
type language struct {
	id      string
	command []string
}

var languages = map[string]language{
	".go":   {"go", []string{"gopls", "serve"}},
	".py":   {"python", []string{"pyright-langserver", "--stdio"}},
	".ts":   {"typescript", []string{"typescript-language-server", "--stdio"}},
	".tsx":  {"typescriptreact", []string{"typescript-language-server", "--stdio"}},
	".js":   {"javascript", []string{"typescript-language-server", "--stdio"}},
	".jsx":  {"javascriptreact", []string{"typescript-language-server", "--stdio"}},
	".rs":   {"rust", []string{"rust-analyzer"}},
	".c":    {"c", []string{"clangd"}},
	".cpp":  {"cpp", []string{"clangd"}},
	".java": {"java", []string{"jdtls"}},
}

type languageWire struct {
	in  *bufio.Reader
	out io.Writer
}

func (w languageWire) send(msg lspObject) error {
	msg["jsonrpc"] = "2.0"
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w.out, "Content-Length: %d\r\n\r\n%s", len(b), b)
	return err
}

func (w languageWire) read() (lspObject, error) {
	n := -1
	for {
		line, err := w.in.ReadSlice('\n')
		if err != nil {
			return nil, err
		}
		s := strings.TrimSpace(string(line))
		if s == "" {
			break
		}
		k, v, _ := strings.Cut(s, ":")
		if strings.EqualFold(k, "Content-Length") {
			n, err = strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return nil, err
			}
		}
	}
	if n < 0 || n > 8<<20 {
		return nil, errors.New("invalid LSP frame length")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(w.in, b); err != nil {
		return nil, err
	}
	var m lspObject
	err := json.Unmarshal(b, &m)
	return m, err
}

func fileURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func (w languageWire) handleServerRequest(m lspObject) error {
	method, _ := m["method"].(string)
	if method == "" || m["id"] == nil {
		return nil
	}
	answer := lspObject{"id": m["id"], "error": lspObject{"code": -32601, "message": "unsupported client request"}}
	switch method {
	case "workspace/configuration":
		params, _ := m["params"].(lspObject)
		items, _ := params["items"].([]any)
		answer = lspObject{"id": m["id"], "result": make([]any, len(items))}
	case "client/registerCapability", "client/unregisterCapability", "window/workDoneProgress/create":
		answer = lspObject{"id": m["id"], "result": nil}
	}
	return w.send(answer)
}

func (w languageWire) query(ws, path, text, lang, action string, line, col int) (string, error) {
	uri := fileURI(filepath.Join(ws, path))
	doc := lspObject{"uri": uri}
	if err := w.send(lspObject{"id": 1, "method": "initialize", "params": lspObject{"processId": nil, "rootUri": fileURI(ws), "capabilities": lspObject{"textDocument": lspObject{"publishDiagnostics": lspObject{}}}}}); err != nil {
		return "", err
	}
	for {
		m, err := w.read()
		if err != nil {
			return "", err
		}
		method, _ := m["method"].(string)
		if method != "" {
			if m["id"] != nil {
				if err := w.handleServerRequest(m); err != nil {
					return "", err
				}
			} else if action == "diagnostics" && method == "textDocument/publishDiagnostics" {
				params, _ := m["params"].(lspObject)
				gotURI, _ := params["uri"].(string)
				if sameFileURI(gotURI, uri) {
					return protocol.MarshalJSONString(params["diagnostics"]), nil
				}
			}
			continue
		}
		if m["error"] != nil {
			return "", fmt.Errorf("LSP: %s", protocol.MarshalJSONString(m["error"]))
		}
		switch m["id"] {
		case float64(1):
			if err := w.send(lspObject{"method": "initialized", "params": lspObject{}}); err != nil {
				return "", err
			}
			if err := w.send(lspObject{"method": "textDocument/didOpen", "params": lspObject{"textDocument": lspObject{"uri": uri, "version": 1, "languageId": lang, "text": text}}}); err != nil {
				return "", err
			}
			if action == "diagnostics" {
				continue
			}
			params := lspObject{"textDocument": doc}
			if action != "documentSymbol" {
				params["position"] = lspObject{"line": line - 1, "character": col - 1}
			}
			if action == "references" {
				params["context"] = lspObject{"includeDeclaration": true}
			}
			if err := w.send(lspObject{"id": 2, "method": "textDocument/" + action, "params": params}); err != nil {
				return "", err
			}
		case float64(2):
			return protocol.MarshalJSONString(m["result"]), nil
		}
	}
}

func sameFileURI(a, b string) bool {
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Path, ub.Path)
}

type warmLSPServer struct {
	mu              sync.Mutex
	cmd             *exec.Cmd
	stdin           io.Closer
	wire            languageWire
	nextID          int
	versions        map[string]int
	diagnostics     map[string]any
	pullUnsupported bool
	dead            bool
}

func (s *warmLSPServer) close() {
	if s == nil {
		return
	}
	if s.stdin != nil {
		if err := s.stdin.Close(); err != nil {
			slog.Debug("close warm LSP stdin", "error", err)
		}
	}
	if s.cmd != nil {
		if err := proc.KillGroup(s.cmd); err != nil {
			slog.Debug("kill warm LSP group", "error", err)
		}
		if err := s.cmd.Wait(); err != nil {
			slog.Debug("wait warm LSP process", "error", err)
		}
		proc.ReleaseGroup(s.cmd)
	}
}

// LSPPool manages warm workspace-scoped language server processes per language,
// sending incremental didOpen/didChange updates instead of cold-spawning on every edit.
type LSPPool struct {
	mu      sync.Mutex
	closed  bool
	ws      string
	sb      *sandbox.Sandbox
	servers map[string]*warmLSPServer
}

// Close terminates all warm language server processes in the pool.
func (p *LSPPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	servers := p.servers
	p.servers = nil
	p.mu.Unlock()
	for _, s := range servers {
		s.close()
	}
}

func (p *LSPPool) serverKey(lang language) string {
	return cmp.Or(lang.command[0], lang.id)
}

func (p *LSPPool) getOrStart(ctx context.Context, lang language) (*warmLSPServer, error) {
	key := p.serverKey(lang)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errors.New("LSP pool is closed")
	}
	if existing := p.servers[key]; existing != nil && !existing.dead {
		p.mu.Unlock()
		return existing, nil
	}
	p.mu.Unlock()

	cmd, err := p.sb.Command(context.Background(), lang.command[0], lang.command[1:]...)
	if err != nil {
		return nil, err
	}
	cmd.Dir = p.ws
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		if closeErr := stdin.Close(); closeErr != nil {
			slog.Debug("close LSP stdin on pipe error", "error", closeErr)
		}
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		if closeErr := stdin.Close(); closeErr != nil {
			slog.Debug("close LSP stdin on start error", "error", closeErr)
		}
		return nil, err
	}
	if err := proc.AttachGroup(cmd); err != nil {
		if closeErr := stdin.Close(); closeErr != nil {
			slog.Debug("close LSP stdin on attach error", "error", closeErr)
		}
		if killErr := proc.KillGroup(cmd); killErr != nil {
			slog.Debug("kill LSP group on attach error", "error", killErr)
		}
		if waitErr := cmd.Wait(); waitErr != nil {
			slog.Debug("wait LSP on attach error", "error", waitErr)
		}
		proc.ReleaseGroup(cmd)
		return nil, err
	}

	srv := &warmLSPServer{
		cmd:         cmd,
		stdin:       stdin,
		wire:        languageWire{in: bufio.NewReader(stdout), out: stdin},
		nextID:      2,
		versions:    make(map[string]int),
		diagnostics: make(map[string]any),
	}

	// Perform initial LSP handshake under ctx cancellation guard.
	initErr := srv.withContextAbort(ctx, func() error {
		if err := srv.wire.send(lspObject{
			"id":     1,
			"method": "initialize",
			"params": lspObject{
				"processId": nil,
				"rootUri":   fileURI(p.ws),
				"capabilities": lspObject{
					"textDocument": lspObject{
						"publishDiagnostics": lspObject{},
						"diagnostic":         lspObject{},
					},
				},
			},
		}); err != nil {
			return err
		}
		for {
			m, err := srv.wire.read()
			if err != nil {
				return err
			}
			if method, _ := m["method"].(string); method != "" {
				if err := srv.wire.handleServerRequest(m); err != nil {
					return err
				}
				continue
			}
			if m["error"] != nil {
				return fmt.Errorf("LSP initialize: %s", protocol.MarshalJSONString(m["error"]))
			}
			if m["id"] == float64(1) {
				return srv.wire.send(lspObject{"method": "initialized", "params": lspObject{}})
			}
		}
	})
	if initErr != nil {
		srv.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, initErr
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		srv.close()
		return nil, errors.New("LSP pool is closed")
	}
	if p.servers == nil {
		p.servers = make(map[string]*warmLSPServer)
	}
	if raced := p.servers[key]; raced != nil && !raced.dead {
		p.mu.Unlock()
		srv.close()
		return raced, nil
	}
	p.servers[key] = srv
	p.mu.Unlock()
	return srv, nil
}

func (p *LSPPool) evict(lang language, srv *warmLSPServer) {
	key := p.serverKey(lang)
	p.mu.Lock()
	if p.servers[key] == srv {
		delete(p.servers, key)
	}
	p.mu.Unlock()
	srv.dead = true
	srv.close()
}

func (s *warmLSPServer) withContextAbort(ctx context.Context, fn func() error) error {
	stop := context.AfterFunc(ctx, func() {
		s.dead = true
		if s.stdin != nil {
			if err := s.stdin.Close(); err != nil {
				slog.Debug("close LSP stdin on cancel", "error", err)
			}
		}
		if s.cmd != nil {
			if err := proc.KillGroup(s.cmd); err != nil {
				slog.Debug("kill LSP group on cancel", "error", err)
			}
		}
	})
	defer stop()
	return fn()
}

func (s *warmLSPServer) queryLocked(ctx context.Context, ws, path, text, langID, action string, line, col int) (string, error) {
	uri := fileURI(filepath.Join(ws, path))
	returnVal := ""
	err := s.withContextAbort(ctx, func() error {
		ver := s.versions[uri]
		if ver == 0 {
			ver = 1
			s.versions[uri] = ver
			if err := s.wire.send(lspObject{
				"method": "textDocument/didOpen",
				"params": lspObject{"textDocument": lspObject{"uri": uri, "languageId": langID, "version": ver, "text": text}},
			}); err != nil {
				return err
			}
		} else {
			ver++
			s.versions[uri] = ver
			delete(s.diagnostics, uri)
			if err := s.wire.send(lspObject{
				"method": "textDocument/didChange",
				"params": lspObject{
					"textDocument":   lspObject{"uri": uri, "version": ver},
					"contentChanges": []lspObject{{"text": text}},
				},
			}); err != nil {
				return err
			}
		}

		if action == "diagnostics" {
			if !s.pullUnsupported {
				reqID := s.nextID
				s.nextID++
				if err := s.wire.send(lspObject{
					"id":     reqID,
					"method": "textDocument/diagnostic",
					"params": lspObject{"textDocument": lspObject{"uri": uri}},
				}); err != nil {
					return err
				}
				for {
					m, err := s.wire.read()
					if err != nil {
						return err
					}
					if method, _ := m["method"].(string); method != "" {
						if m["id"] != nil {
							if err := s.wire.handleServerRequest(m); err != nil {
								return err
							}
						} else if method == "textDocument/publishDiagnostics" {
							params, _ := m["params"].(lspObject)
							if gotURI, _ := params["uri"].(string); gotURI != "" {
								s.diagnostics[gotURI] = params["diagnostics"]
							}
						}
						continue
					}
					if m["id"] == float64(reqID) {
						if errObj, ok := m["error"].(lspObject); ok {
							if code, _ := errObj["code"].(float64); int(code) == -32601 {
								s.pullUnsupported = true
								break
							}
							return fmt.Errorf("LSP: %s", protocol.MarshalJSONString(errObj))
						}
						if resObj, ok := m["result"].(lspObject); ok && resObj["items"] != nil {
							returnVal = protocol.MarshalJSONString(resObj["items"])
							return nil
						}
						returnVal = protocol.MarshalJSONString(m["result"])
						return nil
					}
				}
			}
			for u, diags := range s.diagnostics {
				if sameFileURI(u, uri) {
					returnVal = protocol.MarshalJSONString(diags)
					return nil
				}
			}
			for {
				m, err := s.wire.read()
				if err != nil {
					return err
				}
				method, _ := m["method"].(string)
				if method != "" {
					if m["id"] != nil {
						if err := s.wire.handleServerRequest(m); err != nil {
							return err
						}
					} else if method == "textDocument/publishDiagnostics" {
						params, _ := m["params"].(lspObject)
						gotURI, _ := params["uri"].(string)
						if gotURI != "" {
							s.diagnostics[gotURI] = params["diagnostics"]
						}
						if sameFileURI(gotURI, uri) {
							returnVal = protocol.MarshalJSONString(params["diagnostics"])
							return nil
						}
					}
				}
			}
		}

		reqID := s.nextID
		s.nextID++
		params := lspObject{"textDocument": lspObject{"uri": uri}}
		if action != "documentSymbol" {
			params["position"] = lspObject{"line": line - 1, "character": col - 1}
		}
		if action == "references" {
			params["context"] = lspObject{"includeDeclaration": true}
		}
		if err := s.wire.send(lspObject{"id": reqID, "method": "textDocument/" + action, "params": params}); err != nil {
			return err
		}
		for {
			m, err := s.wire.read()
			if err != nil {
				return err
			}
			if method, _ := m["method"].(string); method != "" {
				if m["id"] != nil {
					if err := s.wire.handleServerRequest(m); err != nil {
						return err
					}
				} else if method == "textDocument/publishDiagnostics" {
					p, _ := m["params"].(lspObject)
					if gotURI, _ := p["uri"].(string); gotURI != "" {
						s.diagnostics[gotURI] = p["diagnostics"]
					}
				}
				continue
			}
			if m["id"] == float64(reqID) {
				if m["error"] != nil {
					return fmt.Errorf("LSP: %s", protocol.MarshalJSONString(m["error"]))
				}
				returnVal = protocol.MarshalJSONString(m["result"])
				return nil
			}
		}
	})
	return returnVal, err
}

func (p *LSPPool) query(ctx context.Context, path, text string, lang language, action string, line, col int) (string, error) {
	for attempt := range 2 {
		srv, err := p.getOrStart(ctx, lang)
		if err != nil {
			return "", err
		}
		srv.mu.Lock()
		if srv.dead {
			srv.mu.Unlock()
			continue
		}
		out, qErr := srv.queryLocked(ctx, p.ws, path, text, lang.id, action, line, col)
		dead := srv.dead
		srv.mu.Unlock()
		if qErr == nil {
			return out, nil
		}
		if dead || errors.Is(qErr, io.EOF) || errors.Is(qErr, io.ErrClosedPipe) {
			p.evict(lang, srv)
			if ctx.Err() == nil && attempt == 0 {
				continue
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", qErr
	}
	return "", errors.New("language server unavailable")
}

// RegisterLSP registers the lsp tool using a warm workspace-scoped server pool.
func RegisterLSP(reg *tools.Registry, ws string, sb *sandbox.Sandbox, allow func(context.Context, string) bool) func(context.Context, string) string {
	diagFn, _ := RegisterLSPPool(reg, ws, sb, allow)
	return diagFn
}

// RegisterLSPPool registers the lsp tool and returns both the post-edit
// diagnostics callback and the managed warm server pool for shutdown cleanup.
func RegisterLSPPool(reg *tools.Registry, ws string, sb *sandbox.Sandbox, allow func(context.Context, string) bool) (func(context.Context, string) string, *LSPPool) {
	pool := &LSPPool{ws: ws, sb: sb, servers: make(map[string]*warmLSPServer)}
	actions := []string{"definition", "implementation", "references", "hover", "documentSymbol", "diagnostics", "prepareCallHierarchy"}
	execute := func(ctx context.Context, args map[string]any) (string, error) {
		action := stringArg(args, "action")
		if !slices.Contains(actions, action) {
			return "", errors.New("unsupported LSP action")
		}
		path, err := workspace.Relative(ws, stringArg(args, "path"))
		if err != nil {
			return "", err
		}
		if allow != nil && !allow(ctx, path) {
			return "", os.ErrPermission
		}
		lang, ok := languages[filepath.Ext(path)]
		if !ok {
			return "", errors.New("no language server configured for extension")
		}
		root, err := os.OpenRoot(ws)
		if err != nil {
			return "", err
		}
		defer func() {
			if err := root.Close(); err != nil {
				slog.Debug("failed to close root")
			}
		}()
		img, err := workspace.ReadLimited(root, path, 2<<20)
		if err != nil {
			return "", err
		}
		if !img.Exists {
			return "", os.ErrNotExist
		}
		if _, err := exec.LookPath(lang.command[0]); err != nil {
			return "", fmt.Errorf("language server %q not installed", lang.command[0])
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return pool.query(ctx, path, string(img.Data), lang, action, max(1, intArg(args, "line", 1)), max(1, intArg(args, "column", 1)))
	}
	reg.MustRegister(&tools.FuncTool{
		ToolName:   "lsp",
		ToolDesc:   "Query an installed language server for a workspace file. Positions are 1-based, column counts UTF-16 units.",
		Risk:       protocol.RiskRead,
		IsTainted:  true,
		ExecuteFn:  execute,
		ToolParams: lspObject{"type": "object", "required": []string{"path", "action"}, "properties": lspObject{"path": lspObject{"type": "string"}, "action": lspObject{"type": "string", "enum": actions}, "line": lspObject{"type": "integer"}, "column": lspObject{"type": "integer"}}},
	})
	diagFn := func(ctx context.Context, path string) string {
		lang, ok := languages[filepath.Ext(path)]
		if !ok {
			return ""
		}
		if _, err := exec.LookPath(lang.command[0]); err != nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		result, err := execute(ctx, lspObject{"path": path, "action": "diagnostics"})
		if err != nil {
			return ""
		}
		trimmed := strings.TrimSpace(result)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			return ""
		}
		return "\nDiagnostics: " + trimmed
	}
	return diagFn, pool
}
