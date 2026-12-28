package acp

import (
	"context"
	"fmt"
	"math"
)

// ProtocolVersion identifies an Agent Client Protocol major version.
type ProtocolVersion int

const (
	// ProtocolVersionV1 is the stable ACP v1 wire protocol.
	ProtocolVersionV1 ProtocolVersion = 1
	// ProtocolVersionV2 is reserved for future ACP v2 support (not yet implemented).
	ProtocolVersionV2 ProtocolVersion = 2

	// MaxSupportedProtocolVersion is the highest ACP version implemented by this server.
	MaxSupportedProtocolVersion = ProtocolVersionV1
)

// Standard JSON-RPC 2.0 and ACP v1 error codes.
const (
	errCodeParse            = -32700
	errCodeInvalidRequest   = -32600
	errCodeMethodNotFound   = -32601
	errCodeInvalidParams    = -32602
	errCodeInternal         = -32603
	errCodeAuthRequired     = -32000
	errCodeResourceNotFound = -32002
)

type rpcFrame struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id,omitempty"`
	Method  string         `json:"method,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
	Result  any            `json:"result,omitempty"`
	Error   *rpcError      `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type acpError struct {
	Code    int
	Message string
	Data    any
}

func (e *acpError) Error() string { return e.Message }

func invalidParams(msg string) error {
	return &acpError{Code: errCodeInvalidParams, Message: msg}
}

func methodNotFound(method string) error {
	return &acpError{Code: errCodeMethodNotFound, Message: fmt.Sprintf("unsupported ACP method %q", method)}
}

func resourceNotFound(msg string) error {
	return &acpError{Code: errCodeResourceNotFound, Message: msg}
}

// NegotiateProtocolVersion resolves the client's requested protocolVersion against
// the versions implemented by this server. Per ACP, if the client requests a higher
// version than supported (e.g. 2), the server replies with MaxSupportedProtocolVersion (1)
// so the client can either proceed on v1 or close the connection.
func NegotiateProtocolVersion(raw any) (ProtocolVersion, error) {
	if raw == nil {
		return ProtocolVersionV1, nil
	}
	var requested int
	switch v := raw.(type) {
	case int:
		requested = v
	case int64:
		requested = int(v)
	case float64:
		if math.Trunc(v) != v || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, invalidParams("protocolVersion must be an integer")
		}
		requested = int(v)
	default:
		return 0, invalidParams("protocolVersion must be an integer")
	}
	if requested < int(ProtocolVersionV1) {
		return 0, invalidParams("protocolVersion must be >= 1")
	}
	if requested > int(MaxSupportedProtocolVersion) {
		return MaxSupportedProtocolVersion, nil
	}
	return ProtocolVersion(requested), nil
}

// protocolHandler isolates version-specific ACP request handling so v2 can be
// added in v2.go without disturbing v1 wire semantics.
type protocolHandler interface {
	Version() ProtocolVersion
	InitializeResult(clientCaps ClientCapabilities) map[string]any
	Handle(ctx context.Context, req rpcFrame)
}

// ClientInfo describes the connected ACP client (editor/IDE).
type ClientInfo struct {
	Name    string `json:"name,omitempty"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version,omitempty"`
}

// ClientFSCapabilities describes optional editor filesystem hooks.
type ClientFSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile,omitzero"`
	WriteTextFile bool `json:"writeTextFile,omitzero"`
}

// ClientCapabilities captures the capabilities advertised by the client during initialize.
type ClientCapabilities struct {
	FS       ClientFSCapabilities `json:"fs,omitzero"`
	Terminal bool                 `json:"terminal,omitzero"`
}

// AgentInfo describes this ACP agent.
type AgentInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// AuthMethod describes one advertised authentication mechanism.
type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionMode describes one selectable operating/permission mode.
type SessionMode struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionModeState reports the active and available session modes.
type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

// SessionConfigSelectOption is one selectable option in a select SessionConfigOption.
type SessionConfigSelectOption struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionConfigOption describes a session-level dynamic configuration control.
type SessionConfigOption struct {
	ID           string                      `json:"id"`
	Name         string                      `json:"name"`
	Description  string                      `json:"description,omitempty"`
	Category     string                      `json:"category,omitempty"`
	Type         string                      `json:"type"`
	CurrentValue string                      `json:"currentValue"`
	Options      []SessionConfigSelectOption `json:"options,omitempty"`
}

// SessionInfo is one ACP v1 session/list entry.
type SessionInfo struct {
	SessionID string `json:"sessionId"`
	CWD       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// ToolCallLocation identifies a file/line touched by a tool call.
type ToolCallLocation struct {
	Path string `json:"path"`
	Line int    `json:"line,omitzero"`
}

// PlanEntry is one checklist item in an ACP v1 `plan` session update.
type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

// AvailableCommandInput describes optional input hints for a slash command.
type AvailableCommandInput struct {
	Hint string `json:"hint"`
}

// AvailableCommand describes one slash command exposed via available_commands_update.
type AvailableCommand struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Input       *AvailableCommandInput `json:"input,omitempty"`
}

// PermissionOption is one choice presented in session/request_permission.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// PermissionOutcome captures the decoded result of session/request_permission.
type PermissionOutcome struct {
	Outcome  string `json:"outcome"` // "selected" | "cancelled"
	OptionID string `json:"optionId,omitempty"`
}

// MCPServerConfig captures one validated ACP v1 session mcpServers entry.
type MCPServerConfig struct {
	Type    string            `json:"type,omitempty"`
	Name    string            `json:"name"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
}
