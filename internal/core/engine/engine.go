package engine

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
)

// ErrSessionBusy is returned when a second turn is started concurrently on a session that is already running.
var ErrSessionBusy = errors.New("session is already running a turn")

// TurnInput specifies a single turn executed by Engine.
type TurnInput struct {
	Registry      *tools.Registry
	ToolWorkspace string
	// ObserveRequest measures a model step, excluding time spent executing tools.
	ObserveRequest   func(provider, model string, duration time.Duration, usage protocol.Usage)
	ExpectedProvider string
	ApprovalMode     string
	OutputSchema     string
	Model            string
	AllowedTools     []string
	ActivateTools    []string
	SessionID        string
	TurnID           string
	Prompt           string
	Images           []protocol.ImageAttachment
	SystemExtra      string
	ApprovalHook     protocol.ApprovalHook
	AskHook          protocol.AskHook
	ReadOnly         bool
	ExpandMentions   bool
	NoBackground     bool
	Metadata         map[string]any
	MaxTurns         int
	TimeoutSec       int
	MaxCostUSD       float64
	Depth            int
}

// Hooks is the base extension capability required by the engine.
type Hooks interface {
	RunHooks(context.Context, string, map[string]any) (blocked bool, reason string)
}

// DetailedHooks optionally extends Hooks with argument rewriting, additional
// context feedback, and stop-hook continuation decisions.
type DetailedHooks interface {
	Hooks
	RunHooksDetailed(ctx context.Context, eventName string, payload map[string]any) (blocked, cont bool, reason string, updatedArgs map[string]any, additionalCtx string)
}

// Engine is the transport-neutral Agent orchestrator shared by CLI TUI, headless,
// HTTP+SSE/WS server, Web Terminal UI, JSON-RPC stdio, ACP, and Go/Python SDKs.
type Engine struct {
	// Optional integrations supplied by the runtime before accepting turns.
	ScopedInstructions func(string) string
	Diagnostics        func(context.Context, string) string

	sessions         map[string]ModelChoice
	mu               sync.RWMutex
	cfg              config.Config
	logicalWorkspace string
	provider         llm.Provider
	providerName     string
	model            string
	systemPrompt     string
	systemDynamic    string
	checkpointSource func(context.Context, string) string

	store    store.Store
	registry *tools.Registry
	policy   *security.PolicyEngine
	redactor *security.Redactor
	auditor  *security.Auditor
	plugins  Hooks

	seq          atomic.Int64
	activeMu     sync.Mutex
	cancels      map[string]context.CancelFunc
	turnIDs      map[string]string
	activeStates map[string]*TurnState
	steerQueue   map[string][]protocol.QueuedPrompt
	fileMu       sync.Mutex

	fileStatesMu sync.Mutex
	fileStates   map[string]*tools.FileStateCache

	lastReqMu sync.Mutex
	lastReqAt map[string]time.Time

	compactMu       sync.Mutex
	compactFailures map[string]int

	notifyMu  sync.Mutex
	bgNotices map[string][]bgNotice

	redoStack map[string][]redoEntry
}

// Dependencies bundles the subsystems wired into Engine.
type Dependencies struct {
	Config           config.Config
	LogicalWorkspace string
	Provider         llm.Provider
	ProviderName     string
	Model            string
	SystemPrompt     string
	Store            store.Store
	Registry         *tools.Registry
	Policy           *security.PolicyEngine
	Redactor         *security.Redactor
	Auditor          *security.Auditor
	Plugins          Hooks
}

func New(deps Dependencies) *Engine {
	cfg := deps.Config
	cfg.Profiles = maps.Clone(deps.Config.Profiles)
	return &Engine{
		cfg:              cfg,
		logicalWorkspace: deps.LogicalWorkspace,
		provider:         deps.Provider,
		providerName:     deps.ProviderName,
		model:            deps.Model,
		systemPrompt:     deps.SystemPrompt,
		store:            deps.Store,
		registry:         deps.Registry,
		policy:           deps.Policy,
		redactor:         deps.Redactor,
		auditor:          deps.Auditor,
		plugins:          deps.Plugins,
		cancels:          make(map[string]context.CancelFunc),
		turnIDs:          make(map[string]string),
		activeStates:     make(map[string]*TurnState),
		steerQueue:       make(map[string][]protocol.QueuedPrompt),
		fileStates:       make(map[string]*tools.FileStateCache),
		lastReqAt:        make(map[string]time.Time),
		compactFailures:  make(map[string]int),
		bgNotices:        make(map[string][]bgNotice),
		redoStack:        make(map[string][]redoEntry),
	}
}

type bgNotice struct {
	key  string
	text string
}

// NotifySession enqueues an asynchronous background task/subagent notification
// to be delivered in the dynamic <system-reminder> on the session's next model step.
func (e *Engine) NotifySession(sessionID, key, notice string) {
	sessionID = strings.TrimSpace(sessionID)
	notice = strings.TrimSpace(notice)
	if sessionID == "" || notice == "" {
		return
	}
	e.notifyMu.Lock()
	defer e.notifyMu.Unlock()
	if e.bgNotices == nil {
		e.bgNotices = make(map[string][]bgNotice)
	}
	list := e.bgNotices[sessionID]
	if key != "" {
		list = slices.DeleteFunc(list, func(n bgNotice) bool { return n.key == key })
	}
	list = append(list, bgNotice{key: key, text: notice})
	if len(list) > 32 {
		list = list[len(list)-32:]
	}
	e.bgNotices[sessionID] = list
}

// ClearNotification removes any pending notification for key on sessionID (for
// example when wait_agent or bash_output already retrieved the result directly).
func (e *Engine) ClearNotification(sessionID, key string) {
	if sessionID == "" || key == "" {
		return
	}
	e.notifyMu.Lock()
	defer e.notifyMu.Unlock()
	if list := e.bgNotices[sessionID]; len(list) > 0 {
		e.bgNotices[sessionID] = slices.DeleteFunc(list, func(n bgNotice) bool { return n.key == key })
	}
}

func (e *Engine) drainNotifications(sessionID string) []string {
	e.notifyMu.Lock()
	defer e.notifyMu.Unlock()
	list := e.bgNotices[sessionID]
	delete(e.bgNotices, sessionID)
	if len(list) == 0 {
		return nil
	}
	out := make([]string, len(list))
	for i, n := range list {
		out[i] = n.text
	}
	return out
}

const promptCacheIdleTTL = 5 * time.Minute

// SessionTainted reports whether an active running turn for sessionID has
// consumed untrusted/tainted tool output.
func (e *Engine) SessionTainted(sessionID string) bool {
	e.activeMu.Lock()
	st := e.activeStates[sessionID]
	e.activeMu.Unlock()
	return st.Tainted()
}

// FileState returns (or initializes) the session-scoped FileStateCache for sessionID.
func (e *Engine) FileState(sessionID string) *tools.FileStateCache {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	e.fileStatesMu.Lock()
	defer e.fileStatesMu.Unlock()
	if e.fileStates == nil {
		e.fileStates = make(map[string]*tools.FileStateCache)
	}
	cache := e.fileStates[sessionID]
	if cache == nil {
		cache = tools.NewFileStateCache()
		e.fileStates[sessionID] = cache
	}
	return cache
}

func (e *Engine) copyFileState(srcID, dstID string) {
	srcID = strings.TrimSpace(srcID)
	dstID = strings.TrimSpace(dstID)
	if srcID == "" || dstID == "" {
		return
	}
	e.fileStatesMu.Lock()
	src := e.fileStates[srcID]
	e.fileStatesMu.Unlock()
	if src == nil {
		return
	}
	cloned := src.Clone()
	e.fileStatesMu.Lock()
	if e.fileStates == nil {
		e.fileStates = make(map[string]*tools.FileStateCache)
	}
	e.fileStates[dstID] = cloned
	e.fileStatesMu.Unlock()
}

func (e *Engine) touchSessionActivity(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	e.lastReqMu.Lock()
	if e.lastReqAt == nil {
		e.lastReqAt = make(map[string]time.Time)
	}
	e.lastReqAt[sessionID] = time.Now().UTC()
	e.lastReqMu.Unlock()
}

func (e *Engine) isSessionCacheCold(sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	e.lastReqMu.Lock()
	last, ok := e.lastReqAt[sessionID]
	e.lastReqMu.Unlock()
	return ok && time.Since(last) > promptCacheIdleTTL
}

func (e *Engine) SetProvider(providerName, model string, p llm.Provider) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.providerName = providerName
	e.model = model
	e.provider = p
}

// SetSystemPromptParts separates the byte-stable prompt prefix from dynamic
// per-reload context. Both are concatenated with a blank line for providers
// without block-level caching; providers that support breakpoints can cache
// the stable prefix independently.
func (e *Engine) SetSystemPromptParts(stable, dynamic string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.systemPrompt = stable
	e.systemDynamic = dynamic
}

// SetCheckpointSource supplies deterministic runtime context (recent files,
// background jobs, subagents) appended to compaction checkpoints.
func (e *Engine) SetCheckpointSource(fn func(context.Context, string) string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.checkpointSource = fn
}

// SetProfile updates the provider profile used to build the next request.
// Callers must not change profiles while a turn is running.
func (e *Engine) SetProfile(name string, prof config.ProviderProfile) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg.Profiles == nil {
		e.cfg.Profiles = make(map[string]config.ProviderProfile)
	}
	e.cfg.Profiles[name] = prof
}

func (e *Engine) ActiveModel() (providerName, model string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.providerName, e.model
}

// Steer enqueues a mid-turn instruction that is injected at the next step boundary.
func (e *Engine) Steer(sessionID, instruction string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.QueueSteer(ctx, sessionID, instruction); err != nil {
		slog.Error("queue steer", "error", err)
	}
}
func (e *Engine) QueueSteer(ctx context.Context, sessionID, instruction string) error {
	_, err := e.QueueSteerItem(ctx, sessionID, instruction)
	return err
}

func (e *Engine) QueueSteerItem(ctx context.Context, sessionID, instruction string) (protocol.QueuedPrompt, error) {
	item := protocol.QueuedPrompt{
		ID:        uuid.New().String(),
		SessionID: sessionID,
		Kind:      "steer",
		Text:      instruction,
		CreatedAt: time.Now().UTC(),
	}
	if q, ok := e.store.(store.SteerQueue); ok {
		if err := q.QueueSteer(ctx, sessionID, item.ID, instruction); err != nil {
			return protocol.QueuedPrompt{}, err
		}
		return item, nil
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	e.steerQueue[sessionID] = append(e.steerQueue[sessionID], item)
	return item, nil
}

func (e *Engine) PendingSteers(ctx context.Context, sessionID string) ([]protocol.QueuedPrompt, error) {
	if q, ok := e.store.(store.SteerQueue); ok {
		msgs, err := q.PendingSteers(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		out := make([]protocol.QueuedPrompt, 0, len(msgs))
		for _, m := range msgs {
			out = append(out, protocol.QueuedPrompt{ID: m.ID, SessionID: sessionID, Kind: "steer", Text: m.Content, CreatedAt: m.CreatedAt})
		}
		return out, nil
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	return slices.Clone(e.steerQueue[sessionID]), nil
}

func (e *Engine) RemoveSteer(ctx context.Context, sessionID, id string) (bool, error) {
	if q, ok := e.store.(store.SteerQueue); ok {
		return q.RemoveSteer(ctx, sessionID, id)
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	list := e.steerQueue[sessionID]
	idx := slices.IndexFunc(list, func(item protocol.QueuedPrompt) bool { return item.ID == id })
	if idx < 0 {
		return false, nil
	}
	e.steerQueue[sessionID] = slices.Delete(list, idx, idx+1)
	return true, nil
}

func (e *Engine) ClearSteers(ctx context.Context, sessionID string) error {
	if q, ok := e.store.(store.SteerQueue); ok {
		return q.ClearSteers(ctx, sessionID)
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	delete(e.steerQueue, sessionID)
	return nil
}

func (e *Engine) drainSteer(sessionID string) []protocol.QueuedPrompt {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	q := e.steerQueue[sessionID]
	delete(e.steerQueue, sessionID)
	return q
}

// Cancel aborts an in-flight turn for sessionID.
func (e *Engine) Cancel(sessionID string) bool {
	e.activeMu.Lock()
	cancel, ok := e.cancels[sessionID]
	e.activeMu.Unlock()
	if ok && cancel != nil {
		cancel()
		return true
	}
	return false
}

// Running reports whether a real turn (not a rewind/compact reservation) is active.
func (e *Engine) Running(sessionID string) bool {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	cancel, ok := e.cancels[sessionID]
	return ok && cancel != nil
}

// ActiveTurnID returns the turn ID currently running for sessionID, if known.
func (e *Engine) ActiveTurnID(sessionID string) string {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	return e.turnIDs[sessionID]
}

// EnsureSession fetches an existing session or creates a new one.
func (e *Engine) EnsureSession(ctx context.Context, sessionID, title, parentSession, agentProfile string) (protocol.Session, error) {
	if sessionID != "" {
		if s, err := e.store.GetSession(ctx, sessionID); err == nil {
			sameWS := s.Workspace == e.cfg.Workspace
			if runtime.GOOS == "windows" {
				sameWS = strings.EqualFold(s.Workspace, e.cfg.Workspace)
			}
			if !sameWS {
				return protocol.Session{}, store.ErrNotFound
			}
			if s.PermissionMode != "" {
				if err := e.policy.SetSessionMode(s.ID, s.PermissionMode); err != nil {
					return protocol.Session{}, err
				}
			}
			return s, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return protocol.Session{}, err
		}
	}
	return e.CreateSession(ctx, sessionID, title, parentSession, agentProfile)
}

// CreateSession never adopts an existing session, even under concurrent creation.
func (e *Engine) CreateSession(ctx context.Context, sessionID, title, parentSession, agentProfile string) (protocol.Session, error) {
	if sessionID == "" {
		sessionID = uuid.New().String()
	}
	provName, model := e.SessionModel(sessionID)
	now := time.Now().UTC()
	s := protocol.Session{
		ID:             sessionID,
		Title:          cmp.Or(title, "New Session"),
		Workspace:      e.cfg.Workspace,
		Provider:       provName,
		Model:          model,
		ParentSession:  parentSession,
		AgentProfile:   agentProfile,
		PermissionMode: e.policy.SessionMode(sessionID),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := e.store.CreateSession(ctx, s); err != nil {
		return protocol.Session{}, err
	}
	return s, nil
}
