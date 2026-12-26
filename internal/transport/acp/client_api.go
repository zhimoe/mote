package acp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// ErrClientCapabilityUnsupported is returned when an agent attempts to call a
// client-side ACP v1 method (fs/* or terminal/*) that the client did not advertise.
var ErrClientCapabilityUnsupported = errors.New("acp client capability not supported")

// TerminalCreateRequest configures a client-managed ACP v1 terminal/create call.
type TerminalCreateRequest struct {
	SessionID       string            `json:"sessionId"`
	Command         string            `json:"command"`
	Args            []string          `json:"args,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	CWD             string            `json:"cwd,omitempty"`
	OutputByteLimit int               `json:"outputByteLimit,omitzero"`
}

// TerminalExitStatus describes the completion state of a client-managed terminal.
type TerminalExitStatus struct {
	ExitCode *int   `json:"exitCode,omitempty"`
	Signal   string `json:"signal,omitempty"`
}

// TerminalOutputResult is returned by client terminal/output.
type TerminalOutputResult struct {
	Output     string              `json:"output"`
	Truncated  bool                `json:"truncated,omitzero"`
	ExitStatus *TerminalExitStatus `json:"exitStatus,omitempty"`
}

// RequestPermission calls the ACP v1 client method `session/request_permission`.
func (s *Server) RequestPermission(
	ctx context.Context,
	sessionID string,
	toolCall map[string]any,
	options []PermissionOption,
) (PermissionOutcome, error) {
	resp, err := s.callClient(ctx, "session/request_permission", map[string]any{
		"sessionId": sessionID,
		"toolCall":  toolCall,
		"options":   options,
	})
	if err != nil {
		return PermissionOutcome{}, err
	}
	if resp.Error != nil {
		return PermissionOutcome{}, &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	return parsePermissionOutcome(resp.Result), nil
}

func parsePermissionOutcome(result any) PermissionOutcome {
	m, _ := result.(map[string]any)
	outcomeMap, _ := m["outcome"].(map[string]any)
	if outcomeMap == nil {
		if rawOutcome, ok := m["outcome"].(string); ok {
			return PermissionOutcome{Outcome: rawOutcome}
		}
		return PermissionOutcome{Outcome: "cancelled"}
	}
	kind, _ := outcomeMap["outcome"].(string)
	optID, _ := outcomeMap["optionId"].(string)
	if kind == "cancelled" {
		return PermissionOutcome{Outcome: "cancelled"}
	}
	if optID != "" {
		return PermissionOutcome{Outcome: "selected", OptionID: optID}
	}
	return PermissionOutcome{Outcome: "cancelled"}
}

func validateClientFilePath(path string) error {
	if !filepath.IsAbs(path) {
		return invalidParams("path must be absolute")
	}
	cleaned := filepath.ToSlash(filepath.Clean(path))
	for seg := range strings.SplitSeq(cleaned, "/") {
		if seg == ".git" {
			return invalidParams("access to .git metadata is not permitted")
		}
	}
	return nil
}

// ReadTextFile invokes the optional ACP v1 client method `fs/read_text_file`.
func (s *Server) ReadTextFile(ctx context.Context, sessionID, path string, line, limit int) (string, error) {
	if !s.ClientCapabilities().FS.ReadTextFile {
		return "", fmt.Errorf("%w: fs.readTextFile", ErrClientCapabilityUnsupported)
	}
	if err := validateClientFilePath(path); err != nil {
		return "", err
	}
	params := map[string]any{
		"sessionId": sessionID,
		"path":      path,
	}
	if line > 0 {
		params["line"] = line
	}
	if limit > 0 {
		params["limit"] = limit
	}
	resp, err := s.callClient(ctx, "fs/read_text_file", params)
	if err != nil {
		return "", err
	}
	if resp.Error != nil {
		return "", &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	m, ok := resp.Result.(map[string]any)
	if !ok {
		return "", errors.New("fs/read_text_file returned malformed result")
	}
	content, ok := m["content"].(string)
	if !ok {
		return "", errors.New("fs/read_text_file result missing content")
	}
	return content, nil
}

// WriteTextFile invokes the optional ACP v1 client method `fs/write_text_file`.
func (s *Server) WriteTextFile(ctx context.Context, sessionID, path, content string) error {
	if !s.ClientCapabilities().FS.WriteTextFile {
		return fmt.Errorf("%w: fs.writeTextFile", ErrClientCapabilityUnsupported)
	}
	if err := validateClientFilePath(path); err != nil {
		return err
	}
	resp, err := s.callClient(ctx, "fs/write_text_file", map[string]any{
		"sessionId": sessionID,
		"path":      path,
		"content":   content,
	})
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	return nil
}

// CreateTerminal invokes the optional ACP v1 client method `terminal/create`.
func (s *Server) CreateTerminal(ctx context.Context, req TerminalCreateRequest) (string, error) {
	if !s.ClientCapabilities().Terminal {
		return "", fmt.Errorf("%w: terminal", ErrClientCapabilityUnsupported)
	}
	if strings.TrimSpace(req.Command) == "" {
		return "", invalidParams("terminal command is required")
	}
	if req.CWD != "" && !filepath.IsAbs(req.CWD) {
		return "", invalidParams("terminal cwd must be absolute")
	}
	params := map[string]any{
		"sessionId": req.SessionID,
		"command":   req.Command,
	}
	if len(req.Args) > 0 {
		params["args"] = req.Args
	}
	if len(req.Env) > 0 {
		envList := make([]map[string]string, 0, len(req.Env))
		for _, k := range slices.Sorted(maps.Keys(req.Env)) {
			envList = append(envList, map[string]string{"name": k, "value": req.Env[k]})
		}
		params["env"] = envList
	}
	if req.CWD != "" {
		params["cwd"] = req.CWD
	}
	if req.OutputByteLimit > 0 {
		params["outputByteLimit"] = req.OutputByteLimit
	}
	resp, err := s.callClient(ctx, "terminal/create", params)
	if err != nil {
		return "", err
	}
	if resp.Error != nil {
		return "", &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	m, _ := resp.Result.(map[string]any)
	termID, _ := m["terminalId"].(string)
	if termID == "" {
		return "", fmt.Errorf("terminal/create returned empty terminalId")
	}
	return termID, nil
}

// TerminalOutput invokes the optional ACP v1 client method `terminal/output`.
func (s *Server) TerminalOutput(ctx context.Context, sessionID, terminalID string) (TerminalOutputResult, error) {
	if !s.ClientCapabilities().Terminal {
		return TerminalOutputResult{}, fmt.Errorf("%w: terminal", ErrClientCapabilityUnsupported)
	}
	resp, err := s.callClient(ctx, "terminal/output", map[string]any{
		"sessionId":  sessionID,
		"terminalId": terminalID,
	})
	if err != nil {
		return TerminalOutputResult{}, err
	}
	if resp.Error != nil {
		return TerminalOutputResult{}, &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	m, _ := resp.Result.(map[string]any)
	out := TerminalOutputResult{
		Output:    stringField(m, "output"),
		Truncated: boolField(m, "truncated"),
	}
	if statusMap, ok := m["exitStatus"].(map[string]any); ok {
		out.ExitStatus = parseTerminalExitStatus(statusMap)
	}
	return out, nil
}

// WaitForTerminalExit invokes the optional ACP v1 client method `terminal/wait_for_exit`.
func (s *Server) WaitForTerminalExit(ctx context.Context, sessionID, terminalID string) (TerminalExitStatus, error) {
	if !s.ClientCapabilities().Terminal {
		return TerminalExitStatus{}, fmt.Errorf("%w: terminal", ErrClientCapabilityUnsupported)
	}
	resp, err := s.callClient(ctx, "terminal/wait_for_exit", map[string]any{
		"sessionId":  sessionID,
		"terminalId": terminalID,
	})
	if err != nil {
		return TerminalExitStatus{}, err
	}
	if resp.Error != nil {
		return TerminalExitStatus{}, &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	m, ok := resp.Result.(map[string]any)
	if !ok {
		return TerminalExitStatus{}, errors.New("terminal/wait_for_exit returned malformed result")
	}
	return *parseTerminalExitStatus(m), nil
}

// KillTerminal invokes the optional ACP v1 client method `terminal/kill`.
func (s *Server) KillTerminal(ctx context.Context, sessionID, terminalID string) error {
	if !s.ClientCapabilities().Terminal {
		return fmt.Errorf("%w: terminal", ErrClientCapabilityUnsupported)
	}
	resp, err := s.callClient(ctx, "terminal/kill", map[string]any{
		"sessionId":  sessionID,
		"terminalId": terminalID,
	})
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	return nil
}

// ReleaseTerminal invokes the optional ACP v1 client method `terminal/release`.
func (s *Server) ReleaseTerminal(ctx context.Context, sessionID, terminalID string) error {
	if !s.ClientCapabilities().Terminal {
		return fmt.Errorf("%w: terminal", ErrClientCapabilityUnsupported)
	}
	resp, err := s.callClient(ctx, "terminal/release", map[string]any{
		"sessionId":  sessionID,
		"terminalId": terminalID,
	})
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return &acpError{Code: resp.Error.Code, Message: resp.Error.Message, Data: resp.Error.Data}
	}
	return nil
}

func parseTerminalExitStatus(m map[string]any) *TerminalExitStatus {
	st := &TerminalExitStatus{
		Signal: stringField(m, "signal"),
	}
	if v, ok := m["exitCode"]; ok && v != nil {
		switch n := v.(type) {
		case float64:
			st.ExitCode = new(int(n))
		case int:
			st.ExitCode = new(n)
		}
	}
	return st
}
