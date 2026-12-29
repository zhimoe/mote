package plugins

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

// PluginInfo describes a loaded MoeJS plugin.
type PluginInfo struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Tools    []string `json:"tools"`
	Hooks    []string `json:"hooks"`
	Commands []string `json:"commands"`
	Error    string   `json:"error,omitempty"`
}

// SlashCommand is a command registered by a plugin.
type SlashCommand struct {
	Name        string
	Description string
	Plugin      string
	handler     moejs.Value
	rt          *moejs.Runtime
	mu          *sync.Mutex
	timeout     time.Duration
}

// Execute invokes the plugin slash command with user args.
func (c *SlashCommand) Execute(ctx context.Context, arg string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	runCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var out string
	err := c.rt.RunContext(runCtx, func(r *moejs.Runtime) error {
		v, err := r.CallFunction(c.handler, moejs.Undefined(), moejs.String(arg))
		if err != nil {
			return err
		}
		if v != moejs.Undefined() {
			gv, err := r.ToGo(v)
			if err != nil {
				return err
			}
			out = fmt.Sprint(gv)
		}
		return nil
	})
	return out, err
}

type hookEntry struct {
	plugin string
	event  string
	fn     moejs.Value
	rt     *moejs.Runtime
	mu     *sync.Mutex
}

type loadedPlugin struct {
	info  PluginInfo
	tools []*tools.FuncTool
	rt    *moejs.Runtime
	mu    sync.Mutex
}

// Manager loads, runs, and hot-reloads sandboxed JS/TS plugins via MoeJS.
type Manager struct {
	mu        sync.RWMutex
	cfg       config.PluginsConfig
	registry  *tools.Registry
	workspace string
	trusted   bool
	plugins   map[string]*loadedPlugin
	hooks     map[string][]*hookEntry
	cmdHooks  map[string][]commandHookEntry
	commands  map[string]*SlashCommand
	onLog     func(plugin, msg string)
}

func NewManager(cfg config.PluginsConfig, reg *tools.Registry, workspace string, trusted bool, onLog func(plugin, msg string)) *Manager {
	return &Manager{
		cfg:       cfg,
		registry:  reg,
		workspace: workspace,
		trusted:   trusted,
		plugins:   make(map[string]*loadedPlugin),
		hooks:     make(map[string][]*hookEntry),
		cmdHooks:  make(map[string][]commandHookEntry),
		commands:  make(map[string]*SlashCommand),
		onLog:     onLog,
	}
}

// LoadAll discovers and loads all .js/.ts plugins from global and (if trusted) workspace dirs.
func (m *Manager) LoadAll() []PluginInfo {
	if !m.cfg.Enabled {
		return nil
	}
	dirs := []string{filepath.Join(config.ConfigDir(), "plugins")}
	if m.trusted && m.workspace != "" {
		dirs = append(dirs, filepath.Join(m.workspace, ".mote", "plugins"))
	}
	for _, d := range m.cfg.Dirs {
		expanded := config.ExpandHome(d)
		if !m.trusted {
			if !filepath.IsAbs(expanded) {
				continue
			}
			if m.workspace != "" {
				if absWS, err := filepath.Abs(m.workspace); err == nil {
					if rel, relErr := filepath.Rel(absWS, filepath.Clean(expanded)); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						continue
					}
				}
			}
		}
		dirs = append(dirs, expanded)
	}

	var results []PluginInfo
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			results = append(results, PluginInfo{Path: dir, Error: err.Error()})
		}
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext != ".js" && ext != ".ts" {
				continue
			}
			p := filepath.Join(dir, e.Name())
			info := m.LoadFile(p)
			results = append(results, info)
		}
	}
	cmdEntries, cmdInfos := m.loadCommandHooks()
	if len(cmdEntries) > 0 {
		m.mu.Lock()
		for _, entry := range cmdEntries {
			m.cmdHooks[entry.event] = append(m.cmdHooks[entry.event], entry)
		}
		m.mu.Unlock()
	}
	results = append(results, cmdInfos...)
	return results
}

// LoadFile compiles and initializes a single .js or .ts plugin in an isolated MoeJS runtime.
func (m *Manager) LoadFile(path string) PluginInfo {
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	const maxPluginBytes = 2 << 20
	info, err := os.Stat(path)
	if err != nil {
		return PluginInfo{Name: name, Path: path, Error: err.Error()}
	}
	if info.Size() > maxPluginBytes {
		return PluginInfo{Name: name, Path: path, Error: fmt.Sprintf("plugin file exceeds %d bytes limit", maxPluginBytes)}
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return PluginInfo{Name: name, Path: path, Error: err.Error()}
	}
	return m.LoadSource(name, path, string(src))
}

// LoadSource compiles and initializes JS/TS plugin source code in a sandboxed MoeJS runtime.
func (m *Manager) LoadSource(name, path, source string) PluginInfo {
	memLimit := cmp.Or(m.cfg.MemoryLimitMB, int64(64)) * 1024 * 1024
	timeout := time.Duration(cmp.Or(m.cfg.TimeoutSec, 30)) * time.Second

	isTS := strings.HasSuffix(strings.ToLower(path), ".ts")
	var (
		script *moejs.Script
		err    error
	)
	if isTS {
		script, err = moejs.CompileFunctionTS(name, "", source, moejs.FunctionOptions{})
	} else {
		script, err = moejs.CompileScript(name, source)
	}
	if err != nil {
		return PluginInfo{Name: name, Path: path, Error: fmt.Sprintf("compile: %v", err)}
	}

	rt := moejs.NewRuntime(moejs.Options{
		MemoryLimit:        memLimit,
		DisableDynamicCode: true,
	})
	lp := &loadedPlugin{
		info: PluginInfo{Name: name, Path: path},
		rt:   rt,
	}

	var (
		regTools []*tools.FuncTool
		regHooks []*hookEntry
		regCmds  []*SlashCommand
	)

	moteAPI := map[string]any{
		"log": moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			parts := make([]string, 0, len(args))
			for _, a := range args {
				if g, err := rt.ToGo(a); err == nil {
					parts = append(parts, fmt.Sprint(g))
				}
			}
			if m.onLog != nil {
				m.onLog(name, strings.Join(parts, " "))
			}
			return moejs.Undefined(), nil
		}),
		"registerTool": moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if len(args) < 1 {
				return moejs.Undefined(), fmt.Errorf("registerTool requires a definition object")
			}
			defObj := args[0]
			tNameV, _ := rt.Get(defObj, "name")
			tDescV, _ := rt.Get(defObj, "description")
			tRiskV, _ := rt.Get(defObj, "riskLevel")
			tParamsV, _ := rt.Get(defObj, "parameters")
			tExecV, _ := rt.Get(defObj, "execute")

			tNameGo, _ := rt.ToGo(tNameV)
			tDescGo, _ := rt.ToGo(tDescV)
			tRiskGo, _ := rt.ToGo(tRiskV)
			tName := strings.TrimSpace(fmt.Sprint(tNameGo))
			if tName == "" || tName == "<nil>" {
				return moejs.Undefined(), fmt.Errorf("plugin tool missing name")
			}
			params := map[string]any{"type": "object", "properties": map[string]any{}}
			if tParamsV != moejs.Undefined() {
				if g, err := rt.ToGo(tParamsV); err == nil {
					if pm, ok := g.(map[string]any); ok {
						params = pm
					}
				}
			}
			risk := protocol.RiskExec
			if s, ok := tRiskGo.(string); ok && s != "" {
				risk = s
			}
			if risk != protocol.RiskRead && risk != protocol.RiskWrite && risk != protocol.RiskExec {
				return moejs.Undefined(), fmt.Errorf("invalid tool risk: %s", risk)
			}
			if strings.HasPrefix(tName, "mcp__") {
				return moejs.Undefined(), fmt.Errorf("reserved MCP tool prefix")
			}
			ft := &tools.FuncTool{
				ToolName:   tName,
				ToolDesc:   fmt.Sprintf("[Plugin:%s] %s", name, fmt.Sprint(tDescGo)),
				ToolParams: params,
				Risk:       risk,
				Parallel:   false,
				IsTainted:  true,
				IsEgress:   true,
				ExecuteFn: func(ctx context.Context, callArgs map[string]any) (string, error) {
					lp.mu.Lock()
					defer lp.mu.Unlock()
					runCtx, cancel := context.WithTimeout(ctx, timeout)
					defer cancel()
					var result string
					err := lp.rt.RunContext(runCtx, func(r *moejs.Runtime) error {
						jsArg, err := r.FromGo(callArgs)
						if err != nil {
							return err
						}
						v, err := r.CallFunction(tExecV, moejs.Undefined(), jsArg)
						if err != nil {
							return err
						}
						if v == moejs.Undefined() {
							return nil
						}
						if b, err := r.AppendJSON(nil, v); err == nil {
							// Strip quotes if plain string.
							if g, err := r.ToGo(v); err == nil {
								if s, ok := g.(string); ok {
									result = s
									return nil
								}
							}
							result = string(b)
						}
						return nil
					})
					return result, err
				},
			}
			regTools = append(regTools, ft)
			lp.info.Tools = append(lp.info.Tools, tName)
			return moejs.Undefined(), nil
		}),
		"on": moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if len(args) < 2 {
				return moejs.Undefined(), fmt.Errorf("mote.on(event, handler) requires 2 arguments")
			}
			evGo, _ := rt.ToGo(args[0])
			evName := fmt.Sprint(evGo)
			regHooks = append(regHooks, &hookEntry{
				plugin: name,
				event:  evName,
				fn:     args[1],
				rt:     rt,
				mu:     &lp.mu,
			})
			lp.info.Hooks = append(lp.info.Hooks, evName)
			return moejs.Undefined(), nil
		}),
		"registerCommand": moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if len(args) < 1 {
				return moejs.Undefined(), fmt.Errorf("registerCommand requires an object")
			}
			cNameV, _ := rt.Get(args[0], "name")
			cDescV, _ := rt.Get(args[0], "description")
			cHandlerV, _ := rt.Get(args[0], "handler")
			cNameGo, _ := rt.ToGo(cNameV)
			cDescGo, _ := rt.ToGo(cDescV)
			cName := strings.TrimPrefix(strings.TrimSpace(fmt.Sprint(cNameGo)), "/")
			if cName == "" || cName == "<nil>" {
				return moejs.Undefined(), fmt.Errorf("command missing name")
			}
			regCmds = append(regCmds, &SlashCommand{
				Name:        cName,
				Description: fmt.Sprint(cDescGo),
				Plugin:      name,
				handler:     cHandlerV,
				rt:          rt,
				mu:          &lp.mu,
				timeout:     timeout,
			})
			lp.info.Commands = append(lp.info.Commands, cName)
			return moejs.Undefined(), nil
		}),
	}

	if err := rt.SetGlobal("mote", moteAPI); err != nil {
		lp.info.Error = err.Error()
		return lp.info
	}

	initCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := rt.RunContext(initCtx, func(r *moejs.Runtime) error {
		v, err := r.RunScript(script)
		if err != nil {
			return err
		}
		if isTS {
			_, err = r.CallFunction(v, moejs.Undefined())
		}
		return err
	}); err != nil {
		lp.info.Error = fmt.Sprintf("init: %v", err)
		return lp.info
	}

	// Commit registrations atomically.
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.plugins[name] != nil {
		return PluginInfo{Name: name, Path: path, Error: "duplicate plugin name"}
	}
	seen := map[string]bool{}
	for _, c := range regCmds {
		if m.commands[c.Name] != nil || seen[c.Name] {
			return PluginInfo{Name: name, Path: path, Error: "duplicate plugin command " + c.Name}
		}
		seen[c.Name] = true
	}
	if err := m.registry.ReplaceExtensions(nil, regTools, false); err != nil {
		return PluginInfo{Name: name, Path: path, Error: err.Error()}
	}
	lp.tools = regTools
	m.plugins[name] = lp
	for _, h := range regHooks {
		m.hooks[h.event] = append(m.hooks[h.event], h)
	}
	for _, c := range regCmds {
		m.commands[c.Name] = c
	}
	return lp.info
}

// RunHooks invokes all plugin and command hooks registered for eventName.
// If a hook returns {block: true, reason: "..."}, blocked=true is returned.
func (m *Manager) RunHooks(ctx context.Context, eventName string, payload map[string]any) (blocked bool, reason string) {
	out := m.runHooksOutcome(ctx, eventName, payload)
	return out.Blocked, out.Reason
}

// RunHooksDetailed invokes all MoeJS plugin hooks and declarative command hooks
// for eventName, returning blocking/continuation decisions, rewritten tool args,
// and additional feedback context.
func (m *Manager) RunHooksDetailed(ctx context.Context, eventName string, payload map[string]any) (
	blocked, cont bool, reason string, updatedArgs map[string]any, additionalCtx string,
) {
	out := m.runHooksOutcome(ctx, eventName, payload)
	return out.Blocked, out.Continue, out.Reason, out.UpdatedArgs, out.AdditionalContext
}

func (m *Manager) runHooksOutcome(ctx context.Context, eventName string, payload map[string]any) HookOutcome {
	m.mu.RLock()
	entries := slices.Clone(m.hooks[eventName])
	cmdEntries := slices.Clone(m.cmdHooks[eventName])
	ws := m.workspace
	m.mu.RUnlock()

	var mergedArgs map[string]any
	var extraCtx []string
	var cont bool
	var contReason string

	timeout := time.Duration(cmp.Or(m.cfg.TimeoutSec, 30)) * time.Second
	for _, h := range entries {
		h.mu.Lock()
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		var res map[string]any
		hookErr := h.rt.RunContext(runCtx, func(r *moejs.Runtime) error {
			arg, err := r.FromGo(payload)
			if err != nil {
				return err
			}
			v, err := r.CallFunction(h.fn, moejs.Undefined(), arg)
			if err != nil || v == moejs.Undefined() {
				return err
			}
			if g, err := r.ToGo(v); err == nil {
				if mp, ok := g.(map[string]any); ok {
					res = mp
				}
			}
			return nil
		})
		cancel()
		h.mu.Unlock()
		if hookErr != nil {
			slog.Warn("plugin hook failed", "plugin", h.plugin, "event", eventName)
			if eventName == "before_tool" || eventName == "user_prompt" {
				return HookOutcome{Blocked: true, Reason: fmt.Sprintf("%s hook failed in plugin %s", eventName, h.plugin)}
			}
			continue
		}
		if res != nil {
			if b, _ := res["block"].(bool); b {
				msg, _ := res["reason"].(string)
				return HookOutcome{Blocked: true, Reason: cmp.Or(msg, fmt.Sprintf("blocked by plugin %s", h.plugin))}
			}
			if c, _ := res["continue"].(bool); c {
				cont = true
				if msg, _ := res["reason"].(string); msg != "" {
					contReason = msg
				}
			}
			if ua, ok := res["updated_args"].(map[string]any); ok && len(ua) > 0 {
				if mergedArgs == nil {
					mergedArgs = make(map[string]any, len(ua))
				}
				for k, v := range ua {
					mergedArgs[k] = v
				}
			}
			if ac, _ := res["additional_context"].(string); strings.TrimSpace(ac) != "" {
				extraCtx = append(extraCtx, strings.TrimSpace(ac))
			}
		}
	}

	for _, ch := range cmdEntries {
		ho := runSingleCommandHook(ctx, ws, ch, payload)
		if ho.Blocked {
			return ho
		}
		if ho.Continue {
			cont = true
			if ho.Reason != "" {
				contReason = ho.Reason
			}
		}
		if len(ho.UpdatedArgs) > 0 {
			if mergedArgs == nil {
				mergedArgs = make(map[string]any, len(ho.UpdatedArgs))
			}
			for k, v := range ho.UpdatedArgs {
				mergedArgs[k] = v
			}
		}
		if ho.AdditionalContext != "" {
			extraCtx = append(extraCtx, ho.AdditionalContext)
		}
	}

	return HookOutcome{
		Continue:          cont,
		Reason:            contReason,
		UpdatedArgs:       mergedArgs,
		AdditionalContext: strings.Join(extraCtx, "\n"),
	}
}

// Command looks up a plugin-registered slash command by name.
func (m *Manager) Command(name string) (*SlashCommand, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.commands[strings.TrimPrefix(name, "/")]
	return c, ok
}

// UnloadAll removes all plugin-registered tools, hooks, and commands.
func (m *Manager) UnloadAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = m.registry.ReplaceExtensions(m.registeredTools(), nil, false)
	clear(m.plugins)
	clear(m.hooks)
	clear(m.cmdHooks)
	clear(m.commands)
}

func (m *Manager) registeredTools() []*tools.FuncTool {
	var items []*tools.FuncTool
	for _, lp := range m.plugins {
		items = append(items, lp.tools...)
	}
	return items
}

// Reload stages initialization so a broken plugin cannot remove a working guard.
func (m *Manager) Reload() []PluginInfo {
	next := NewManager(m.cfg, tools.NewRegistry(), m.workspace, m.trusted, m.onLog)
	results := next.LoadAll()
	for _, info := range results {
		if info.Error != "" {
			return results
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.registry.ReplaceExtensions(m.registeredTools(), next.registeredTools(), false); err != nil {
		return []PluginInfo{{Error: err.Error()}}
	}
	m.plugins, m.hooks, m.cmdHooks, m.commands = next.plugins, next.hooks, next.cmdHooks, next.commands
	return results
}

// List returns metadata for all loaded plugins.
func (m *Manager) List() []PluginInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]PluginInfo, 0, len(m.plugins))
	for _, lp := range m.plugins {
		out = append(out, lp.info)
	}
	slices.SortFunc(out, func(a, b PluginInfo) int { return cmp.Compare(a.Name, b.Name) })
	return out
}
