package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"uuid"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
)

// Derived operations always go through the underlying tool's full gate.
func (r *Runtime) invoke(ctx context.Context, name string, args map[string]any) (string, error) {
	tc := turnContextFrom(ctx)
	state := engine.CurrentTurn(ctx)
	if state == nil || state.Exhausted() {
		return "", errors.New("no active turn with available budget")
	}
	result, _ := r.Engine.ExecuteToolGate(ctx, tc.sessionID, state.ID, protocol.ToolCall{ID: uuid.New().String(), Name: name, Arguments: args}, tc.readOnly, tc.approvalHook, state.Send)
	if result.IsError {
		return "", errors.New(result.Content)
	}
	return security.StripUntrustedFrame(result.Content), nil
}

var checks = map[string]map[string]string{
	"go.mod":         {"test": "go test ./...", "lint": "go vet ./...", "typecheck": "go build ./...", "format": "go fmt ./..."},
	"Cargo.toml":     {"test": "cargo test", "lint": "cargo clippy", "typecheck": "cargo check", "format": "cargo fmt"},
	"pyproject.toml": {"test": "python -m pytest -q", "lint": "python -m ruff check .", "typecheck": "python -m mypy .", "format": "python -m ruff format ."},
	"package.json":   {"test": "npm test", "lint": "npm run lint", "typecheck": "npm run typecheck", "format": "npm run format"},
}

func projectCheck(ws, kind, manifest string) (string, error) {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := root.Close(); err != nil {
			slog.Debug("failed to close root")
		}
	}()
	for _, file := range []string{"go.mod", "Cargo.toml", "package.json", "pyproject.toml"} {
		if manifest != "" && manifest != file {
			continue
		}
		if info, err := root.Lstat(file); err != nil || !info.Mode().IsRegular() {
			continue
		}
		cmd := checks[file][kind]
		if cmd == "" {
			return "", errors.New("unknown check")
		}
		if file == "package.json" {
			if _, err := root.Stat("pnpm-lock.yaml"); err == nil {
				cmd = strings.Replace(cmd, "npm", "pnpm", 1)
			}
		}
		return cmd, nil
	}
	return "", errors.New("no supported project manifest found")
}

func (r *Runtime) registerProjectCheck() {
	r.Registry.MustRegister(&tools.FuncTool{ToolName: "project_check", ToolDesc: "Run a project check using the detected root manifest. Use failures to repair the code and rerun. Format changes files.", Risk: protocol.RiskExec, ToolParams: map[string]any{"type": "object", "required": []string{"action"}, "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"test", "lint", "typecheck", "format"}}, "manifest": map[string]any{"type": "string", "enum": slices.Sorted(maps.Keys(checks))}}}, ExecuteFn: func(ctx context.Context, a map[string]any) (string, error) {
		kind, _ := a["action"].(string)
		manifest, _ := a["manifest"].(string)
		cmd, err := projectCheck(r.Config.Workspace, kind, manifest)
		if err != nil {
			return "", err
		}
		return r.invoke(ctx, "run_command", map[string]any{"command": cmd, "timeout_sec": 180})
	}})

}

func (r *Runtime) WatchStamp(sid, path string) (string, error) {
	dec, _ := r.Policy.Evaluate(sid, "read_file", protocol.RiskRead, map[string]any{"path": path})
	if !filepath.IsLocal(path) || dec != security.DecisionAllow || security.IsSensitiveWorkspacePath(r.Config.Workspace, path) {
		return "", os.ErrPermission
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := root.Close(); err != nil {
			slog.Debug("failed to close root")
		}
	}()
	info, err := root.Lstat(path)
	if os.IsNotExist(err) {
		return "missing", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", os.ErrInvalid
	}
	return fmt.Sprint(info.ModTime().UnixNano(), info.Size()), nil
}
