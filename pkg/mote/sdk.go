package mote

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/mcp"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

type RiskLevel = protocol.RiskLevel
type ToolStatus = protocol.ToolStatus
type RunStatus = protocol.RunStatus
type StopReason = protocol.StopReason

// Risk levels classify the side-effect level of a custom Tool.
const (
	RiskRead  = protocol.RiskRead
	RiskWrite = protocol.RiskWrite
	RiskExec  = protocol.RiskExec
)

// ErrSessionBusy is returned when a second turn starts concurrently on a busy session.
var ErrSessionBusy = runtime.ErrSessionBusy

type Event = protocol.Event
type EventType = protocol.EventType

type TurnTrace = protocol.TurnTrace
type TurnTransition = protocol.TurnTransition
type ToolTrace = protocol.ToolTrace
type ToolCall = protocol.ToolCall
type ToolSpec = protocol.ToolSpec
type Message = protocol.Message
type Role = protocol.Role
type Usage = protocol.Usage
type PlanItem = protocol.PlanItem
type SessionSettings = protocol.SessionSettings
type PermissionProvenance = protocol.PermissionProvenance

type ApprovalHook = protocol.ApprovalHook
type ApprovalHookFunc = protocol.ApprovalHookFunc
type ApprovalRequest = protocol.ApprovalRequest
type ApprovalDecision = protocol.ApprovalDecision

type AskHook = protocol.AskHook
type AskHookFunc = protocol.AskHookFunc
type AskRequest = protocol.AskRequest
type AskResponse = protocol.AskResponse
type AskQuestion = protocol.AskQuestion
type AskOption = protocol.AskOption
type AskAnswer = protocol.AskAnswer

// ModelDelta represents a single streaming increment from a custom Provider.
type ModelDelta struct {
	Text     string
	Thinking string
}

// ModelRequest is the normalized provider-agnostic LLM request passed to a custom Provider.
type ModelRequest struct {
	OutputSchema    string
	ThinkingBudget  int
	ReasoningEffort string
	Model           string
	System          string
	Messages        []Message
	Tools           []ToolSpec
	MaxTokens       int
	Temperature     *float64
	ExtraHeaders    map[string]string
}

// ModelResponse is the final assembled response returned by a custom Provider.
type ModelResponse struct {
	Text       string
	Thinking   string
	ToolCalls  []ToolCall
	Usage      Usage
	StopReason string
}

// Provider is the public streaming LLM provider contract for embedding custom models.
type Provider interface {
	Name() string
	Stream(ctx context.Context, req ModelRequest, onDelta func(ModelDelta)) (ModelResponse, error)
}

// ToolOutput supports inline model images in addition to text.
type ToolOutput = tools.Output
type ImageAttachment = protocol.ImageAttachment
type ToolResult = protocol.ToolResult

// Tool is the public interface for custom Go tools registered on an embedded Agent.
type Tool interface {
	Name() string
	Description() string
	Parameters() map[string]any
	RiskLevel() string
	ParallelSafe() bool
	Tainted() bool
	Execute(ctx context.Context, args map[string]any) (string, error)
}

// FuncTool is a struct-based Tool helper for external Go SDK consumers.
type FuncTool struct {
	OutputFn   func(context.Context, map[string]any) (ToolOutput, error)
	ToolName   string
	ToolDesc   string
	ToolParams map[string]any
	Risk       string
	Parallel   bool
	IsTainted  bool
	ExecuteFn  func(ctx context.Context, args map[string]any) (string, error)
}

func (f *FuncTool) Name() string               { return f.ToolName }
func (f *FuncTool) Description() string        { return f.ToolDesc }
func (f *FuncTool) Parameters() map[string]any { return f.ToolParams }
func (f *FuncTool) RiskLevel() string          { return cmp.Or(f.Risk, RiskExec) }
func (f *FuncTool) ParallelSafe() bool         { return f.Parallel }
func (f *FuncTool) Tainted() bool              { return f.IsTainted }
func (f *FuncTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	if f.OutputFn != nil {
		out, err := f.OutputFn(ctx, args)
		return out.Text, err
	}
	if f.ExecuteFn == nil {
		return "", fmt.Errorf("tool %q has no ExecuteFn or OutputFn configured", f.ToolName)
	}
	return f.ExecuteFn(ctx, args)
}
func (f *FuncTool) ExecuteOutput(ctx context.Context, args map[string]any) (ToolOutput, error) {
	if f.OutputFn != nil {
		return f.OutputFn(ctx, args)
	}
	text, err := f.Execute(ctx, args)
	return ToolOutput{Text: text}, err
}

// Options configures an embedded Mote Agent instance using only public SDK types.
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
	HTTPClient     *http.Client
	CustomProvider Provider
}

type providerAdapter struct {
	inner Provider
}

func (p providerAdapter) Name() string { return p.inner.Name() }

func (p providerAdapter) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	pubReq := ModelRequest{OutputSchema: req.OutputSchema, ThinkingBudget: req.ThinkingBudget, ReasoningEffort: req.ReasoningEffort,
		Model:        req.Model,
		System:       req.System,
		Messages:     req.Messages,
		Tools:        req.Tools,
		MaxTokens:    req.MaxTokens,
		Temperature:  req.Temperature,
		ExtraHeaders: req.ExtraHeaders,
	}
	var pubDelta func(ModelDelta)
	if onDelta != nil {
		pubDelta = func(d ModelDelta) {
			onDelta(llm.Delta{Text: d.Text, Thinking: d.Thinking})
		}
	}
	resp, err := p.inner.Stream(ctx, pubReq, pubDelta)
	if err != nil {
		return llm.Response{}, err
	}
	return llm.Response{
		Text:       resp.Text,
		Thinking:   resp.Thinking,
		ToolCalls:  resp.ToolCalls,
		Usage:      resp.Usage,
		StopReason: resp.StopReason,
	}, nil
}

type toolAdapter struct {
	inner Tool
}

func (t toolAdapter) Name() string               { return t.inner.Name() }
func (t toolAdapter) Description() string        { return t.inner.Description() }
func (t toolAdapter) Parameters() map[string]any { return t.inner.Parameters() }
func (t toolAdapter) RiskLevel() string          { return t.inner.RiskLevel() }
func (t toolAdapter) ParallelSafe() bool         { return t.inner.ParallelSafe() }
func (t toolAdapter) Tainted() bool              { return t.inner.Tainted() }
func (t toolAdapter) Execute(ctx context.Context, args map[string]any) (string, error) {
	return t.inner.Execute(ctx, args)
}

func (t toolAdapter) ExecuteOutput(ctx context.Context, args map[string]any) (ToolOutput, error) {
	if st, ok := t.inner.(tools.StructuredTool); ok {
		return st.ExecuteOutput(ctx, args)
	}
	text, err := t.Execute(ctx, args)
	return ToolOutput{Text: text}, err
}

var _ tools.Tool = toolAdapter{}

// Agent is the public Go SDK facade for embedding the Mote Agent kernel.
type Agent struct {
	rt *runtime.Runtime
}

// New initializes a new embedded Mote Agent kernel.
func New(ctx context.Context, opts Options) (*Agent, error) {
	var custom llm.Provider
	if opts.CustomProvider != nil {
		custom = providerAdapter{inner: opts.CustomProvider}
	}
	rt, err := runtime.New(ctx, runtime.Options{
		Workspace:      opts.Workspace,
		ConfigPath:     opts.ConfigPath,
		Provider:       opts.Provider,
		Model:          opts.Model,
		APIKey:         opts.APIKey,
		ApprovalMode:   opts.ApprovalMode,
		SandboxMode:    opts.SandboxMode,
		NoNetwork:      opts.NoNetwork,
		InMemoryStore:  opts.InMemoryStore,
		TrustProject:   opts.TrustProject,
		DisableMCP:     opts.DisableMCP,
		DisableTools:   opts.DisableTools,
		EnableFiles:    opts.EnableFiles,
		HTTPClient:     opts.HTTPClient,
		CustomProvider: custom,
	})
	if err != nil {
		return nil, err
	}
	return &Agent{rt: rt}, nil
}

// RegisterTool adds a custom Go tool to the embedded agent.
func (a *Agent) RegisterTool(t Tool) error {
	if t == nil {
		return fmt.Errorf("nil tool")
	}
	if ft, ok := t.(*FuncTool); ok && ft != nil && ft.ExecuteFn == nil && ft.OutputFn == nil {
		return fmt.Errorf("tool %q requires ExecuteFn or OutputFn", ft.ToolName)
	}
	return a.rt.Registry.Register(toolAdapter{inner: t})
}

// RunTurn executes a prompt in sessionID, streaming events to emit.
func (a *Agent) RunTurn(ctx context.Context, sessionID, prompt string, approval ApprovalHook, emit func(Event)) (TurnTrace, error) {
	return a.rt.RunTurn(ctx, runtime.TurnInput{
		SessionID:    sessionID,
		Prompt:       prompt,
		ApprovalHook: approval,
	}, emit)
}

// RunTurnWithImages is RunTurn with image attachments for vision-capable models.
func (a *Agent) RunTurnWithImages(ctx context.Context, sessionID, prompt string, images []ImageAttachment, approval ApprovalHook, emit func(Event)) (TurnTrace, error) {
	return a.rt.RunTurn(ctx, runtime.TurnInput{
		SessionID:    sessionID,
		Prompt:       prompt,
		Images:       images,
		ApprovalHook: approval,
	}, emit)
}

// RunStructured validates the final response against a JSON Schema and retries one invalid answer.
func (a *Agent) RunStructured(ctx context.Context, sessionID, prompt, schema string, approval ApprovalHook, emit func(Event)) (TurnTrace, error) {
	return a.rt.RunTurn(ctx, runtime.TurnInput{SessionID: sessionID, Prompt: prompt, OutputSchema: schema, ApprovalHook: approval}, emit)
}

// RunStructuredWithImages is RunStructured with image attachments.
func (a *Agent) RunStructuredWithImages(ctx context.Context, sessionID, prompt, schema string, images []ImageAttachment, approval ApprovalHook, emit func(Event)) (TurnTrace, error) {
	return a.rt.RunTurn(ctx, runtime.TurnInput{SessionID: sessionID, Prompt: prompt, Images: images, OutputSchema: schema, ApprovalHook: approval}, emit)
}

func (a *Agent) Steer(sessionID, instruction string) {
	a.rt.Steer(sessionID, instruction)
}

func (a *Agent) Cancel(sessionID string) bool {
	return a.rt.Cancel(sessionID)
}

func (a *Agent) Close() error {
	return a.rt.Close()
}

type Session = protocol.Session
type Artifact = protocol.Artifact

func (a *Agent) CreateSession(ctx context.Context, title string) (Session, error) {
	return a.EnsureSession(ctx, "", title)
}

func (a *Agent) ListSessions(ctx context.Context, limit int) ([]Session, error) {
	return a.rt.Store.ListSessions(ctx, limit)
}

func (a *Agent) ListMessages(ctx context.Context, id string) ([]Message, error) {
	return a.rt.Store.ListMessages(ctx, id)
}

func (a *Agent) Fork(ctx context.Context, id, messageID, title string) (Session, error) {
	return a.rt.Fork(ctx, id, messageID, title)
}

// Rewind returns the number of restored files, including partial progress on error.
func (a *Agent) Rewind(ctx context.Context, id, messageID string) (int, error) {
	return a.rt.Rewind(ctx, id, messageID)
}

// Upload requires EnableFiles and the built-in tools.
func (a *Agent) Upload(ctx context.Context, id, name string, data []byte) (Artifact, error) {
	return a.rt.Upload(ctx, id, name, data)
}

func (a *Agent) ListArtifacts(ctx context.Context, id string) ([]Artifact, error) {
	if !a.rt.FilesEnabled() {
		return nil, os.ErrPermission
	}
	return a.rt.Store.ListArtifacts(ctx, id)
}

func (a *Agent) GetArtifact(ctx context.Context, id, artifactID string) (Artifact, []byte, error) {
	if !a.rt.FilesEnabled() {
		return Artifact{}, nil, os.ErrPermission
	}
	return a.rt.Store.GetArtifact(ctx, id, artifactID)
}

// EnsureSession opens an existing session or creates one with the requested id.
func (a *Agent) EnsureSession(ctx context.Context, id, title string) (Session, error) {
	return a.rt.EnsureSession(ctx, id, title, "", "")
}

// Compact summarizes older turns and returns the new branch head.
func (a *Agent) Compact(ctx context.Context, id string) (string, error) {
	return a.rt.Compact(ctx, id)
}

type DoctorReport = runtime.DoctorReport
type SandboxStatus = runtime.SandboxStatus
type FileLimits = runtime.FileLimits
type PluginInfo = runtime.PluginInfo
type MCPServerStatus = mcp.ServerStatus

func (a *Agent) Doctor() DoctorReport         { return a.rt.Doctor() }
func (a *Agent) MCPStatus() []MCPServerStatus { return a.rt.MCP.Status() }

// GoalSpec configures a bounded multi-turn task.
type GoalSpec = runtime.GoalSpec
type GoalState = runtime.GoalState
type GoalStatus = runtime.GoalStatus

const (
	GoalRunning        = runtime.GoalRunning
	GoalCompleted      = runtime.GoalCompleted
	GoalBlocked        = runtime.GoalBlocked
	GoalCancelled      = runtime.GoalCancelled
	GoalBudgetExceeded = runtime.GoalBudgetExceeded
	GoalMaxCycles      = runtime.GoalMaxCycles
	GoalInterrupted    = runtime.GoalInterrupted
)

func (a *Agent) RunGoal(ctx context.Context, spec GoalSpec, emit func(Event)) (GoalState, error) {
	return a.rt.RunGoal(ctx, spec, emit)
}
func (a *Agent) GoalStatus(sessionID string) (GoalState, bool) { return a.rt.GoalStatus(sessionID) }
func (a *Agent) StopGoal(sessionID string) bool                { return a.rt.StopGoal(sessionID) }
