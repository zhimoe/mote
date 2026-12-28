package tui

import (
	"encoding/json/v2"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/workspace"
)

func redactExportMessages(red *security.Redactor, msgs []protocol.Message) []protocol.Message {
	out := make([]protocol.Message, len(msgs))
	for i, msg := range msgs {
		msg.Images = nil
		if red != nil {
			msg.Content, _ = red.RedactString(msg.Content)
			msg.Thinking, _ = red.RedactString(msg.Thinking)
			if len(msg.Metadata) > 0 {
				msg.Metadata = red.RedactMap(msg.Metadata)
			}
			if len(msg.ToolCalls) > 0 {
				calls := make([]protocol.ToolCall, len(msg.ToolCalls))
				copy(calls, msg.ToolCalls)
				for j := range calls {
					calls[j].Arguments = red.RedactMap(calls[j].Arguments)
				}
				msg.ToolCalls = calls
			}
		}
		if msg.ToolRes != nil {
			cp := *msg.ToolRes
			cp.Images = nil
			if red != nil {
				cp.Content, _ = red.RedactString(cp.Content)
			}
			msg.ToolRes = &cp
		}
		out[i] = msg
	}
	return out
}

func (m *model) cmdExport(arg string) {
	if m.busy || m.asyncOp != "" {
		m.appendError("Finish or cancel the current operation before exporting")
		return
	}
	sess, err := m.rt.Store.GetSession(m.ctx, m.sessionID)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	if m.rt.Redactor != nil {
		sess.Title, _ = m.rt.Redactor.RedactString(sess.Title)
	}
	msgs, err := m.rt.Store.ListBranch(m.ctx, m.sessionID, "")
	if err != nil {
		m.appendError(err.Error())
		return
	}
	msgs = redactExportMessages(m.rt.Redactor, msgs)
	path := strings.TrimSpace(arg)
	if path == "" {
		path = fmt.Sprintf("mote-session-%s.md", shortID(m.sessionID))
	}
	if strings.ContainsAny(path, "\x00\r\n") {
		m.appendError("invalid export path")
		return
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" {
		path += ".md"
		ext = ".md"
	}
	var data []byte
	switch ext {
	case ".md", ".markdown":
		data = []byte(exportMarkdown(sess, msgs))
	case ".jsonl":
		data, err = exportJSONL(sess, msgs)
	case ".html", ".htm":
		data = []byte(exportHTML(sess, msgs))
	default:
		m.appendError("unsupported export format " + ext + " (use .md, .jsonl, or .html)")
		return
	}
	if err != nil {
		m.appendError(err.Error())
		return
	}
	if len(data) > workspace.MaxFileBytes {
		m.appendError(fmt.Sprintf("export exceeds %d bytes", workspace.MaxFileBytes))
		return
	}
	rel, err := workspace.Relative(m.rt.Config.Workspace, path)
	if err != nil || rel == "." {
		m.appendError("export path must be inside the workspace")
		return
	}
	root, err := os.OpenRoot(m.rt.Config.Workspace)
	if err != nil {
		m.appendError(err.Error())
		return
	}
	defer func() { _ = root.Close() }()
	if err := workspace.Replace(root, rel, workspace.Image{Data: data, Mode: 0600, Exists: true}); err != nil {
		m.appendError(err.Error())
		return
	}
	m.nextCmd = m.showToast(fmt.Sprintf("Exported %d bytes to %s · may contain sensitive data", len(data), rel), false)
}

func exportMarkdown(sess protocol.Session, msgs []protocol.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Mote session: %s\n\n", sessionTitle(sess.Title))
	fmt.Fprintf(&b, "- Session: `%s`\n- Provider: `%s`\n- Model: `%s`\n- Exported: %s\n\n", sess.ID, sess.Provider, sess.Model, time.Now().UTC().Format(time.RFC3339))
	for _, msg := range msgs {
		switch msg.Role {
		case protocol.RoleUser:
			fmt.Fprintf(&b, "## User\n\n%s\n\n", msg.Content)
			if len(msg.Images) > 0 {
				fmt.Fprintf(&b, "_%d image(s) attached_\n\n", len(msg.Images))
			}
		case protocol.RoleAssistant:
			fmt.Fprintf(&b, "## Assistant\n\n")
			if strings.TrimSpace(msg.Thinking) != "" {
				fmt.Fprintf(&b, "<details><summary>Thinking</summary>\n\n%s\n\n</details>\n\n", msg.Thinking)
			}
			if strings.TrimSpace(msg.Content) != "" {
				fmt.Fprintf(&b, "%s\n\n", msg.Content)
			}
			for _, call := range msg.ToolCalls {
				fmt.Fprintf(&b, "### Tool call: %s\n\n~~~json\n%s\n~~~\n\n", call.Name, protocol.MarshalJSONString(call.Arguments))
			}
		case protocol.RoleTool:
			if msg.ToolRes == nil {
				continue
			}
			fmt.Fprintf(&b, "### Tool result: %s\n\n~~~\n%s\n~~~\n\n", msg.ToolRes.Name, msg.ToolRes.Content)
		}
	}
	return b.String()
}

func exportJSONL(sess protocol.Session, msgs []protocol.Message) ([]byte, error) {
	header, err := json.Marshal(map[string]any{
		"type": "session", "id": sess.ID, "title": sess.Title,
		"provider": sess.Provider, "model": sess.Model, "created_at": sess.CreatedAt,
	})
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.Write(header)
	b.WriteByte('\n')
	for _, msg := range msgs {
		b.WriteString(protocol.MarshalJSONString(msg))
		b.WriteByte('\n')
	}
	return []byte(b.String()), nil
}

func exportHTML(sess protocol.Session, msgs []protocol.Message) string {
	var b strings.Builder
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>")
	b.WriteString(html.EscapeString(sessionTitle(sess.Title)))
	b.WriteString("</title><style>body{font:15px/1.5 system-ui,sans-serif;max-width:900px;margin:40px auto;padding:0 16px}pre{white-space:pre-wrap;background:#f4f4f4;padding:12px;border-radius:8px}.user{color:#075}.assistant{color:#123}</style></head><body>")
	fmt.Fprintf(&b, "<h1>Mote session: %s</h1><p><code>%s</code> · %s/%s</p>", html.EscapeString(sessionTitle(sess.Title)), html.EscapeString(sess.ID), html.EscapeString(sess.Provider), html.EscapeString(sess.Model))
	for _, msg := range msgs {
		class := "user"
		switch msg.Role {
		case protocol.RoleAssistant:
			class = "assistant"
		case protocol.RoleTool:
			class = "tool"
		}
		fmt.Fprintf(&b, "<section class=\"%s\"><h2>%s</h2>", class, html.EscapeString(string(msg.Role)))
		if strings.TrimSpace(msg.Thinking) != "" {
			fmt.Fprintf(&b, "<details><summary>Thinking</summary><pre>%s</pre></details>", html.EscapeString(msg.Thinking))
		}
		if strings.TrimSpace(msg.Content) != "" {
			fmt.Fprintf(&b, "<pre>%s</pre>", html.EscapeString(msg.Content))
		}
		if msg.ToolRes != nil {
			fmt.Fprintf(&b, "<pre>%s</pre>", html.EscapeString(msg.ToolRes.Content))
		}
		for _, call := range msg.ToolCalls {
			fmt.Fprintf(&b, "<pre>%s %s</pre>", html.EscapeString(call.Name), html.EscapeString(protocol.MarshalJSONString(call.Arguments)))
		}
		b.WriteString("</section>")
	}
	b.WriteString("</body></html>")
	return b.String()
}
