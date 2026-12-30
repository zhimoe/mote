package protocol

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"
)

// EventType defines the unified streaming event protocol shared by TUI, Web SSE/WS,
// JSON-RPC stdio, ACP, and the Go/Python SDKs.
type EventType string

const (
	EventTurnStart        EventType = "turn_start"
	EventTextDelta        EventType = "text_delta"
	EventThinkingDelta    EventType = "thinking_delta"
	EventToolOutputDelta  EventType = "tool_output_delta"
	EventToolCallStart    EventType = "tool_call_start"
	EventToolCallProgress EventType = "tool_call_progress" // Reserved for wire compatibility.
	EventToolCallResult   EventType = "tool_call_result"
	EventApprovalRequired EventType = "approval_required"
	EventApprovalResolved EventType = "approval_resolved"
	EventAskRequired      EventType = "ask_required"
	EventAskResolved      EventType = "ask_resolved"
	EventPlanUpdated      EventType = "plan_updated"
	EventCompaction       EventType = "compaction"
	EventSubagentUpdate   EventType = "subagent_update" // Reserved for wire compatibility.
	EventSteerInjected    EventType = "steer_injected"
	EventQueueUpdate      EventType = "queue_update"
	EventUsage            EventType = "usage"
	EventAudit            EventType = "audit" // Streamed over JSON-RPC audit.stream; HTTP queries /api/v1/audit.
	EventNotice           EventType = "notice"
	EventError            EventType = "error"
	EventDone             EventType = "done"
)

// Event is a single structured item emitted by the Agent Engine.
type Event struct {
	Seq       int64          `json:"seq,omitzero"`
	ID        string         `json:"id,omitempty"`
	SessionID string         `json:"session_id"`
	TurnID    string         `json:"turn_id,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
	Type      EventType      `json:"type"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// Role identifies a chat participant.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ImageAttachment holds an inline base64-encoded image attached to a user turn.
type ImageAttachment struct {
	MIMEType string `json:"mime_type"`
	Data     string `json:"data"` // base64
	Path     string `json:"path,omitempty"`
}

// ToolCall represents a model-requested tool invocation.
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	RawArgs   string         `json:"raw_args,omitempty"`
}

// ToolResult represents the output returned to the model for a ToolCall.
type ToolResult struct {
	Images     []ImageAttachment `json:"images,omitempty"`
	Status     ToolStatus        `json:"status,omitempty"`
	ExitCode   *int              `json:"exit_code,omitempty"`
	TimedOut   bool              `json:"timed_out,omitzero"`
	ToolCallID string            `json:"tool_call_id"`
	Name       string            `json:"name"`
	Content    string            `json:"content"`
	IsError    bool              `json:"is_error,omitzero"`
	Tainted    bool              `json:"tainted,omitzero"`
	SpillPath  string            `json:"spill_path,omitempty"`
	DurationMS int64             `json:"duration_ms,omitzero"`
}

// Message is a single conversation item persisted in the session tree.
type Message struct {
	ID        string            `json:"id"`
	ParentID  string            `json:"parent_id,omitempty"`
	SessionID string            `json:"session_id"`
	Role      Role              `json:"role"`
	Content   string            `json:"content,omitempty"`
	Thinking  string            `json:"thinking,omitempty"`
	Images    []ImageAttachment `json:"images,omitempty"`
	ToolCalls []ToolCall        `json:"tool_calls,omitempty"`
	ToolRes   *ToolResult       `json:"tool_result,omitempty"`
	Kind      string            `json:"kind,omitempty"` // "", "compaction", "steer", "agent_report", "local_init"
	Metadata  map[string]any    `json:"metadata,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// SearchText returns the text fields of a message that transcript search
// indexes: content, thinking, tool results and tool call names/arguments.
func (m Message) SearchText() string {
	var b strings.Builder
	b.WriteString(m.Content)
	b.WriteString("\n")
	b.WriteString(m.Thinking)
	if m.ToolRes != nil {
		b.WriteString("\n")
		b.WriteString(m.ToolRes.Content)
	}
	for _, call := range m.ToolCalls {
		b.WriteString("\n")
		b.WriteString(call.Name)
		b.WriteString(" ")
		b.WriteString(MarshalJSONString(call.Arguments))
	}
	return strings.TrimSpace(b.String())
}

// Usage tracks token and cost accounting for a model call or turn.
type Usage struct {
	InputTokens      int     `json:"input_tokens,omitzero"`
	OutputTokens     int     `json:"output_tokens,omitzero"`
	CacheReadTokens  int     `json:"cache_read_tokens,omitzero"`
	CacheWriteTokens int     `json:"cache_write_tokens,omitzero"`
	ReasoningTokens  int     `json:"reasoning_tokens,omitzero"`
	CostUSD          float64 `json:"cost_usd,omitzero"`
}

func (u *Usage) Add(other Usage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.CacheWriteTokens += other.CacheWriteTokens
	u.ReasoningTokens += other.ReasoningTokens
	u.CostUSD += other.CostUSD
}

// SessionSettings holds session-scoped overrides that must survive restarts
// and stay isolated from other sessions using the same provider profile.
type SessionSettings struct {
	ThinkingLevel       string     `json:"thinking_level,omitempty"`
	DisabledTools       []string   `json:"disabled_tools,omitempty"`
	PlanActive          bool       `json:"plan_active,omitzero"`
	PlanPrevMode        string     `json:"plan_prev_mode,omitempty"`
	PlanDraft           string     `json:"plan_draft,omitempty"`
	PlanItems           []PlanItem `json:"plan_items,omitempty"`
	AgentScopeSet       bool       `json:"agent_scope_set,omitzero"`
	AgentAllowedSet     bool       `json:"agent_allowed_set,omitzero"`
	AgentAllowedTools   []string   `json:"agent_allowed_tools,omitempty"`
	AgentMode           string     `json:"agent_mode,omitempty"`
	AgentReadOnly       bool       `json:"agent_read_only,omitzero"`
	AgentDepth          int        `json:"agent_depth,omitzero"`
	AgentIsolated       bool       `json:"agent_isolated,omitzero"`
	AgentBaseCommit     string     `json:"agent_base_commit,omitempty"`
	AgentChangedFiles   []string   `json:"agent_changed_files,omitempty"`
	AgentPatch          string     `json:"agent_patch,omitempty"`
	AgentPatchTruncated bool       `json:"agent_patch_truncated,omitzero"`
	AgentWorktreeMerged bool       `json:"agent_worktree_merged,omitzero"`
}

// Clone returns a copy that does not share slices with the receiver.
func (s SessionSettings) Clone() SessionSettings {
	s.DisabledTools = slices.Clone(s.DisabledTools)
	s.PlanItems = slices.Clone(s.PlanItems)
	s.AgentAllowedTools = slices.Clone(s.AgentAllowedTools)
	s.AgentChangedFiles = slices.Clone(s.AgentChangedFiles)
	return s
}

// Session represents a persistent conversation tree.
type Session struct {
	ID             string          `json:"id"`
	Title          string          `json:"title"`
	Workspace      string          `json:"workspace"`
	Provider       string          `json:"provider"`
	Model          string          `json:"model"`
	HeadEventID    string          `json:"head_event_id,omitempty"`
	ParentSession  string          `json:"parent_session,omitempty"`
	AgentProfile   string          `json:"agent_profile,omitempty"`
	PermissionMode string          `json:"permission_mode,omitempty"`
	Settings       SessionSettings `json:"settings,omitzero"`
	MessageCount   int             `json:"message_count,omitzero"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// FileSnapshot records content-addressed before/after state for crash-safe rewind.
type FileSnapshot struct {
	ID          string    `json:"id"`
	SessionID   string    `json:"session_id"`
	MessageID   string    `json:"message_id"`
	Path        string    `json:"path"`
	BeforeMode  *uint32   `json:"before_mode,omitempty"`
	Pending     bool      `json:"pending,omitzero"`
	BeforeHash  string    `json:"before_hash,omitempty"`
	BeforeExist bool      `json:"before_exist"`
	AfterHash   string    `json:"after_hash,omitempty"`
	AfterExist  bool      `json:"after_exist"`
	CreatedAt   time.Time `json:"created_at"`
}

// ToolTrace records execution metrics for a single tool call inside a TurnTrace.
type ToolTrace struct {
	ExitCode   *int           `json:"exit_code,omitempty"`
	TimedOut   bool           `json:"timed_out,omitzero"`
	CallID     string         `json:"call_id"`
	ToolName   string         `json:"tool_name"`
	RiskLevel  RiskLevel      `json:"risk_level"`
	Args       map[string]any `json:"args,omitempty"`
	DurationMS int64          `json:"duration_ms"`
	Status     ToolStatus     `json:"status"`
	Error      string         `json:"error,omitempty"`
}

// TurnTransition records one explicit continue/retry/recovery decision inside a turn.
type TurnTransition struct {
	Step   int    `json:"step"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// TurnTrace captures end-to-end observability for a single agent turn.
type TurnTrace struct {
	TurnID                    string           `json:"turn_id"`
	SessionID                 string           `json:"session_id"`
	Provider                  string           `json:"provider"`
	Model                     string           `json:"model"`
	UserInput                 string           `json:"user_input"`
	Steps                     int              `json:"steps"`
	Usage                     Usage            `json:"usage"`
	Tools                     []ToolTrace      `json:"tools,omitempty"`
	Transitions               []TurnTransition `json:"transitions,omitempty"`
	PrefixDigest              string           `json:"prefix_digest,omitempty"`
	StopReason                StopReason       `json:"stop_reason"`
	Error                     string           `json:"error,omitempty"`
	StartedAt                 time.Time        `json:"started_at"`
	FinishedAt                time.Time        `json:"finished_at"`
	DurationMS                int64            `json:"duration_ms"`
	TimeToFirstTokenMS        int64            `json:"time_to_first_token_ms,omitzero"`
	TimeToFirstToolMS         int64            `json:"time_to_first_tool_ms,omitzero"`
	TimeToFirstUsefulResultMS int64            `json:"time_to_first_useful_result_ms,omitzero"`
	ModelDurationMS           int64            `json:"model_duration_ms,omitzero"`
	ToolDurationMS            int64            `json:"tool_duration_ms,omitzero"`
	ApprovalWaitMS            int64            `json:"approval_wait_ms,omitzero"`
	ModelRounds               int              `json:"model_rounds,omitzero"`
	ToolCalls                 int              `json:"tool_calls,omitzero"`
	CacheHitTokens            int              `json:"cache_hit_tokens,omitzero"`
	Tainted                   bool             `json:"tainted,omitzero"`
}

// TurnRun identifies a turn accepted by the HTTP runtime across connections.
type TurnRun struct {
	TurnID     string     `json:"turn_id"`
	SessionID  string     `json:"session_id"`
	Status     RunStatus  `json:"status"`
	StopReason StopReason `json:"stop_reason,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt time.Time  `json:"finished_at,omitzero"`
}

const (
	TurnRunQueued      = "queued"
	TurnRunRunning     = "running"
	TurnRunFinished    = "finished"
	TurnRunInterrupted = "interrupted"
)

// AuditEvent is an append-only security audit record.
type AuditEvent struct {
	ID          string         `json:"id"`
	Timestamp   time.Time      `json:"timestamp"`
	SessionID   string         `json:"session_id,omitempty"`
	TurnID      string         `json:"turn_id,omitempty"`
	Category    string         `json:"category"` // "tool" | "permission" | "sandbox" | "redaction" | "auth" | "trust" | "plugin" | "mcp"
	Action      string         `json:"action"`
	Outcome     string         `json:"outcome"` // "allow" | "deny" | "prompt_allow" | "prompt_deny" | "ok" | "error" | "redacted"
	RiskLevel   string         `json:"risk_level,omitempty"`
	Actor       string         `json:"actor,omitempty"` // "agent" | "user" | "plugin" | "subagent" | "system"
	Target      string         `json:"target,omitempty"`
	Details     map[string]any `json:"details,omitempty"`
	SandboxMode string         `json:"sandbox_mode,omitempty"`
}

// PlanItem represents one task in the agent's live plan board.
type PlanItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"` // "pending" | "in_progress" | "completed" | "failed" | "skipped"
}

// RiskLevel classifies the side-effect level of a tool.
const (
	RiskRead  = "read"
	RiskWrite = "write"
	RiskExec  = "exec"
)

// ApprovalDecision is returned by an ApprovalHook.
type ApprovalDecision struct {
	Approved    bool   `json:"approved"`
	AlwaysAllow bool   `json:"always_allow,omitzero"`
	Reason      string `json:"reason,omitempty"`
}

// PermissionProvenance explains which deterministic policy stage produced a decision.
type PermissionProvenance struct {
	Stage  string `json:"stage"`
	Rule   string `json:"rule,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// ApprovalRequest describes an action awaiting human-in-the-loop approval.
type ApprovalRequest struct {
	ID         string               `json:"id"`
	SessionID  string               `json:"session_id"`
	TurnID     string               `json:"turn_id,omitempty"`
	ToolName   string               `json:"tool_name"`
	RiskLevel  string               `json:"risk_level"`
	Summary    string               `json:"summary"`
	Reason     string               `json:"reason,omitempty"`
	Provenance PermissionProvenance `json:"provenance,omitzero"`
	Diff       string               `json:"diff,omitempty"`
	Args       map[string]any       `json:"args,omitempty"`
}

// ApprovalHook abstracts human-in-the-loop approval across CLI TUI, Web UI, ACP, and Python SDK.
type ApprovalHook interface {
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// ApprovalHookFunc adapts a function to ApprovalHook.
type ApprovalHookFunc func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)

func (f ApprovalHookFunc) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	return f(ctx, req)
}

// AskOption is one selectable choice in a structured question.
type AskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AskQuestion describes one structured question presented to the user.
type AskQuestion struct {
	ID         string      `json:"id"`
	Header     string      `json:"header,omitempty"`
	Question   string      `json:"question"`
	Options    []AskOption `json:"options,omitempty"`
	Multiple   bool        `json:"multiple,omitzero"`
	AllowOther bool        `json:"allow_other,omitzero"`
}

// AskAnswer captures the user's response to one AskQuestion.
type AskAnswer struct {
	ID         string   `json:"id"`
	Selected   []string `json:"selected,omitempty"`
	CustomText string   `json:"custom_text,omitempty"`
	Cancelled  bool     `json:"cancelled,omitzero"`
}

// AskRequest represents a structured question from the agent (`ask_question` tool).
type AskRequest struct {
	ID         string        `json:"id"`
	SessionID  string        `json:"session_id"`
	Question   string        `json:"question,omitempty"`
	Options    []string      `json:"options,omitempty"`
	Multiple   bool          `json:"multiple,omitzero"`
	AllowOther bool          `json:"allow_other,omitzero"`
	Questions  []AskQuestion `json:"questions,omitempty"`
}

// AskResponse is the user's answer to an AskRequest.
type AskResponse struct {
	Answer    string      `json:"answer,omitempty"`
	Answers   []AskAnswer `json:"answers,omitempty"`
	Cancelled bool        `json:"cancelled,omitzero"`
}

// AskHook abstracts interactive user clarification across all transports.
type AskHook interface {
	Ask(ctx context.Context, req AskRequest) (AskResponse, error)
}

// AskHookFunc adapts a function to AskHook.
type AskHookFunc func(ctx context.Context, req AskRequest) (AskResponse, error)

func (f AskHookFunc) Ask(ctx context.Context, req AskRequest) (AskResponse, error) {
	return f(ctx, req)
}

// ToolSpec describes a tool's schema for LLM providers.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// MarshalJSONString marshals v to a compact deterministic JSON string, returning "{}" on error.
func MarshalJSONString(v any) string {
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return "{}"
	}
	return string(b)
}

// Artifact describes a versioned file. The download always returns the bytes
// registered under ID, even if the working copy is subsequently changed.
type Artifact struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Kind      string    `json:"kind"`
	Size      int       `json:"size"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

// FileDiff represents a single session-scoped file change computed from snapshots.
type FileDiff struct {
	SnapshotID string `json:"snapshot_id"`
	MessageID  string `json:"message_id"`
	Path       string `json:"path"`
	Status     string `json:"status"` // "added" | "modified" | "deleted"
	Binary     bool   `json:"binary,omitzero"`
	Truncated  bool   `json:"truncated,omitzero"`
	Additions  int    `json:"additions,omitzero"`
	Deletions  int    `json:"deletions,omitzero"`
	Patch      string `json:"patch,omitempty"`
}

// SessionDiff aggregates session-level file diffs without requiring Git.
type SessionDiff struct {
	SessionID string     `json:"session_id"`
	Files     []FileDiff `json:"files"`
}

// RewindFilePreview describes how one file would be affected by a rewind.
type RewindFilePreview struct {
	Path     string `json:"path"`
	Action   string `json:"action"` // "restore" | "delete" | "unchanged"
	Conflict bool   `json:"conflict,omitzero"`
	Reason   string `json:"reason,omitempty"`
}

// RewindPreview summarizes a read-only dry-run of Engine.Rewind.
type RewindPreview struct {
	SessionID       string              `json:"session_id"`
	TargetMessageID string              `json:"target_message_id"`
	CanRewind       bool                `json:"can_rewind"`
	Reason          string              `json:"reason,omitempty"`
	Files           []RewindFilePreview `json:"files"`
	Note            string              `json:"note,omitempty"`
}

// SearchHit identifies one session matching a full-text message search.
type SearchHit struct {
	SessionID string    `json:"session_id"`
	MessageID string    `json:"message_id"`
	Snippet   string    `json:"snippet"`
	CreatedAt time.Time `json:"created_at"`
}

// QueuedPrompt represents a pending mid-turn steer or post-turn follow-up message.
type QueuedPrompt struct {
	RequestID string            `json:"-"`
	Schema    string            `json:"-"`
	ID        string            `json:"id"`
	SessionID string            `json:"session_id"`
	Kind      string            `json:"kind"` // "steer" | "followup"
	Text      string            `json:"text"`
	Images    []ImageAttachment `json:"images,omitempty"`
	CreatedAt time.Time         `json:"created_at,omitzero"`
}
