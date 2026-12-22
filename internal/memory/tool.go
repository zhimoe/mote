package memory

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

// Register registers the built-in `memory` tool for reading and updating
// durable personal memories across sessions.
func Register(reg *tools.Registry) {
	reg.MustRegister(&tools.FuncTool{
		ToolName:      "memory",
		PromptSnippet: "Save, list, or delete durable cross-session personal memories (standing preferences, frequently used URLs/services)",
		PromptGuidelines: []string{
			"Before asking the user which service, URL, or preference to use (e.g. which webmail, OA, or internal portal URL), check <personal_memory> first and use the remembered entry directly.",
			"Use memory(action=save) ONLY for durable cross-session user preferences, standing facts (frequently used URLs, services, preferred tools/accounts), or information the user explicitly asks to remember permanently across sessions. Use importance=3 for key daily URLs/systems and core preferences, 2 for useful habits, 1 for minor notes.",
			"NEVER call memory(action=save) for ephemeral in-conversation instructions, temporary values/codes/identifiers, single-task parameters, or session-scoped context (conversation history already retains those for the current session), and never store passwords, API keys, tokens, cookies, or OTP/verification codes.",
		},
		ToolDesc: "Manage durable cross-session personal memories stored in ~/.config/mote/memories.json and automatically injected into future sessions ranked by importance. Use action=save ONLY for long-term user preferences, standing facts, or explicitly requested durable memory — NEVER for temporary values, ephemeral in-conversation instructions, or session-scoped context. Actions: save (create or update a memory), list (inspect saved memories), delete (remove by id).",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"save", "list", "delete"},
					"description": "Operation to perform",
				},
				"text": map[string]any{
					"type":        "string",
					"description": "Concise, durable memory text (for action=save), e.g. '常用邮箱地址：https://mail.company.com'",
				},
				"category": map[string]any{
					"type":        "string",
					"enum":        []string{"url", "preference", "workflow", "fact"},
					"description": "Optional category (auto-detected as 'url' when text contains an http(s) URL)",
				},
				"importance": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     3,
					"description": "Importance level: 3=high (key daily URLs/systems & core preferences), 2=medium (default), 1=low",
				},
				"id": map[string]any{
					"type":        "string",
					"description": "Memory ID (optional for action=save to update an existing entry; required for action=delete)",
				},
			},
			"required": []string{"action"},
		},
		Risk: protocol.RiskWrite,
		RiskFn: func(args map[string]any) string {
			action, _ := args["action"].(string)
			if strings.EqualFold(strings.TrimSpace(action), "list") {
				return protocol.RiskRead
			}
			return protocol.RiskWrite
		},
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			action, _ := args["action"].(string)
			normAction := strings.ToLower(strings.TrimSpace(action))
			if tools.IsReadOnly(ctx) && normAction != "list" {
				return "", fmt.Errorf("memory action %q is not allowed in read-only or plan mode", action)
			}
			switch normAction {
			case "save":
				text, _ := args["text"].(string)
				category, _ := args["category"].(string)
				id, _ := args["id"].(string)
				imp := parseIntArg(args["importance"])
				saved, err := Save(Entry{
					ID:         id,
					Text:       text,
					Category:   category,
					Importance: imp,
					Enabled:    true,
					Source:     "agent",
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Saved personal memory %s [%s][%s]: %s", saved.ID, importanceLabel(saved.Importance), saved.Category, saved.Text), nil
			case "list":
				list, err := List()
				if err != nil {
					return "", err
				}
				if len(list) == 0 {
					return "No personal memories saved.", nil
				}
				var b strings.Builder
				for _, entry := range list {
					status := "enabled"
					if !entry.Enabled {
						status = "disabled"
					}
					cat := cmp.Or(strings.TrimSpace(entry.Category), "fact")
					fmt.Fprintf(&b, "- %s [%s][%s][%s] %s\n", entry.ID, importanceLabel(entry.Importance), cat, status, entry.Text)
				}
				return strings.TrimSpace(b.String()), nil
			case "delete":
				id, _ := args["id"].(string)
				if err := Delete(id); err != nil {
					return "", err
				}
				return fmt.Sprintf("Deleted personal memory %s", strings.TrimSpace(id)), nil
			default:
				return "", fmt.Errorf("unsupported memory action %q (expected save, list, or delete)", action)
			}
		},
	})
}

func parseIntArg(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}
