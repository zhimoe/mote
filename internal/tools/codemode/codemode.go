package codemode

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

// ToolInvoker executes an inner tool call through the engine's policy/approval/audit gate.
type ToolInvoker func(ctx context.Context, toolName string, args map[string]any) (string, error)

// Register registers the `codemode` tool powered by a fresh sandboxed MoeJS runtime.
func Register(reg *tools.Registry, invoker ToolInvoker, memoryLimitMB int64) {
	if memoryLimitMB <= 0 {
		memoryLimitMB = 64
	}
	reg.MustRegister(&tools.FuncTool{
		ToolName:      "codemode",
		PromptSnippet: "Run sandboxed JavaScript/TypeScript to chain tool calls", PromptGuidelines: []string{"Use codemode to batch many tool calls in one step; callTool(name, args) is synchronous."},
		ToolDesc: "Execute a sandboxed JavaScript/TypeScript function body in MoeJS to chain multiple tool calls in one step. callTool(name, args) is synchronous (do NOT use await, import, or require). Use print(...) or return a value.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code":        map[string]any{"type": "string", "description": "JavaScript or TypeScript code body"},
				"timeout_sec": map[string]any{"type": "integer", "description": "Execution timeout in seconds (default 30)"},
			},
			"required": []string{"code"},
		},
		Risk:      protocol.RiskExec,
		Parallel:  false,
		IsTainted: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			code, _ := args["code"].(string)
			if strings.TrimSpace(code) == "" {
				return "", fmt.Errorf("code is required")
			}
			timeoutSec := 30
			if f, ok := args["timeout_sec"].(float64); ok && f > 0 && f <= 120 {
				timeoutSec = int(f)
			}
			runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
			defer cancel()

			script, err := moejs.CompileFunctionTS("codemode.ts", "", code, moejs.FunctionOptions{})
			if err != nil {
				return "", fmt.Errorf("compile codemode script: %w", err)
			}

			rt := moejs.NewRuntime(moejs.Options{
				MemoryLimit:        memoryLimitMB * 1024 * 1024,
				DisableDynamicCode: true,
			})

			const maxLogBytes = 256 << 10
			var logs []string
			logBytes := 0
			logTruncated := false
			_ = rt.SetGlobal("print", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, fnArgs []moejs.Value) (moejs.Value, error) {
				if logTruncated {
					return moejs.Undefined(), nil
				}
				parts := make([]string, 0, len(fnArgs))
				for _, a := range fnArgs {
					gv, err := rt.ToGo(a)
					if err != nil {
						parts = append(parts, fmt.Sprint(a))
					} else {
						parts = append(parts, fmt.Sprint(gv))
					}
				}
				line := strings.Join(parts, " ")
				if logBytes+len(line) > maxLogBytes {
					rem := max(maxLogBytes-logBytes, 0)
					if rem > 0 {
						logs = append(logs, line[:rem])
					}
					logs = append(logs, "... (codemode print output truncated at 256 KiB)")
					logBytes = maxLogBytes
					logTruncated = true
					return moejs.Undefined(), nil
				}
				logs = append(logs, line)
				logBytes += len(line)
				return moejs.Undefined(), nil
			}))

			_ = rt.SetGlobal("callTool", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, fnArgs []moejs.Value) (moejs.Value, error) {
				if len(fnArgs) < 1 {
					return moejs.Undefined(), fmt.Errorf("callTool(name, args) requires tool name")
				}
				nameGo, err := rt.ToGo(fnArgs[0])
				if err != nil {
					return moejs.Undefined(), err
				}
				toolName := fmt.Sprint(nameGo)
				if toolName == "codemode" {
					return moejs.Undefined(), fmt.Errorf("nested codemode calls are not allowed")
				}
				callArgs := map[string]any{}
				if len(fnArgs) >= 2 {
					if g, err := rt.ToGo(fnArgs[1]); err == nil {
						if m, ok := g.(map[string]any); ok {
							callArgs = m
						}
					}
				}
				out, err := invoker(runCtx, toolName, callArgs)
				if err != nil {
					return moejs.Undefined(), err
				}
				return moejs.String(out), nil
			}))

			var resultVal moejs.Value
			err = rt.RunContext(runCtx, func(r *moejs.Runtime) error {
				fnVal, runErr := r.RunScript(script)
				if runErr != nil {
					return runErr
				}
				v, callErr := r.CallFunction(fnVal, moejs.Undefined())
				resultVal = v
				return callErr
			})
			if err != nil {
				return "", fmt.Errorf("codemode error: %w", err)
			}

			var out strings.Builder
			if len(logs) > 0 {
				out.WriteString(strings.Join(logs, "\n"))
			}
			if resultVal != moejs.Undefined() {
				if b, err := rt.AppendJSON(nil, resultVal); err == nil {
					if out.Len() > 0 {
						out.WriteString("\n")
					}
					out.WriteString("Result: ")
					out.Write(b)
				}
			}
			if out.Len() == 0 {
				return "(codemode completed with no output)", nil
			}
			return out.String(), nil
		},
	})
}
