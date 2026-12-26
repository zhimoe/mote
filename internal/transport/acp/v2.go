package acp

import "context"

// v2Handler is the reserved implementation seam for ACP v2 (protocolVersion: 2).
//
// ACP v2 is intentionally NOT implemented yet. When v2 support is added,
// implement the following v2 protocol semantics here and bump
// MaxSupportedProtocolVersion to ProtocolVersionV2 in protocol.go:
//   - Nested v2 AgentCapabilities / SessionCapabilities object markers (e.g. session.mcp.stdio)
//   - Asynchronous session/prompt acknowledgment paired with state_update notifications
//   - ID-keyed upsert/patch semantics (messageId, toolCallId, planId; omitted=keep, null=clear)
//   - Display-only terminal_update notifications and strict type:"stdio" MCP server config
//   - Forward-compatible enum/union handling and ResumeSessionRequest replayFrom semantics
type v2Handler struct {
	server *Server
}

func newV2Handler(s *Server) *v2Handler {
	return &v2Handler{server: s}
}

func (*v2Handler) Version() ProtocolVersion {
	return ProtocolVersionV2
}

func (*v2Handler) InitializeResult(_ ClientCapabilities) map[string]any {
	// Reserved for ACP v2 capability advertisement.
	return nil
}

func (h *v2Handler) Handle(_ context.Context, req rpcFrame) {
	h.server.replyError(req.ID, &acpError{
		Code:    errCodeMethodNotFound,
		Message: "ACP v2 is reserved and not yet implemented; negotiate protocolVersion 1",
	})
}
