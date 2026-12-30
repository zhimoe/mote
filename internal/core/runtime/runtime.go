package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/instructions"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/mcp"
	"github.com/zhimoe/mote/internal/plugins"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/runtimeenv"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/skills"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/tools/browser"
	"github.com/zhimoe/mote/internal/tools/coding"
)

// Options configures Runtime creation.
type Options struct {
	Workspace      string
	ConfigPath     string
	Provider       string
	Model          string
	APIKey         string
	ApprovalMode   string
	SandboxMode    string
	NoNetwork      bool
	InMemoryStore  bool
	TrustProject   bool
	DisableMCP     bool
	DisableTools   bool
	EnableFiles    bool
	MaxUploadBytes int
	HTTPClient     *http.Client
	CustomProvider llm.Provider
	// AutoProvisionEnv prepares the shared Python/Node runtime environment in
	// the background (enabled by serve/TUI/headless entry points).
	AutoProvisionEnv bool
}

type SandboxStatus = sandbox.Status
type FileLimits = config.FileLimits
type PluginInfo = plugins.PluginInfo

// DoctorReport summarizes runtime health and capability checks.
type DoctorReport struct {
	Workspace        string               `json:"workspace"`
	TrustedWorkspace bool                 `json:"trusted_workspace"`
	Provider         string               `json:"provider"`
	Model            string               `json:"model"`
	APIKeyConfigured bool                 `json:"api_key_configured"`
	ApprovalMode     string               `json:"approval_mode"`
	Sandbox          sandbox.Status       `json:"sandbox"`
	BrowserAvailable bool                 `json:"browser_available"`
	BrowserPath      string               `json:"browser_path,omitempty"`
	FileLimits       config.FileLimits    `json:"file_limits"`
	FilesEnabled     bool                 `json:"files_enabled"`
	ActiveTools      int                  `json:"active_tools"`
	DeferredTools    int                  `json:"deferred_tools"`
	SkillsCount      int                  `json:"skills_count"`
	Plugins          []plugins.PluginInfo `json:"plugins,omitempty"`
	MCPServers       []mcp.ServerStatus   `json:"mcp_servers,omitempty"`
}

// Runtime owns all wired Mote subsystems for a workspace/process.
type Runtime struct {
	skillTools           []*tools.FuncTool
	lspPool              *coding.LSPPool
	mu                   sync.RWMutex
	Config               config.Config
	Credentials          *config.Credentials
	Store                store.Store
	Registry             *tools.Registry
	Policy               *security.PolicyEngine
	Redactor             *security.Redactor
	Auditor              *security.Auditor
	Sandbox              *sandbox.Sandbox
	Env                  *runtimeenv.Manager
	Browsers             *browser.Manager
	Shells               *coding.ShellManager
	MCP                  *mcp.Manager
	Plugins              *plugins.Manager
	Skills               *skills.Manager
	Commands             map[string]instructions.CustomCommand
	Subagents            map[string]instructions.SubagentProfile
	engine               *engine.Engine
	Trusted              bool
	httpClient           *http.Client
	logicalWorkspace     string
	filesEnabled         bool
	disableMCP           bool
	disableTools         bool
	customProvider       bool
	uploadMu             sync.RWMutex
	reloadMu             sync.Mutex
	modeMu               sync.RWMutex
	settingsMu           sync.Mutex
	baseCtx              context.Context
	baseCancel           context.CancelFunc
	agentMu              sync.Mutex
	agentWG              sync.WaitGroup
	background           map[string]*backgroundRun
	agentScopes          map[string]agentScope
	retiredTrees         map[string]*agentTree
	bgInteractionFactory BackgroundInteractionFactory

	turnMu    sync.Mutex
	turnSlots map[string]*turnSlot
	submitMu  sync.Mutex
	submitIDs map[string]map[string]submitRecord
	goalMu    sync.Mutex
	goals     map[string]*goalRun
	eventSink func(protocol.Event)
}

type turnCtxKey struct{}

type turnContext struct {
	allowed      []string
	sessionID    string
	approvalHook protocol.ApprovalHook
	askHook      protocol.AskHook

	background   *backgroundRun
	noBackground bool
	readOnly     bool
	depth        int
}

func withTurnContext(ctx context.Context, tc turnContext) context.Context {
	return context.WithValue(ctx, turnCtxKey{}, tc)
}

func turnContextFrom(ctx context.Context) turnContext {
	if tc, ok := ctx.Value(turnCtxKey{}).(turnContext); ok {
		return tc
	}
	return turnContext{}
}

func sessionIDFromCtx(ctx context.Context) string { return turnContextFrom(ctx).sessionID }

func (r *Runtime) DeleteSession(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("session id required")
	}
	release, err := r.reserveIdle(id)
	if err != nil {
		return err
	}
	defer release()
	children, wait, err := r.cancelDescendants(ctx, id)
	if err != nil {
		return err
	}
	for _, done := range wait {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Keep the children's session records as history. Do not close resources
	// while another client is independently using a descendant.
	for _, child := range children {
		unlock, err := r.reserveIdle(child)
		if err != nil {
			return err
		}
		defer unlock()
	}
	var cleanup error
	for _, sid := range append(children, id) {
		cleanup = errors.Join(cleanup, r.Browsers.CloseSession(sid))
		r.Shells.CloseSession(sid)
		r.releaseTree(sid)
	}
	if cleanup != nil {
		return cleanup
	}
	if err := r.Store.DeleteSession(ctx, id); err != nil {
		return err
	}
	r.goalMu.Lock()
	for _, child := range children {
		delete(r.goals, child)
	}
	delete(r.goals, id)
	r.goalMu.Unlock()
	for _, child := range children {
		r.engine.ForgetSession(child)
		r.forgetSubmitIDs(child)
	}
	r.engine.ForgetSession(id)
	r.forgetSubmitIDs(id)
	return nil
}

// resolveWorkspacePaths returns both the logical workspace path (preserving
// symlinked working directories such as /tmp/... on macOS when $PWD matches
// os.Getwd() via os.SameFile) and the canonical physical workspace path.
func resolveWorkspacePaths(raw string) (logicalWS, physicalWS string, err error) {
	logicalCwd := ""
	if wd, wdErr := os.Getwd(); wdErr == nil {
		logicalCwd = wd
		if envPWD := strings.TrimSpace(os.Getenv("PWD")); filepath.IsAbs(envPWD) {
			infoPWD, err1 := os.Stat(envPWD)
			infoWD, err2 := os.Stat(wd)
			if err1 == nil && err2 == nil && os.SameFile(infoPWD, infoWD) {
				logicalCwd = filepath.Clean(envPWD)
			}
		}
	}

	trimmed := strings.TrimSpace(raw)
	var absWS string
	switch {
	case trimmed == "" || trimmed == ".":
		if logicalCwd != "" {
			absWS = logicalCwd
		} else {
			absWS, err = filepath.Abs(raw)
			if err != nil {
				return "", "", err
			}
		}
	case filepath.IsAbs(trimmed):
		absWS = filepath.Clean(trimmed)
	default:
		if logicalCwd != "" {
			absWS = filepath.Clean(filepath.Join(logicalCwd, trimmed))
		} else {
			absWS, err = filepath.Abs(trimmed)
			if err != nil {
				return "", "", err
			}
		}
	}

	logicalWS = absWS
	physicalWS = absWS
	if realWS, symErr := filepath.EvalSymlinks(absWS); symErr == nil {
		physicalWS = realWS
	}
	if logicalWS != physicalWS {
		infoLog, err1 := os.Stat(logicalWS)
		infoPhys, err2 := os.Stat(physicalWS)
		if err1 != nil || err2 != nil || !os.SameFile(infoLog, infoPhys) {
			logicalWS = physicalWS
		}
	}
	return logicalWS, physicalWS, nil
}

// New constructs and initializes a complete Mote Runtime.
func New(ctx context.Context, opts Options) (*Runtime, error) {
	logicalWS, absWS, err := resolveWorkspacePaths(opts.Workspace)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace: %w", err)
	}
	trusted := opts.TrustProject || security.IsWorkspaceTrusted(absWS)

	cfg, creds, err := config.Load(absWS, opts.ConfigPath, trusted)
	if err != nil {
		return nil, err
	}
	if opts.MaxUploadBytes != 0 {
		cfg.Files.MaxUploadBytes = opts.MaxUploadBytes
	}
	if opts.ApprovalMode != "" {
		cfg.Permissions.Mode = opts.ApprovalMode
	}
	if opts.SandboxMode != "" {
		cfg.Sandbox.Mode = opts.SandboxMode
	}
	if opts.NoNetwork {
		cfg.Sandbox.NoNetwork = true
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	var st store.Store
	if opts.InMemoryStore {
		st = store.NewMemory()
	} else {
		st, err = store.NewWorkspaceSQLite(cfg.SessionDB, absWS)
		if err != nil {
			return nil, fmt.Errorf("init sqlite store: %w", err)
		}
	}

	redactor := security.NewRedactor(creds.AllSecretValues()...)
	pol := security.NewPolicyEngine(absWS, cfg.Permissions)
	sb := sandbox.New(absWS, cfg.Sandbox)
	if spillDir := tools.ToolOutputDir(cfg.DataDir); spillDir != "" {
		_ = os.MkdirAll(spillDir, 0o700)
		sb.AddReadOnlyDirs(spillDir)
	}
	envMgr := runtimeenv.New(cfg.DataDir)
	sb.SetRuntimeEnv(envMgr.Env(), envMgr.ReadOnlyDirs(), envMgr.WritableDirs(), envMgr.Wait)
	auditor := &security.Auditor{
		Store:       st,
		Redactor:    redactor,
		SandboxMode: cfg.Sandbox.Mode,
	}

	provName, prof := cfg.ActiveProfile(opts.Provider)
	if opts.Model != "" {
		prof.Model = opts.Model
	}
	prof.ReasoningEffort = config.ClampThinkingLevel(prof.Provider, prof.Model, prof.ReasoningEffort)
	if cfg.Profiles == nil {
		cfg.Profiles = make(map[string]config.ProviderProfile)
	}
	cfg.Profiles[provName] = prof
	apiKey := cmp.Or(opts.APIKey, cfg.ResolveAPIKey(creds, provName))

	redactor.AddSecrets(apiKey)
	for _, profile := range cfg.Profiles {
		if f := profile.Fallback; f != nil {
			redactor.AddSecrets(os.Getenv(f.APIKeyEnv))
		}
	}
	var prov llm.Provider
	if opts.CustomProvider != nil {
		prov = opts.CustomProvider
	} else if apiKey != "" || prof.Keyless() {
		prov, err = llm.NewProvider(prof, apiKey, opts.HTTPClient)
		if err != nil {
			_ = st.Close()
			return nil, err
		}
	}

	reg := tools.NewRegistry()
	shells := coding.NewShellManager()
	mcpMgr := mcp.NewManager(reg, sb, cfg.MCPServers)
	mcpMgr.SetOAuthStore(mcp.NewOAuthStore(cfg.DataDir, absWS))
	mcpMgr.SetAllowPrivateNet(cfg.Permissions.AllowPrivateNet)
	plugMgr := plugins.NewManager(cfg.Plugins, reg, absWS, trusted, nil)
	skillsMgr := skills.DiscoverWithDisabled(absWS, cfg.SkillsDirs, trusted, cfg.DisabledSkills, cfg.DataDir)
	cmds := instructions.LoadCustomCommands(absWS, trusted)
	subagents := instructions.LoadSubagentProfiles(absWS, trusted)
	baseCtx, baseCancel := context.WithCancel(context.WithoutCancel(ctx))
	if opts.AutoProvisionEnv {
		envMgr.StartProvisioning(baseCtx)
	}

	rt := &Runtime{
		Config:           cfg,
		Credentials:      creds,
		Store:            st,
		Registry:         reg,
		Policy:           pol,
		Redactor:         redactor,
		Auditor:          auditor,
		Sandbox:          sb,
		Env:              envMgr,
		Shells:           shells,
		MCP:              mcpMgr,
		Plugins:          plugMgr,
		Skills:           skillsMgr,
		Commands:         cmds,
		Subagents:        subagents,
		Trusted:          trusted,
		httpClient:       opts.HTTPClient,
		logicalWorkspace: logicalWS,
		filesEnabled:     opts.EnableFiles && !opts.DisableTools, disableMCP: opts.DisableMCP, disableTools: opts.DisableTools,
		customProvider: opts.CustomProvider != nil,
		baseCtx:        baseCtx, baseCancel: baseCancel,
	}

	rt.engine = engine.New(engine.Dependencies{
		Config:           cfg,
		LogicalWorkspace: logicalWS,
		Provider:         prov,
		ProviderName:     provName,
		Model:            prof.Model,
		Store:            st,
		Registry:         reg,
		Policy:           pol,
		Redactor:         redactor,
		Auditor:          auditor,
		Plugins:          plugMgr,
	})
	rt.engine.SetCheckpointSource(rt.contextCheckpoint)
	shells.OnJobExit = func(sessionID, jobID, command, status string) {
		shortCmd := strings.Join(strings.Fields(command), " ")
		if len(shortCmd) > 80 {
			shortCmd = strings.ToValidUTF8(shortCmd[:80], "") + "…"
		}
		rt.notifyBackgroundEventWithMeta(
			sessionID,
			jobID,
			"shell_finished",
			fmt.Sprintf("Background shell job %s (%s) %s; call bash_output(job_id=%q) for output.", jobID, shortCmd, status, jobID),
			map[string]any{"job_id": jobID, "status": status},
		)
	}

	if !opts.DisableTools {
		rt.registerBuiltinTools()
		if trusted && cfg.Web.FetchEnabled {
			for _, file := range cfg.Agent.OpenAPIFiles {
				if err := rt.registerAPI(file); err != nil {
					return nil, errors.Join(fmt.Errorf("load API %s: %w", file, err), rt.Close())
				}
			}
		}
	}
	if cfg.Plugins.Enabled && !opts.DisableTools {
		for _, info := range plugMgr.LoadAll() {
			if info.Error != "" {
				_ = rt.Close()
				return nil, fmt.Errorf("load plugin %s: %s", info.Path, info.Error)
			}
		}
	}
	if !opts.DisableTools && !opts.DisableMCP && len(cfg.MCPServers) > 0 {
		mcpMgr.ConnectAll(ctx)
		mcpMgr.Monitor()
	}
	// Build the prompt after built-in/plugin/MCP registration so the generated
	// tool guide reflects the tools that are actually active.
	rt.refreshSystemPrompt()

	return rt, nil
}

// DefaultUnattendedTurnTimeoutSec is the default per-turn wall-clock cap (45
// minutes) applied to non-interactive entry points (headless, HTTP API, and
// scheduled tasks) when agent.turn_timeout_sec is left at 0 (unlimited).
const DefaultUnattendedTurnTimeoutSec = 45 * 60

// UnattendedTurnTimeoutSec returns the default timeout for unattended runs
// when agent.turn_timeout_sec is 0, or 0 so an explicit config value takes precedence.
func (r *Runtime) UnattendedTurnTimeoutSec() int {
	if r != nil && r.Config.Agent.TurnTimeoutSec > 0 {
		return 0
	}
	return DefaultUnattendedTurnTimeoutSec
}

// RunTurn runs an agent turn on the Runtime, binding immutable per-turn callbacks and session identity into ctx.
func (r *Runtime) RunTurn(ctx context.Context, in TurnInput, emit func(protocol.Event)) (protocol.TurnTrace, error) {
	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		sessionID = uuid.New().String()
	}
	in.SessionID = sessionID
	r.agentMu.Lock()
	scope, child := r.agentScopes[sessionID]
	r.agentMu.Unlock()
	if child && scope.tree != nil {
		return protocol.TurnTrace{}, errors.New("isolated agents accept follow-ups through send_agent only")
	}
	if sess, err := r.Store.GetSession(ctx, sessionID); err == nil {
		if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
			return protocol.TurnTrace{}, store.ErrNotFound
		}
		if err := r.hydrateSession(ctx, sess); err != nil {
			return protocol.TurnTrace{}, err
		}
		in.AllowedTools = r.allowedToolsForSession(sess.Settings, in.AllowedTools)
	} else if !errors.Is(err, store.ErrNotFound) {
		return protocol.TurnTrace{}, err
	}

	if in.ExpandMentions {
		expanded, meta, notices := r.expandMentions(sessionID, in.Prompt)
		in.Prompt = expanded
		if len(meta) > 0 {
			if in.Metadata == nil {
				in.Metadata = map[string]any{}
			}
			for k, v := range meta {
				in.Metadata[k] = v
			}
		}
		if emit != nil {
			for _, notice := range notices {
				emit(protocol.Event{
					SessionID: sessionID,
					Type:      protocol.EventNotice,
					Payload:   map[string]any{"message": notice},
				})
			}
		}
	}

	turnCtx := withTurnContext(ctx, turnContext{
		sessionID: sessionID, allowed: in.AllowedTools,
		approvalHook: in.ApprovalHook,
		askHook:      in.AskHook,

		noBackground: in.NoBackground,
		readOnly:     in.ReadOnly,
		depth:        in.Depth,
	})
	r.refreshSystemPrompt()
	trace, err := r.engine.RunTurn(turnCtx, in, emit)
	if !r.Config.Sandbox.NoNetwork {
		exportTrace(ctx, trace)
	}
	return trace, err
}

// Reload hot-reloads credentials, skills, instructions, commands, plugins, and MCP servers.
func (r *Runtime) Reload(ctx context.Context) error {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	r.mu.RLock()
	ws := r.Config.Workspace
	skillsDirs := slices.Clone(r.Config.SkillsDirs)
	disabledSkills := slices.Clone(r.Config.DisabledSkills)
	dataDir := r.Config.DataDir
	trusted := r.Trusted
	pluginsEnabled := !r.disableTools && r.Config.Plugins.Enabled
	hasMCP := !r.disableTools && !r.disableMCP && len(r.Config.MCPServers) > 0
	r.mu.RUnlock()

	newCreds, credsErr := config.LoadCredentials()
	if credsErr != nil {
		return fmt.Errorf("reload credentials: %w", credsErr)
	}
	if pluginsEnabled {
		for _, info := range r.Plugins.Reload() {
			if info.Error != "" {
				return fmt.Errorf("reload plugin %s: %s", info.Path, info.Error)
			}
		}
	}
	newSkills := skills.DiscoverWithDisabled(ws, skillsDirs, trusted, disabledSkills, dataDir)
	newCmds := instructions.LoadCustomCommands(ws, trusted)
	newSubagents := instructions.LoadSubagentProfiles(ws, trusted)

	r.mu.Lock()
	r.Credentials = newCreds
	r.Redactor.AddSecrets(newCreds.AllSecretValues()...)
	r.Skills = newSkills
	r.Commands = newCmds
	r.Subagents = newSubagents
	r.mu.Unlock()

	if !r.disableTools {
		next := newSkills.Tools()
		if err := r.Registry.ReplaceExtensions(r.skillTools, next, len(newSkills.List()) == 0); err != nil {
			return err
		}
		r.skillTools = next
	}
	if hasMCP {
		var failures []error
		for _, st := range r.MCP.Reload(ctx) {
			if !st.Connected {
				msg, _ := r.Redactor.RedactString(st.Error)
				failures = append(failures, fmt.Errorf("reload MCP %s: %s", st.Name, msg))
			}
		}
		r.refreshSystemPrompt()
		if len(failures) > 0 {
			return errors.Join(failures...)
		}
		return nil
	}
	r.refreshSystemPrompt()
	return nil
}

// SubagentProfile returns a single subagent profile under a read lock.
func (r *Runtime) SubagentProfile(name string) (instructions.SubagentProfile, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.Subagents[name]
	return p, ok
}

// RefreshSkills re-discovers skill directories and swaps in the updated skill
// catalog and generated prompt summary without restarting the runtime.
func (r *Runtime) RefreshSkills() {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	r.mu.RLock()
	ws := r.Config.Workspace
	dirs := slices.Clone(r.Config.SkillsDirs)
	disabledSkills := slices.Clone(r.Config.DisabledSkills)
	trusted := r.Trusted
	dataDir := r.Config.DataDir
	r.mu.RUnlock()
	next := skills.DiscoverWithDisabled(ws, dirs, trusted, disabledSkills, dataDir)
	r.mu.Lock()
	r.Skills = next
	r.mu.Unlock()
	if !r.disableTools {
		nextTools := next.Tools()
		if err := r.Registry.ReplaceExtensions(r.skillTools, nextTools, len(next.List()) == 0); err == nil {
			r.skillTools = nextTools
		}
	}
	r.refreshSystemPrompt()
}

// ListSkills returns the current skill catalog.
func (r *Runtime) ListSkills() []skills.Skill {
	r.mu.RLock()
	m := r.Skills
	r.mu.RUnlock()
	return m.List()
}

// Profile returns a thread-safe copy of the named provider profile.
func (r *Runtime) Profile(name string) (config.ProviderProfile, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	prof, ok := r.Config.Profiles[name]
	return prof, ok
}

// Profiles returns a thread-safe shallow clone of configured provider profiles.
func (r *Runtime) Profiles() map[string]config.ProviderProfile {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return maps.Clone(r.Config.Profiles)
}

// ProviderKeyConfigured reports whether provider has a usable API key or is keyless.
func (r *Runtime) ProviderKeyConfigured(provider string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	prof := r.Config.Profiles[provider]
	return prof.Keyless() || r.Config.ResolveAPIKey(r.Credentials, provider) != ""
}

// ConnectDynamicMCP validates and connects a client-supplied stdio MCP server.
func (r *Runtime) ConnectDynamicMCP(ctx context.Context, name string, cfg config.MCPServerConfig) error {
	if r == nil || r.MCP == nil || r.disableTools || r.disableMCP {
		return errors.New("MCP support is disabled in this runtime")
	}
	if !r.Trusted {
		return errors.New("workspace is not trusted for dynamic MCP servers")
	}
	st := r.MCP.ConnectDynamic(ctx, name, cfg)
	if !st.Connected || st.Error != "" {
		return fmt.Errorf("connect MCP server %q: %s", name, cmp.Or(st.Error, "handshake failed"))
	}
	r.refreshSystemPrompt()
	return nil
}

// Doctor returns comprehensive diagnostics across providers, sandbox, browser, tools, plugins, and MCP.
func (r *Runtime) Doctor() DoctorReport {
	prov, model := r.engine.ActiveModel()
	r.mu.RLock()
	cfg := r.Config
	cfg.Profiles = maps.Clone(r.Config.Profiles)
	apiKeyOK := cfg.ResolveAPIKey(r.Credentials, prov) != ""
	skillsMgr := r.Skills
	trusted := r.Trusted
	r.mu.RUnlock()

	active, deferred := r.Registry.ListNames()
	bPath, bOK := browser.Available(cfg.Web.BrowserBinary)
	return DoctorReport{
		Workspace:        cfg.Workspace,
		TrustedWorkspace: trusted,
		Provider:         prov,
		Model:            model,
		APIKeyConfigured: apiKeyOK,
		ApprovalMode:     r.Policy.Mode(),
		Sandbox:          r.Sandbox.Probe(),
		BrowserAvailable: bOK,
		BrowserPath:      bPath,
		ActiveTools:      len(active),
		FileLimits:       cfg.Files,
		FilesEnabled:     r.filesEnabled,
		DeferredTools:    len(deferred),
		SkillsCount:      len(skillsMgr.List()),
		Plugins:          r.Plugins.List(),
		MCPServers:       r.MCP.Status(),
	}
}

// Close cleanly shuts down MCP connections, background shells, plugins, and SQLite store.
func (r *Runtime) Close() error {
	if r.baseCancel != nil {
		r.agentMu.Lock()
		r.baseCancel()
		r.agentMu.Unlock()
		r.agentWG.Wait()
		r.closeTrees()
	}
	if r.Env != nil {
		r.Env.Close()
	}
	if r.MCP != nil {
		r.MCP.Close()
	}
	if r.Shells != nil {
		r.Shells.CloseAll()
	}
	if r.lspPool != nil {
		r.lspPool.Close()
	}
	if r.Plugins != nil {
		r.Plugins.UnloadAll()
	}
	err := r.Browsers.CloseSession("")
	if r.Store != nil {
		return errors.Join(err, r.Store.Close())
	}
	return err
}
