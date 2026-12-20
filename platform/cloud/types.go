package cloud

import (
	"time"
)

// User is a platform account.
type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// Session is one cloud conversation bound to a dedicated sandbox workspace.
type Session struct {
	ID               string
	UserID           string
	Title            string
	Preview          string
	SelectedSkillIDs []string
	SelectedMCPIDs   []string
	Model            string
	SandboxID        string
	SandboxURL       string
	SandboxToken     string
	ConfigHash       string
	Status           string
	ActiveTurnID     string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	LastMessageAt    *time.Time
}

// SessionView is the API representation of a session.
type SessionView struct {
	ID               string     `json:"id"`
	Title            string     `json:"title"`
	Preview          string     `json:"preview"`
	SelectedSkillIDs []string   `json:"selected_skill_ids"`
	SelectedMCPIDs   []string   `json:"selected_mcp_ids"`
	Model            string     `json:"model"`
	Status           string     `json:"status"`
	ActiveTurnID     string     `json:"active_turn_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	LastMessageAt    *time.Time `json:"last_message_at,omitempty"`
}

// View converts a Session to its API representation.
func (s Session) View() SessionView {
	skills, mcps := s.SelectedSkillIDs, s.SelectedMCPIDs
	if skills == nil {
		skills = []string{}
	}
	if mcps == nil {
		mcps = []string{}
	}
	return SessionView{
		ID: s.ID, Title: s.Title, Preview: s.Preview, SelectedSkillIDs: skills, SelectedMCPIDs: mcps,
		Model: s.Model, Status: s.Status, ActiveTurnID: s.ActiveTurnID,
		CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt, LastMessageAt: s.LastMessageAt,
	}
}

// ToolCall mirrors the persisted Mote assistant tool call.
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	RawArgs   string         `json:"raw_args,omitempty"`
}

// ToolResult mirrors the persisted Mote tool result message.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	Content    string `json:"content"`
	IsError    bool   `json:"is_error,omitempty"`
	Status     string `json:"status,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// StoredMessage mirrors one canonical Mote branch message.
type StoredMessage struct {
	ID         string         `json:"id"`
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	Thinking   string         `json:"thinking,omitempty"`
	Kind       string         `json:"kind,omitempty"`
	ToolCalls  []ToolCall     `json:"tool_calls,omitempty"`
	ToolResult *ToolResult    `json:"tool_result,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// FileRecord is a platform-managed input upload or archived output artifact.
type FileRecord struct {
	ID               string
	SessionID        string
	UserID           string
	Name             string
	Kind             string // input | output
	ContentType      string
	Size             int64
	SHA256           string
	ObjectKey        string
	Status           string // uploaded | attached | ready
	WorkerArtifactID string
	WorkerPath       string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// FileView is the API representation of a file.
type FileView struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	Kind             string    `json:"kind"`
	ContentType      string    `json:"content_type"`
	Size             int64     `json:"size"`
	SHA256           string    `json:"sha256"`
	Status           string    `json:"status"`
	WorkerPath       string    `json:"worker_path,omitempty"`
	WorkerArtifactID string    `json:"worker_artifact_id,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// View converts a FileRecord to its API representation.
func (f FileRecord) View() FileView {
	return FileView{
		ID: f.ID, Name: f.Name, Kind: f.Kind, ContentType: f.ContentType, Size: f.Size,
		SHA256: f.SHA256, Status: f.Status, WorkerPath: f.WorkerPath,
		WorkerArtifactID: f.WorkerArtifactID, CreatedAt: f.CreatedAt,
	}
}

// Skill is a user-uploaded skill package in the personal center.
type Skill struct {
	ID          string
	UserID      string
	Slug        string
	Name        string
	Description string
	Enabled     bool
	Version     int
	FileCount   int
	SizeBytes   int64
	ObjectKey   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// SkillView is the API representation of a skill.
type SkillView struct {
	ID          string          `json:"id"`
	Slug        string          `json:"slug"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Enabled     bool            `json:"enabled"`
	Builtin     bool            `json:"builtin"`
	Version     int             `json:"version"`
	FileCount   int             `json:"file_count"`
	SizeBytes   int64           `json:"size_bytes"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	SKILLMD     string          `json:"skill_md,omitempty"`
	Files       []SkillFileView `json:"files,omitempty"`
}

// SkillFileView describes one file inside a skill package.
type SkillFileView struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Content string `json:"content,omitempty"`
}

// MCPSecret holds decrypted secret maps for an MCP server configuration.
type MCPSecret struct {
	Headers   map[string]string `json:"headers,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	encrypted string
}

// MCPServer is a personal MCP server configuration.
type MCPServer struct {
	ID                  string
	UserID              string
	Slug                string
	Name                string
	Transport           string // http | stdio
	URL                 string
	Command             string
	Args                []string
	Secrets             MCPSecret
	Enabled             bool
	RequireConfirmation bool
	TimeoutSec          int
	LastStatus          string
	LastError           string
	LastToolCount       int
	LastTestedAt        *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// MCPView is the API-safe representation of an MCP server (no secret values).
type MCPView struct {
	ID                  string     `json:"id"`
	Slug                string     `json:"slug"`
	Name                string     `json:"name"`
	Transport           string     `json:"transport"`
	URL                 string     `json:"url,omitempty"`
	Command             string     `json:"command,omitempty"`
	Args                []string   `json:"args"`
	HeaderKeys          []string   `json:"header_keys"`
	EnvKeys             []string   `json:"env_keys"`
	Enabled             bool       `json:"enabled"`
	RequireConfirmation bool       `json:"require_confirmation"`
	TimeoutSec          int        `json:"timeout_sec"`
	LastStatus          string     `json:"last_status,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	LastToolCount       int        `json:"last_tool_count"`
	LastTestedAt        *time.Time `json:"last_tested_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// View converts an MCPServer to its API-safe representation.
func (m MCPServer) View() MCPView {
	args := m.Args
	if args == nil {
		args = []string{}
	}
	headers := sortedKeys(m.Secrets.Headers)
	env := sortedKeys(m.Secrets.Env)
	return MCPView{
		ID: m.ID, Slug: m.Slug, Name: m.Name, Transport: m.Transport, URL: m.URL, Command: m.Command, Args: args,
		HeaderKeys: headers, EnvKeys: env, Enabled: m.Enabled, RequireConfirmation: m.RequireConfirmation,
		TimeoutSec: m.TimeoutSec, LastStatus: m.LastStatus, LastError: m.LastError, LastToolCount: m.LastToolCount,
		LastTestedAt: m.LastTestedAt, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
}

// MCPTool is a tool advertised by a probed MCP server.
type MCPTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// MCPTestResult reports a live MCP handshake result.
type MCPTestResult struct {
	OK        bool      `json:"ok"`
	Tools     []MCPTool `json:"tools"`
	Error     string    `json:"error,omitempty"`
	LatencyMS int64     `json:"latency_ms"`
}

// WorkerEvent is an event or pending interaction reported by a Mote worker.
type WorkerEvent struct {
	Seq     int64          `json:"seq,omitempty"`
	Type    string         `json:"type,omitempty"`
	TurnID  string         `json:"turn_id,omitempty"`
	Payload map[string]any `json:"payload,omitempty"`
}

// WorkerState mirrors the Mote session state endpoint.
type WorkerState struct {
	SessionID        string        `json:"session_id,omitempty"`
	Busy             bool          `json:"busy"`
	ActiveTurnID     string        `json:"active_turn_id,omitempty"`
	LastSeq          int64         `json:"last_seq"`
	Draft            string        `json:"draft,omitempty"`
	Provider         string        `json:"provider,omitempty"`
	Model            string        `json:"model,omitempty"`
	ThinkingLevel    string        `json:"thinking_level,omitempty"`
	Mode             string        `json:"mode,omitempty"`
	PendingApprovals []WorkerEvent `json:"pending_approvals"`
	PendingAsks      []WorkerEvent `json:"pending_asks"`
}

// SessionState is the API state view for a loaded session.
type SessionState struct {
	Online           bool             `json:"online"`
	Busy             bool             `json:"busy"`
	ActiveTurnID     string           `json:"active_turn_id,omitempty"`
	LastSeq          int64            `json:"last_seq"`
	Draft            string           `json:"draft,omitempty"`
	Provider         string           `json:"provider,omitempty"`
	Model            string           `json:"model,omitempty"`
	PendingApprovals []map[string]any `json:"pending_approvals"`
	PendingAsks      []map[string]any `json:"pending_asks"`
}

// RuntimeSkill describes one skill visible to a session runtime.
type RuntimeSkill struct {
	ID          string `json:"id,omitempty"`
	Slug        string `json:"slug,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source,omitempty"`
	Builtin     bool   `json:"builtin,omitempty"`
}

// RuntimeMCP describes one MCP server configured for a session.
type RuntimeMCP struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
	ToolCount int    `json:"tool_count"`
	Error     string `json:"error,omitempty"`
	Status    string `json:"status,omitempty"`
}

// SessionRuntime describes the capabilities currently attached to a session.
type SessionRuntime struct {
	Model  string         `json:"model"`
	Skills []RuntimeSkill `json:"skills"`
	MCP    []RuntimeMCP   `json:"mcp"`
}

// SessionDetail is returned when opening a conversation.
type SessionDetail struct {
	Session  SessionView     `json:"session"`
	Messages []StoredMessage `json:"messages"`
	Files    []FileView      `json:"files"`
	State    SessionState    `json:"state"`
	Runtime  SessionRuntime  `json:"runtime"`
}

// UserUsage summarizes personal usage for the account page.
type UserUsage struct {
	Sessions     int   `json:"sessions"`
	Files        int   `json:"files"`
	StorageBytes int64 `json:"storage_bytes"`
	Skills       int   `json:"skills"`
	MCPServers   int   `json:"mcp_servers"`
}

// Capabilities exposes non-secret platform capabilities to the frontend.
type Capabilities struct {
	AppName    string `json:"app_name"`
	Version    string `json:"version"`
	Model      string `json:"model"`
	LLM        string `json:"llm_provider"`
	DemoMCPURL string `json:"demo_mcp_url,omitempty"`
	Features   struct {
		MCPHTTP      bool `json:"mcp_http"`
		MCPStdio     bool `json:"mcp_stdio"`
		SkillsUpload bool `json:"skills_upload"`
		Approvals    bool `json:"approvals"`
	} `json:"features"`
	Limits struct {
		MaxUploadBytes int64 `json:"max_upload_bytes"`
		MaxArtifacts   int   `json:"max_session_artifacts"`
		MaxSkillBytes  int64 `json:"max_skill_bytes"`
	} `json:"limits"`
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
