package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
)

type searchLinkKey struct{}

// WithSearchLinkRecorder collects structured targets, never snippets or model text.
func WithSearchLinkRecorder(ctx context.Context, record func(string)) context.Context {
	return context.WithValue(ctx, searchLinkKey{}, record)
}

func RecordSearchLink(ctx context.Context, raw string) {
	if record, ok := ctx.Value(searchLinkKey{}).(func(string)); ok {
		record(raw)
	}
}

// Tool is the unified interface for built-in, MCP, plugin, browser, and codemode tools.
type Tool interface {
	Name() string
	Description() string
	Parameters() map[string]any
	RiskLevel() string
	ParallelSafe() bool
	Tainted() bool
	Execute(ctx context.Context, args map[string]any) (string, error)
}

// DiffPreviewer may be implemented by file-mutating tools to provide a unified diff for approval modals.
type DiffPreviewer interface {
	PreviewDiff(args map[string]any) string
}

// ConfirmationPolicy may be implemented by tools whose confirmation preference
// is configured independently of their side-effect risk level.
type ConfirmationPolicy interface {
	SkipConfirmation() bool
}

// EgressTool marks tools that can send data outside the local workspace, such
// as web requests, remote extensions, or browser automation. After untrusted
// content enters a turn, egress tools require fresh approval even in auto/yolo modes.
type EgressTool interface {
	Egress() bool
}

// AvailabilityChecker may be implemented by tools backed by external runtime
// dependencies (such as local binaries) so tool_search can skip unavailable
// tools and report the missing dependency instead of activating a broken tool.
type AvailabilityChecker interface {
	Available() (ok bool, reason string)
}

// ContextAvailabilityChecker may be implemented by tools whose availability
// depends on turn capabilities (for example ask_question requiring AskHook).
type ContextAvailabilityChecker interface {
	AvailableInContext(ctx context.Context) (ok bool, reason string)
}

// DynamicRiskTool may be implemented by tools whose side-effect risk depends on
// per-call arguments (for example memory action="list" vs action="save"/"delete").
type DynamicRiskTool interface {
	RiskLevelFor(args map[string]any) string
}

// DynamicParallelTool may be implemented by tools whose concurrency safety
// depends on per-call arguments (for example read-only vs writable spawn_agent).
type DynamicParallelTool interface {
	ParallelSafeFor(args map[string]any) bool
}

// EffectiveRisk returns t's argument-aware risk level if supported, or t.RiskLevel().
func EffectiveRisk(t Tool, args map[string]any) string {
	if dr, ok := t.(DynamicRiskTool); ok {
		if r := strings.TrimSpace(dr.RiskLevelFor(args)); r != "" {
			return r
		}
	}
	return t.RiskLevel()
}

// IsParallelSafe reports whether calling t with args may run concurrently with
// sibling read-only tool calls in the same model turn.
func IsParallelSafe(t Tool, args map[string]any) bool {
	if dp, ok := t.(DynamicParallelTool); ok {
		return dp.ParallelSafeFor(args)
	}
	return t.ParallelSafe()
}

func toolAvailableInContext(ctx context.Context, t Tool) (bool, string) {
	if ca, ok := t.(ContextAvailabilityChecker); ok {
		if avail, reason := ca.AvailableInContext(ctx); !avail {
			return false, reason
		}
	}
	if checker, ok := t.(AvailabilityChecker); ok {
		if avail, reason := checker.Available(); !avail {
			return false, reason
		}
	}
	return true, ""
}

// FuncTool is a convenient struct-based Tool implementation.
type Output struct {
	Text    string
	Images  []protocol.ImageAttachment
	Tainted bool
}
type StructuredTool interface {
	ExecuteOutput(context.Context, map[string]any) (Output, error)
}
type FuncTool struct {
	OutputFn       func(context.Context, map[string]any) (Output, error)
	ToolName       string
	ToolDesc       string
	ToolParams     map[string]any
	Risk           string
	RiskFn         func(args map[string]any) string
	Parallel       bool
	ParallelFn     func(args map[string]any) bool
	IsTainted      bool
	IsEgress       bool
	SkipConfirm    bool
	PreviewFn      func(args map[string]any) string
	AvailableFn    func() (bool, string)
	AvailableCtxFn func(ctx context.Context) (bool, string)
	ExecuteFn      func(ctx context.Context, args map[string]any) (string, error)
	PromptSnippet  string
	// PromptGuidelines are short cross-tool usage rules listed in the system
	// prompt only when this tool is active.
	PromptGuidelines []string
}

// PromptMetadata is implemented by tools that contribute a compact snippet
// and usage guidelines to the generated system prompt tool guide.
type PromptMetadata interface {
	PromptInfo() (snippet string, guidelines []string)
}

// PromptTool is one active tool's prompt-facing summary.
type PromptTool struct {
	Name       string
	Snippet    string
	Guidelines []string
}

func (f *FuncTool) Name() string        { return f.ToolName }
func (f *FuncTool) Description() string { return f.ToolDesc }
func (f *FuncTool) PromptInfo() (string, []string) {
	return strings.TrimSpace(f.PromptSnippet), f.PromptGuidelines
}
func (f *FuncTool) Parameters() map[string]any { return f.ToolParams }
func (f *FuncTool) RiskLevel() string          { return cmp.Or(f.Risk, protocol.RiskExec) }
func (f *FuncTool) RiskLevelFor(args map[string]any) string {
	if f.RiskFn != nil {
		if r := strings.TrimSpace(f.RiskFn(args)); r != "" {
			return r
		}
	}
	return f.RiskLevel()
}
func (f *FuncTool) ParallelSafe() bool { return f.Parallel }
func (f *FuncTool) ParallelSafeFor(args map[string]any) bool {
	if f.ParallelFn != nil {
		return f.ParallelFn(args)
	}
	return f.Parallel
}
func (f *FuncTool) Tainted() bool { return f.IsTainted }
func (f *FuncTool) Egress() bool  { return f.IsEgress }
func (f *FuncTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	if f.OutputFn != nil {
		out, err := f.OutputFn(ctx, args)
		return out.Text, err
	}
	return f.ExecuteFn(ctx, args)
}
func (f *FuncTool) ExecuteOutput(ctx context.Context, args map[string]any) (Output, error) {
	if f.OutputFn != nil {
		return f.OutputFn(ctx, args)
	}
	text, err := f.Execute(ctx, args)
	return Output{Text: text}, err
}
func (f *FuncTool) PreviewDiff(args map[string]any) string {
	if f.PreviewFn != nil {
		return f.PreviewFn(args)
	}
	return ""
}
func (f *FuncTool) SkipConfirmation() bool { return f.SkipConfirm }
func (f *FuncTool) Available() (bool, string) {
	if f.AvailableFn != nil {
		return f.AvailableFn()
	}
	return true, ""
}
func (f *FuncTool) AvailableInContext(ctx context.Context) (bool, string) {
	if f.AvailableCtxFn != nil {
		if ok, reason := f.AvailableCtxFn(ctx); !ok {
			return false, reason
		}
	}
	return f.Available()
}

// Registry manages active and deferred tools with thread-safe lookup and dynamic activation.
type Registry struct {
	mu               sync.RWMutex
	active           map[string]Tool
	deferred         map[string]Tool
	extensions       map[string]bool
	sessionActivated map[string]map[string]bool
}

func NewRegistry() *Registry {
	return &Registry{
		active:           make(map[string]Tool),
		deferred:         make(map[string]Tool),
		extensions:       make(map[string]bool),
		sessionActivated: make(map[string]map[string]bool),
	}
}

// MustRegister is for fixed built-ins whose duplicate names are programming errors.
func (r *Registry) MustRegister(t Tool) {
	if err := r.Register(t); err != nil {
		panic(err)
	}
}

func (r *Registry) Register(t Tool) error {
	if t == nil || strings.TrimSpace(t.Name()) == "" {
		return fmt.Errorf("tool name required")
	}
	if _, err := protocol.ParseRiskLevel(t.RiskLevel()); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active[t.Name()] != nil || r.deferred[t.Name()] != nil {
		return fmt.Errorf("tool name already registered: %s", t.Name())
	}
	r.active[t.Name()] = t
	return nil
}

// Defer moves registered active tools into the deferred catalog so they do not
// consume prompt tokens until activated for a turn via tool_search or Activate.
func (r *Registry) Defer(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range names {
		if t, ok := r.active[name]; ok {
			delete(r.active, name)
			r.deferred[name] = t
		}
	}
}

// Activate exposes named deferred tools for the current session. Activations
// persist across turns of the same session (like a tool loadout), and remain
// bounded by the current turn's allowed-tool scope.
func (r *Registry) Activate(ctx context.Context, names ...string) {
	v := current(ctx)
	if v == nil || len(names) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var set map[string]bool
	if v.id != "" {
		set = r.sessionActivated[v.id]
		if set == nil {
			set = make(map[string]bool)
			r.sessionActivated[v.id] = set
		}
	} else {
		set = v.turnActivated
	}
	for _, name := range names {
		if t := r.deferred[name]; t != nil && Allowed(ctx, name) {
			if ca, ok := t.(ContextAvailabilityChecker); ok {
				if avail, _ := ca.AvailableInContext(ctx); !avail {
					continue
				}
			}
			set[name] = true
		}
	}
}

// ActivateTurn exposes deferred tools only for the current turn (used for
// context-dependent tools such as update_plan or ask_question).
func (r *Registry) ActivateTurn(ctx context.Context, names ...string) {
	v := current(ctx)
	if v == nil || len(names) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range names {
		if t := r.deferred[name]; t != nil && Allowed(ctx, name) {
			if ca, ok := t.(ContextAvailabilityChecker); ok {
				if avail, _ := ca.AvailableInContext(ctx); !avail {
					continue
				}
			}
			v.turnActivated[name] = true
		}
	}
}

// ClearSession drops persistent tool activations for a deleted session.
func (r *Registry) ClearSession(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sessionActivated, id)
}

type scopeKey struct{}
type scope struct {
	id            string
	allowed       []string
	turnActivated map[string]bool
}

func WithScope(ctx context.Context, id string, allowed []string) context.Context {
	return context.WithValue(ctx, scopeKey{}, &scope{id: id, allowed: allowed, turnActivated: make(map[string]bool)})
}
func current(ctx context.Context) *scope { v, _ := ctx.Value(scopeKey{}).(*scope); return v }
func SessionID(ctx context.Context) string {
	if v := current(ctx); v != nil {
		return v.id
	}
	return ""
}
func Allowed(ctx context.Context, name string) bool {
	v := current(ctx)
	return v == nil || v.allowed == nil || slices.Contains(v.allowed, name)
}

// ReplaceExtensions checks the entire batch before publication. A stale owner
// cannot remove another extension or an SDK replacement with the same name.
func (r *Registry) ReplaceExtensions(old, next []*FuncTool, deferred bool) error {
	return r.ReplaceCatalog(old, next, func(string) bool { return deferred })
}
func (r *Registry) ReplaceCatalog(old, next []*FuncTool, deferred func(string) bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	owned := make(map[string]*FuncTool, len(old))
	for _, tool := range old {
		owned[tool.Name()] = tool
	}
	seen := make(map[string]bool, len(next))
	for _, tool := range next {
		if tool == nil || strings.TrimSpace(tool.Name()) == "" {
			return fmt.Errorf("tool name required")
		}
		if _, err := protocol.ParseRiskLevel(tool.RiskLevel()); err != nil {
			return err
		}
		name := tool.Name()
		current := r.active[name]
		if current == nil {
			current = r.deferred[name]
		}
		if seen[name] || (current != nil && current != owned[name]) {
			return fmt.Errorf("tool name already registered: %s", name)
		}
		seen[name] = true
	}
	for name, t := range owned {
		if r.active[name] == t {
			delete(r.active, name)
			delete(r.extensions, name)
		}
		if r.deferred[name] == t {
			delete(r.deferred, name)
			delete(r.extensions, name)
		}
	}
	for _, tool := range next {
		dst := r.active
		if deferred(tool.Name()) {
			dst = r.deferred
		}
		dst[tool.Name()] = tool
		r.extensions[tool.Name()] = true
	}
	return nil
}

func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if t, ok := r.active[name]; ok {
		return t, true
	}
	t, ok := r.deferred[name]
	return t, ok
}

// Specs returns sorted ToolSpecs for all currently active tools.
func (r *Registry) Specs() []protocol.ToolSpec { return r.SpecsFor(context.Background()) }
func (r *Registry) SpecsFor(ctx context.Context) []protocol.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	// Stable ordering keeps the built-in tool schema prefix byte-identical
	// across turns; extension and newly activated deferred tools are appended
	// as sorted suffixes so activation never reshuffles the prefix.
	var builtins, extensions, activated []Tool
	for name, t := range r.active {
		if r.extensions[name] {
			extensions = append(extensions, t)
		} else {
			builtins = append(builtins, t)
		}
	}
	if v := current(ctx); v != nil {
		seen := make(map[string]bool)
		for name := range v.turnActivated {
			if t := r.deferred[name]; t != nil && !seen[name] {
				seen[name] = true
				activated = append(activated, t)
			}
		}
		for name := range r.sessionActivated[v.id] {
			if t := r.deferred[name]; t != nil && !seen[name] {
				seen[name] = true
				activated = append(activated, t)
			}
		}
	}
	sortTools := func(items []Tool) {
		slices.SortFunc(items, func(a, b Tool) int { return cmp.Compare(a.Name(), b.Name()) })
	}
	sortTools(builtins)
	sortTools(extensions)
	sortTools(activated)
	visible := append(append(builtins, extensions...), activated...)
	out := make([]protocol.ToolSpec, 0, len(visible))
	for _, t := range visible {
		if !Allowed(ctx, t.Name()) {
			continue
		}
		if ca, ok := t.(ContextAvailabilityChecker); ok {
			if avail, _ := ca.AvailableInContext(ctx); !avail {
				continue
			}
		}
		out = append(out, protocol.ToolSpec{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.Parameters(),
		})
	}
	return out
}

// BuiltinSpecCount returns how many leading specs in SpecsFor are active
// built-in tools. It is used for prompt-prefix digests and diagnostics.
func (r *Registry) BuiltinSpecCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for name := range r.active {
		if !r.extensions[name] {
			n++
		}
	}
	return n
}

// StableSpecsFor returns active built-in and extension tools without any
// per-turn activated deferred tools. Its serialized form is the stable tool
// prefix used for cache diagnostics.
func (r *Registry) StableSpecsFor(ctx context.Context) []protocol.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var builtins, extensions []Tool
	for name, t := range r.active {
		if r.extensions[name] {
			extensions = append(extensions, t)
		} else {
			builtins = append(builtins, t)
		}
	}
	slices.SortFunc(builtins, func(a, b Tool) int { return cmp.Compare(a.Name(), b.Name()) })
	slices.SortFunc(extensions, func(a, b Tool) int { return cmp.Compare(a.Name(), b.Name()) })
	visible := append(builtins, extensions...)
	out := make([]protocol.ToolSpec, 0, len(visible))
	for _, t := range visible {
		if !Allowed(ctx, t.Name()) {
			continue
		}
		out = append(out, protocol.ToolSpec{Name: t.Name(), Description: t.Description(), Parameters: t.Parameters()})
	}
	return out
}

// ListNames returns all active and deferred tool names.
func (r *Registry) ListNames() (active []string, deferred []string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for k := range r.active {
		active = append(active, k)
	}
	for k := range r.deferred {
		deferred = append(deferred, k)
	}
	slices.Sort(active)
	slices.Sort(deferred)
	return active, deferred
}

// ReadOnlyNames returns sorted names of all registered tools (active and
// deferred) whose declared risk level is read-only.
func (r *Registry) ReadOnlyNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for name, t := range r.active {
		if t.RiskLevel() == protocol.RiskRead {
			out = append(out, name)
		}
	}
	for name, t := range r.deferred {
		if t.RiskLevel() == protocol.RiskRead {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// AvailableDeferredNames returns the sorted names of deferred tools that are
// permitted in ctx, available in the current environment/turn, and not already
// active in ctx, so the model knows which capabilities can be loaded via tool_search.
func (r *Registry) AvailableDeferredNames(ctx context.Context) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, hasSearch := r.active["tool_search"]; !hasSearch || !Allowed(ctx, "tool_search") {
		return nil
	}
	v := current(ctx)
	var names []string
	for name, t := range r.deferred {
		if !Allowed(ctx, name) {
			continue
		}
		if v != nil && (v.turnActivated[name] || r.sessionActivated[v.id][name]) {
			continue
		}
		if avail, _ := toolAvailableInContext(ctx, t); !avail {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// SearchAndActivate ranks deferred tools and activates matches for the
// current session (persisting across turns, bounded by the turn's allowed set).
func (r *Registry) SearchAndActivate(ctx context.Context, query string, limit int) []protocol.ToolSpec {
	activated, _ := r.SearchAndActivateDetailed(ctx, query, limit)
	return activated
}

// UnavailableTool records a deferred tool that matched a search query but
// cannot run in the current environment because a runtime dependency is absent.
type UnavailableTool struct {
	Name   string
	Reason string
}

// SearchAndActivateDetailed returns activated deferred tools plus any matched
// tools skipped because their runtime dependencies are currently unavailable.
func (r *Registry) SearchAndActivateDetailed(ctx context.Context, query string, limit int) ([]protocol.ToolSpec, []UnavailableTool) {
	if limit <= 0 {
		limit = 10
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	matched := r.rankDeferred(ctx, strings.Fields(strings.ToLower(query)))
	if len(matched) > limit {
		matched = matched[:limit]
	}
	var ready []Tool
	var unavailable []UnavailableTool
	for _, t := range matched {
		if avail, reason := toolAvailableInContext(ctx, t); !avail {
			unavailable = append(unavailable, UnavailableTool{
				Name:   t.Name(),
				Reason: cmp.Or(strings.TrimSpace(reason), "runtime dependency unavailable"),
			})
			continue
		}
		ready = append(ready, t)
	}
	if v := current(ctx); v != nil && len(ready) > 0 {
		var set map[string]bool
		if v.id != "" {
			set = r.sessionActivated[v.id]
			if set == nil {
				set = make(map[string]bool)
				r.sessionActivated[v.id] = set
			}
		} else {
			set = v.turnActivated
		}
		for _, t := range ready {
			if Allowed(ctx, t.Name()) {
				set[t.Name()] = true
			}
		}
	}
	out := make([]protocol.ToolSpec, 0, len(ready))
	for _, t := range ready {
		out = append(out, protocol.ToolSpec{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.Parameters(),
		})
	}
	return out, unavailable
}

// PromptTools returns prompt metadata for currently active built-in and
// extension tools in deterministic order (stable prefix friendly).
func (r *Registry) PromptTools() []PromptTool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var builtins, extensions []Tool
	for name, t := range r.active {
		if r.extensions[name] {
			extensions = append(extensions, t)
		} else {
			builtins = append(builtins, t)
		}
	}
	sortTools := func(items []Tool) {
		slices.SortFunc(items, func(a, b Tool) int { return cmp.Compare(a.Name(), b.Name()) })
	}
	sortTools(builtins)
	sortTools(extensions)
	out := make([]PromptTool, 0, len(builtins)+len(extensions))
	for _, t := range append(builtins, extensions...) {
		pm, ok := t.(PromptMetadata)
		if !ok {
			continue
		}
		snippet, guidelines := pm.PromptInfo()
		clean := make([]string, 0, len(guidelines))
		seen := make(map[string]bool)
		for _, g := range guidelines {
			g = strings.TrimSpace(g)
			if g != "" && !seen[g] {
				seen[g] = true
				clean = append(clean, g)
			}
		}
		if snippet == "" && len(clean) == 0 {
			continue
		}
		out = append(out, PromptTool{Name: t.Name(), Snippet: snippet, Guidelines: clean})
	}
	return out
}

// NewToolSearchTool returns the built-in `tool_search` tool for lazy MCP/deferred tool discovery.
func NewToolSearchTool(reg *Registry) Tool {
	return &FuncTool{
		ToolName:      "tool_search",
		ToolDesc:      "Search and activate deferred tools by keyword. Some tools (including MCP/plugin tools and low-frequency built-ins) are not declared upfront; call this to find and activate the ones you need. Activated tools stay available for this session.\n\n# Tool discovery\n\nSearches deferred tool metadata and exposes matching tools for the next model call.",
		PromptSnippet: "Search and activate deferred/MCP tools by keyword",
		PromptGuidelines: []string{
			"If a capability you need is not in the current tool list, call tool_search with keywords before giving up or using a workaround.",
		},
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Keyword to search deferred tool names and descriptions"},
				"limit": map[string]any{"type": "integer", "description": "Maximum tools to activate (default 10)"},
			},
			"required": []string{"query"},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			q, _ := args["query"].(string)
			limit := 10
			if f, ok := args["limit"].(float64); ok && f > 0 {
				limit = int(f)
			}
			activated, unavailable := reg.SearchAndActivateDetailed(ctx, q, limit)
			if len(activated) == 0 && len(unavailable) == 0 {
				return "No matching deferred tools found.", nil
			}
			var b strings.Builder
			if len(activated) > 0 {
				fmt.Fprintf(&b, "Activated %d tool(s) for this session (available from your next call):\n", len(activated))
				for _, spec := range activated {
					fmt.Fprintf(&b, "- %s: %s\n", spec.Name, spec.Description)
				}
			}
			if len(unavailable) > 0 {
				fmt.Fprintf(&b, "Unavailable matching tool(s) (not activated; use another approach instead):\n")
				for _, u := range unavailable {
					fmt.Fprintf(&b, "- %s: %s\n", u.Name, u.Reason)
				}
			}
			return b.String(), nil
		},
	}
}

const maxInlineOutputBytes = 30 * 1024

// ToolOutputDir returns the directory used to spill oversized tool outputs (<dataDir>/tool-output).
func ToolOutputDir(dataDir string) string {
	d := strings.TrimSpace(dataDir)
	if d == "" {
		return ""
	}
	if abs, err := filepath.Abs(d); err == nil {
		d = abs
	}
	return filepath.Join(d, "tool-output")
}

// SpillOutput writes oversized tool output (>30KB) to disk and returns a head/tail preview.
func SpillOutput(dataDir, sessionID, content string) (string, string) {
	return SpillOutputLimit(dataDir, sessionID, content, maxInlineOutputBytes)
}

// SpillOutputLimit is SpillOutput with an explicit byte cap.
func SpillOutputLimit(dataDir, sessionID, content string, limit int) (string, string) {
	if limit <= 0 {
		limit = maxInlineOutputBytes
	}
	if len(content) <= limit {
		return content, ""
	}
	var spillPath string
	// Identifiers come from clients and model responses. Never use them as paths.
	if dataDir != "" && os.MkdirAll(dataDir, 0700) == nil {
		if root, err := os.OpenRoot(dataDir); err == nil {
			defer root.Close()
			dir := filepath.Join("tool-output", fmt.Sprintf("%x", sha256.Sum256([]byte(sessionID))))
			if root.MkdirAll(dir, 0700) == nil {
				path := filepath.Join(dir, uuid.New().String()+".txt")
				if f, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
					_, writeErr := f.WriteString(content)
					if closeErr := f.Close(); writeErr == nil && closeErr == nil {
						spillPath = filepath.Join(dataDir, path)
					} else {
						_ = root.Remove(path)
					}
				}
			}
		}
	}
	i := min(12000, max(1, limit/2))
	tailBytes := min(8000, max(0, limit-i-64))
	i = min(i, len(content))
	j := max(i, len(content)-tailBytes)
	for i > 0 && i < len(content) && !utf8.RuneStart(content[i]) {
		i--
	}
	for j < len(content) && !utf8.RuneStart(content[j]) {
		j++
	}
	head, tail := content[:i], content[j:]
	preview := fmt.Sprintf("%s\n\n... [truncated %d bytes; full output: %s] ...\n\n%s",
		head, len(content)-len(head)-len(tail), cmp.Or(spillPath, "(not saved)"), tail)
	return preview, spillPath
}
