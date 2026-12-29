package codemode

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

type pauseableTimer struct {
	mu        sync.Mutex
	remaining time.Duration
	started   time.Time
	timer     *time.Timer
	paused    bool
	stopped   bool
	onExpire  func()
}

func newPauseableTimer(d time.Duration, onExpire func()) *pauseableTimer {
	p := &pauseableTimer{
		remaining: d,
		started:   time.Now(),
		onExpire:  onExpire,
	}
	p.timer = time.AfterFunc(d, func() {
		p.mu.Lock()
		fire := !p.stopped && !p.paused
		p.mu.Unlock()
		if fire {
			onExpire()
		}
	})
	return p
}

func (p *pauseableTimer) pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.paused {
		return
	}
	p.paused = true
	if p.timer != nil {
		p.timer.Stop()
	}
	p.remaining -= time.Since(p.started)
	if p.remaining < 0 {
		p.remaining = 0
	}
}

func (p *pauseableTimer) resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || !p.paused {
		return
	}
	p.paused = false
	if p.remaining <= 0 {
		p.stopped = true
		p.onExpire()
		return
	}
	p.started = time.Now()
	p.timer = time.AfterFunc(p.remaining, func() {
		p.mu.Lock()
		fire := !p.stopped && !p.paused
		p.mu.Unlock()
		if fire {
			p.onExpire()
		}
	})
}

func (p *pauseableTimer) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	if p.timer != nil {
		p.timer.Stop()
	}
}

// ToolInvoker executes an inner tool call through the engine's policy/approval/audit gate.
type ToolInvoker func(ctx context.Context, toolName string, args map[string]any) (string, error)

// TaintAwareInvoker executes an inner tool call and reports whether its output
// contained untrusted/tainted data so codemode preserves taint framing without
// falsely tainting pure local read-only scripts.
type TaintAwareInvoker func(ctx context.Context, toolName string, args map[string]any) (output string, tainted bool, err error)

// Register registers the `codemode` tool powered by a fresh sandboxed MoeJS runtime.
// Inner calls without explicit taint metadata default to tainted (fail-closed).
func Register(reg *tools.Registry, invoker ToolInvoker, memoryLimitMB int64) {
	RegisterWithTaint(reg, func(ctx context.Context, toolName string, args map[string]any) (string, bool, error) {
		out, err := invoker(ctx, toolName, args)
		return out, err == nil, err
	}, memoryLimitMB)
}

// RegisterWithTaint registers the `codemode` tool with per-call taint propagation.
// The MoeJS sandbox has no direct OS, filesystem, or network access; every inner
// callTool(name, args) goes through the engine's ExecuteToolGate, so codemode's
// effective permissions and taint come strictly from the inner tools invoked.
func RegisterWithTaint(reg *tools.Registry, invoker TaintAwareInvoker, memoryLimitMB int64) {
	if memoryLimitMB <= 0 {
		memoryLimitMB = 64
	}
	reg.MustRegister(&tools.FuncTool{
		ToolName:      "codemode",
		PromptSnippet: "Run sandboxed JavaScript/TypeScript to batch and filter tool calls in one step",
		PromptGuidelines: []string{
			"Use codemode to batch multiple read_file/grep/glob calls and filter or aggregate large results in JS within one turn; callTool(name, args) is synchronous (no await, import, or require).",
		},
		ToolDesc: "Execute a sandboxed JavaScript/TypeScript function body in MoeJS to chain and filter multiple tool calls in one step (e.g. batching read_file/grep/glob lookups and returning only relevant excerpts). Every inner callTool(name, args) is synchronous (do NOT use await, import, or require) and runs through the same permission and taint gate as direct tool calls. Use print(...) or return a value.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code":        map[string]any{"type": "string", "description": "JavaScript or TypeScript code body"},
				"timeout_sec": map[string]any{"type": "integer", "description": "Execution timeout in seconds (default 30)"},
			},
			"required": []string{"code"},
		},
		Risk:      protocol.RiskRead,
		Parallel:  false,
		IsTainted: false,
		OutputFn: func(ctx context.Context, args map[string]any) (tools.Output, error) {
			code, _ := args["code"].(string)
			if strings.TrimSpace(code) == "" {
				return tools.Output{}, fmt.Errorf("code is required")
			}
			timeoutSec := 30
			if f, ok := args["timeout_sec"].(float64); ok && f > 0 && f <= 120 {
				timeoutSec = int(f)
			}
			// Bound JS execution time while pausing the timer during inner callTool
			// invocations (which enforce their own timeouts and may wait on user approval).
			runCtx, cancelRun := context.WithCancelCause(ctx)
			defer cancelRun(nil)
			jsTimer := newPauseableTimer(time.Duration(timeoutSec)*time.Second, func() {
				cancelRun(context.DeadlineExceeded)
			})
			defer jsTimer.stop()

			script, err := moejs.CompileFunctionTS("codemode.ts", "", code, moejs.FunctionOptions{})
			if err != nil {
				return tools.Output{}, fmt.Errorf("compile codemode script: %w", err)
			}

			rt := moejs.NewRuntime(moejs.Options{
				MemoryLimit:        memoryLimitMB * 1024 * 1024,
				DisableDynamicCode: true,
			})

			const maxLogBytes = 256 << 10
			var logs []string
			logBytes := 0
			logTruncated := false
			anyTainted := false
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
					for rem > 0 && !utf8.RuneStart(line[rem]) {
						rem--
					}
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
				jsTimer.pause()
				out, tainted, err := invoker(runCtx, toolName, callArgs)
				jsTimer.resume()
				if tainted {
					anyTainted = true
				}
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
				return tools.Output{Tainted: anyTainted}, fmt.Errorf("codemode error: %w", err)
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
				return tools.Output{Text: "(codemode completed with no output)", Tainted: anyTainted}, nil
			}
			return tools.Output{Text: out.String(), Tainted: anyTainted}, nil
		},
	})
}
