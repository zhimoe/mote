package coding

import (
	"bufio"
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
				answer := lspObject{"id": m["id"], "error": lspObject{"code": -32601, "message": "unsupported client request"}}
				switch method {
				case "workspace/configuration":
					params, _ := m["params"].(lspObject)
					items, _ := params["items"].([]any)
					answer = lspObject{"id": m["id"], "result": make([]any, len(items))}
				case "client/registerCapability", "client/unregisterCapability", "window/workDoneProgress/create":
					answer = lspObject{"id": m["id"], "result": nil}
				}
				if err := w.send(answer); err != nil {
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

func RegisterLSP(reg *tools.Registry, ws string, sb *sandbox.Sandbox, allow func(context.Context, string) bool) func(context.Context, string) string {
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
		cmd, err := sb.Command(ctx, lang.command[0], lang.command[1:]...)
		if err != nil {
			return "", err
		}
		cmd.Dir = ws
		proc.ConfigureGroup(cmd)
		cmd.WaitDelay = time.Second
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return "", err
		}
		defer func() {
			if err := stdin.Close(); err != nil {
				slog.Debug("failed to close stdin")
			}
		}()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return "", err
		}
		if err := cmd.Start(); err != nil {
			return "", err
		}
		defer func() {
			defer proc.ReleaseGroup(cmd)
			if err := proc.KillGroup(cmd); err != nil {
				slog.Debug("language server group cleanup failed")
			}
			if err := cmd.Wait(); err != nil {
				slog.Debug("language server exited after shutdown request")
			}
		}()
		if err := proc.AttachGroup(cmd); err != nil {
			return "", err
		}
		wire := languageWire{bufio.NewReader(stdout), stdin}
		result, err := wire.query(ws, path, string(img.Data), lang.id, action, max(1, intArg(args, "line", 1)), max(1, intArg(args, "column", 1)))
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return result, err
	}
	reg.MustRegister(&tools.FuncTool{ToolName: "lsp", ToolDesc: "Query an installed language server for a workspace file. Positions are 1-based, column counts UTF-16 units.", Risk: protocol.RiskRead, IsTainted: true, ExecuteFn: execute, ToolParams: lspObject{"type": "object", "required": []string{"path", "action"}, "properties": lspObject{"path": lspObject{"type": "string"}, "action": lspObject{"type": "string", "enum": actions}, "line": lspObject{"type": "integer"}, "column": lspObject{"type": "integer"}}}})
	return func(ctx context.Context, path string) string {
		lang, ok := languages[filepath.Ext(path)]
		if !ok {
			return ""
		}
		if _, err := exec.LookPath(lang.command[0]); err != nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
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
}
