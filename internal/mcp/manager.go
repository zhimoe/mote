package mcp

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/version"
)

// ServerStatus reports the connection status of one configured MCP server.
type ServerStatus struct {
	Name         string `json:"name"`
	Transport    string `json:"transport"`
	Connected    bool   `json:"connected"`
	ToolCount    int    `json:"tool_count"`
	OAuth        bool   `json:"oauth,omitempty"`
	AuthRequired bool   `json:"auth_required,omitempty"`
	Error        string `json:"error,omitempty"`
}

type managedServer struct {
	gate         sync.RWMutex
	retired      bool
	name         string
	cfg          config.MCPServerConfig
	cmd          *exec.Cmd
	session      *mcpsdk.ClientSession
	tools        []*tools.FuncTool
	err          string
	authRequired bool
}

// Manager manages MCP server connections, tool registration, resources, prompts, and hot reload.
type Manager struct {
	reloadMu sync.Mutex
	stop     context.CancelFunc
	closed   bool
	mu       sync.RWMutex
	registry *tools.Registry
	sandbox  *sandbox.Sandbox
	configs  map[string]config.MCPServerConfig
	servers  map[string]*managedServer
	oauth    *OAuthStore
}

func NewManager(reg *tools.Registry, sb *sandbox.Sandbox, cfgs map[string]config.MCPServerConfig) *Manager {
	return &Manager{
		registry: reg,
		sandbox:  sb,
		configs:  cfgs,
		servers:  make(map[string]*managedServer),
	}
}

// SetOAuthStore configures the workspace-scoped credential store for remote MCP OAuth.
func (m *Manager) SetOAuthStore(store *OAuthStore) {
	m.mu.Lock()
	m.oauth = store
	m.mu.Unlock()
}

const autoDeferMCPThreshold = 10

// ConnectAll connects all enabled MCP servers and registers their tools into the registry.
func (m *Manager) ConnectAll(ctx context.Context) []ServerStatus {
	m.mu.Lock()
	cfgs := m.configs
	m.mu.Unlock()

	var statuses []ServerStatus
	for _, name := range slices.Sorted(maps.Keys(cfgs)) {
		cfg := cfgs[name]
		if !cfg.Enabled {
			continue
		}
		st := m.connectOne(ctx, name, cfg)
		statuses = append(statuses, st)
	}
	m.autoDeferExcessTools()
	return statuses
}

func (m *Manager) autoDeferExcessTools() {
	m.mu.RLock()
	total := 0
	var toDefer []string
	for _, ms := range m.servers {
		total += len(ms.tools)
		if val, set := ms.cfg.ExplicitDeferred(); set && !val {
			continue
		}
		for _, t := range ms.tools {
			toDefer = append(toDefer, t.Name())
		}
	}
	m.mu.RUnlock()
	if total > autoDeferMCPThreshold && len(toDefer) > 0 {
		m.registry.Defer(toDefer...)
	}
}

func (m *Manager) connectOne(ctx context.Context, name string, cfg config.MCPServerConfig) ServerStatus {
	timeout := time.Duration(cmp.Or(cfg.TimeoutSec, 15)) * time.Second
	connCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "mote", Version: version.Version}, nil)
	var transport mcpsdk.Transport
	var stdioCmd *exec.Cmd
	switch strings.ToLower(cmp.Or(cfg.Transport, "stdio")) {
	case "http", "streamable-http", "sse":
		var expectedOrigin string
		if parsed, parseErr := url.Parse(cfg.URL); parseErr == nil {
			expectedOrigin = originFromParsed(parsed)
		}
		sameOriginRedirect := func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if expectedOrigin != "" && originFromParsed(req.URL) != expectedOrigin {
				return fmt.Errorf("refusing cross-origin MCP redirect to %s", originFromParsed(req.URL))
			}
			return nil
		}
		var httpClient *http.Client
		if cfg.OAuth != nil && cfg.OAuth.Enabled {
			authTransport, err := newOAuthTransport(name, cfg, m.oauth)
			if err != nil {
				return m.recordFailure(name, cfg, err)
			}
			if _, err := authTransport.credential(connCtx); err != nil {
				if errors.Is(err, ErrOAuthRequired) {
					err = fmt.Errorf("%w: MCP server %q requires authorization; run `mote mcp login %s`", ErrOAuthRequired, name, name)
				}
				return m.recordFailure(name, cfg, err)
			}
			httpClient = &http.Client{Transport: authTransport, CheckRedirect: sameOriginRedirect}
		} else {
			httpClient = &http.Client{
				Transport:     headerRoundTripper{base: http.DefaultTransport, headers: cfg.Headers, origin: expectedOrigin},
				CheckRedirect: sameOriginRedirect,
			}
		}
		transport = &mcpsdk.StreamableClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: httpClient,
		}
	default: // stdio
		var cmd *exec.Cmd
		var err error
		if m.sandbox != nil {
			cmd, err = m.sandbox.Command(context.Background(), cfg.Command, cfg.Args...)
		} else {
			cmd = exec.Command(cfg.Command, cfg.Args...)
		}
		if err != nil {
			return m.recordFailure(name, cfg, err)
		}
		proc.ConfigureGroup(cmd)
		baseEnv := cmd.Env
		if len(baseEnv) == 0 {
			baseEnv = sandbox.Environment()
		}
		cmd.Env = sandbox.MergeEnvironment(baseEnv, formatEnv(cfg.Env))
		stdioCmd = cmd
		transport = &mcpsdk.CommandTransport{Command: cmd}
	}

	session, err := client.Connect(connCtx, transport, nil)
	if err != nil {
		if stdioCmd != nil {
			_ = proc.KillGroup(stdioCmd)
			proc.ReleaseGroup(stdioCmd)
		}
		return m.recordFailure(name, cfg, err)
	}
	if stdioCmd != nil {
		_ = proc.AttachGroup(stdioCmd)
	}

	toolRes, err := session.ListTools(connCtx, &mcpsdk.ListToolsParams{})
	if err != nil {
		_ = session.Close()
		if stdioCmd != nil {
			_ = proc.KillGroup(stdioCmd)
			proc.ReleaseGroup(stdioCmd)
		}
		return m.recordFailure(name, cfg, err)
	}

	ms := &managedServer{name: name, cfg: cfg, cmd: stdioCmd, session: session}
	for _, t := range toolRes.Tools {
		if slices.Contains(cfg.DisabledTools, t.Name) {
			continue
		}
		fullName := fmt.Sprintf("mcp__%s__%s", sanitizeName(name), sanitizeName(t.Name))
		params := map[string]any{"type": "object", "properties": map[string]any{}}
		if t.InputSchema != nil {
			if raw, err := json.Marshal(t.InputSchema); err == nil {
				_ = json.Unmarshal(raw, &params)
			}
		}
		origToolName := t.Name
		risk := ClassifyToolRisk(t)
		isReadOnlyMCP := t.Annotations != nil && t.Annotations.ReadOnlyHint && risk == protocol.RiskRead
		ft := &tools.FuncTool{
			ToolName:    fullName,
			ToolDesc:    fmt.Sprintf("[MCP:%s] %s", name, t.Description),
			ToolParams:  params,
			Risk:        risk,
			Parallel:    isReadOnlyMCP,
			IsTainted:   true,
			IsEgress:    true,
			SkipConfirm: isReadOnlyMCP && cfg.SkipConfirmationOptIn(),
			OutputFn: func(execCtx context.Context, args map[string]any) (tools.Output, error) {
				ms.gate.RLock()
				defer ms.gate.RUnlock()
				if ms.retired {
					return tools.Output{}, fmt.Errorf("MCP tool reloaded; retry with current schema")
				}
				res, err := session.CallTool(execCtx, &mcpsdk.CallToolParams{
					Name:      origToolName,
					Arguments: args,
				})
				if err != nil {
					return tools.Output{}, err
				}
				return decodeResult(res)
			},
		}
		ms.tools = append(ms.tools, ft)
	}
	if err := m.registry.ReplaceExtensions(nil, ms.tools, cfg.Deferred); err != nil {
		ms.retire()
		return m.recordFailure(name, cfg, err)
	}

	m.mu.Lock()
	m.servers[name] = ms
	m.mu.Unlock()

	return ServerStatus{
		Name:      name,
		Transport: cmp.Or(cfg.Transport, "stdio"),
		Connected: true,
		ToolCount: len(ms.tools),
		OAuth:     cfg.OAuth != nil && cfg.OAuth.Enabled,
	}
}

// ClassifyToolRisk classifies an MCP tool's side-effect level conservatively.
// Unknown or unannotated tools default to RiskExec and are never downgraded by confirmation settings.
func ClassifyToolRisk(t *mcpsdk.Tool) string {
	if t == nil || t.Annotations == nil {
		return protocol.RiskExec
	}
	if t.Annotations.ReadOnlyHint {
		return protocol.RiskRead
	}
	if t.Annotations.DestructiveHint != nil && !*t.Annotations.DestructiveHint {
		return protocol.RiskWrite
	}
	return protocol.RiskExec
}

func (m *Manager) recordFailure(name string, cfg config.MCPServerConfig, err error) ServerStatus {
	authRequired := errors.Is(err, ErrOAuthRequired)
	m.mu.Lock()
	m.servers[name] = &managedServer{name: name, cfg: cfg, err: err.Error(), authRequired: authRequired}
	m.mu.Unlock()
	return ServerStatus{
		Name:         name,
		Transport:    cmp.Or(cfg.Transport, "stdio"),
		Connected:    false,
		OAuth:        cfg.OAuth != nil && cfg.OAuth.Enabled,
		AuthRequired: authRequired,
		Error:        err.Error(),
	}
}

// Reload validates all candidates off the live registry before one publication.
func (m *Manager) Reload(ctx context.Context) []ServerStatus {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	if m.closed {
		return []ServerStatus{{Error: "MCP manager closed"}}
	}
	candidate := NewManager(tools.NewRegistry(), m.sandbox, m.configs)
	candidate.SetOAuthStore(m.oauth)
	statuses := candidate.ConnectAll(ctx)
	for _, st := range statuses {
		if !st.Connected {
			candidate.Close()
			return statuses
		}
	}
	var old, next []*tools.FuncTool
	totalNext := 0
	for _, ms := range candidate.servers {
		totalNext += len(ms.tools)
	}
	deferred := map[string]bool{}
	for _, ms := range candidate.servers {
		next = append(next, ms.tools...)
		val, set := ms.cfg.ExplicitDeferred()
		shouldDefer := val || (!set && totalNext > autoDeferMCPThreshold)
		for _, t := range ms.tools {
			deferred[t.Name()] = shouldDefer
		}
	}
	m.mu.Lock()
	previous := m.servers
	for _, ms := range previous {
		old = append(old, ms.tools...)
	}
	err := m.registry.ReplaceCatalog(old, next, func(name string) bool { return deferred[name] })
	if err == nil {
		m.servers = candidate.servers
	}
	m.mu.Unlock()
	if err != nil {
		candidate.Close()
		return []ServerStatus{{Error: err.Error()}}
	}
	for _, ms := range previous {
		ms.retire()
	}
	return statuses
}

func (ms *managedServer) retire() {
	ms.gate.Lock()
	defer ms.gate.Unlock()
	ms.retired = true
	if ms.session != nil {
		if err := ms.session.Close(); err != nil {
			slog.Debug("close mcp session", "server", ms.name, "error", err)
		}
	}
	if ms.cmd != nil {
		if err := proc.KillGroup(ms.cmd); err != nil {
			slog.Debug("kill mcp process group", "server", ms.name, "error", err)
		}
		proc.ReleaseGroup(ms.cmd)
	}
}

// Monitor probes the same capability needed during startup. Reconnection
// never replays a failed CallTool, which may have produced side effects.
func (m *Manager) Monitor() {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	if m.closed || m.stop != nil {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	m.stop = stop
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			m.mu.RLock()
			servers := maps.Clone(m.servers)
			m.mu.RUnlock()
			for _, ms := range servers {
				var err error
				if ms.session != nil {
					probe, cancel := context.WithTimeout(ctx, 5*time.Second)
					_, err = ms.session.ListTools(probe, &mcpsdk.ListToolsParams{})
					cancel()
				}
				if ms.session == nil || err != nil {
					for _, st := range m.Reload(ctx) {
						if !st.Connected {
							slog.Warn("MCP reconnect failed", "server", st.Name)
						}
					}
					break
				}
			}
		}
	}()
}

// Close shuts down all MCP sessions and unregisters their tools.
func (m *Manager) Close() {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	m.closed = true
	if m.stop != nil {
		m.stop()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ms := range m.servers {
		ms.retire()
		_ = m.registry.ReplaceExtensions(ms.tools, nil, false)
	}
	clear(m.servers)
}

// Status returns current statuses for all MCP servers.
func (m *Manager) Status() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerStatus, 0, len(m.servers))
	for _, ms := range m.servers {
		out = append(out, ServerStatus{
			Name:         ms.name,
			Transport:    cmp.Or(ms.cfg.Transport, "stdio"),
			Connected:    ms.session != nil && ms.err == "",
			ToolCount:    len(ms.tools),
			OAuth:        ms.cfg.OAuth != nil && ms.cfg.OAuth.Enabled,
			AuthRequired: ms.authRequired,
			Error:        ms.err,
		})
	}
	slices.SortFunc(out, func(a, b ServerStatus) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func renderCallResult(res *mcpsdk.CallToolResult) (string, error) {
	out, err := decodeResult(res)
	return out.Text, err
}
func decodeResult(res *mcpsdk.CallToolResult) (tools.Output, error) {
	if res == nil {
		return tools.Output{}, fmt.Errorf("MCP returned no result")
	}
	var out tools.Output
	var parts []string
	total := 0
	for _, c := range res.Content {
		switch v := c.(type) {
		case *mcpsdk.TextContent:
			parts = append(parts, v.Text)
		case *mcpsdk.ImageContent:
			total += len(v.Data)
			if total > 8<<20 || !slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, v.MIMEType) {
				return tools.Output{}, fmt.Errorf("unsupported or oversized MCP image")
			}
			out.Images = append(out.Images, protocol.ImageAttachment{MIMEType: v.MIMEType, Data: base64.StdEncoding.EncodeToString(v.Data)})
		default:
			if b, err := json.Marshal(c); err == nil {
				parts = append(parts, string(b))
			}
		}
	}
	out.Text = strings.Join(parts, "\n")
	if res.IsError {
		return tools.Output{}, fmt.Errorf("MCP tool failed: %s", out.Text)
	}
	return out, nil
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func formatEnv(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
	origin  string
}

func (h headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if h.origin == "" || (req.URL != nil && originFromParsed(req.URL) == h.origin) {
		for k, v := range h.headers {
			clone.Header.Set(k, v)
		}
	}
	return h.base.RoundTrip(clone)
}

// RequiredReady checks only explicit serving dependencies. Snapshot the sessions
// before network I/O so a slow probe cannot hold up reload or shutdown.
func (m *Manager) RequiredReady(ctx context.Context) bool {
	m.mu.RLock()
	var sessions []*mcpsdk.ClientSession
	for name, cfg := range m.configs {
		if !cfg.Required {
			continue
		}
		ms := m.servers[name]
		if ms == nil || ms.session == nil || ms.err != "" {
			m.mu.RUnlock()
			return false
		}
		sessions = append(sessions, ms.session)
	}
	m.mu.RUnlock()
	for _, session := range sessions {
		if _, err := session.ListTools(ctx, &mcpsdk.ListToolsParams{}); err != nil {
			return false
		}
	}
	return true
}
