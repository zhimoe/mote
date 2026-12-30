package memory

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

// Register registers the built-in `memory` tool without an attached workspace
// (user-scoped personal memories only).
func Register(reg *tools.Registry) {
	RegisterForWorkspace(reg, "")
}

// RegisterForWorkspace registers the built-in `memory` tool supporting both
// project-isolated memories (for workspace's canonical Git/directory root) and
// cross-project user personal memories.
func RegisterForWorkspace(reg *tools.Registry, workspace string) {
	ws := strings.TrimSpace(workspace)
	reg.MustRegister(&tools.FuncTool{
		ToolName:      "memory",
		PromptSnippet: "Save, list, or delete durable project-isolated or cross-project personal memories",
		PromptGuidelines: []string{
			"Before asking the user which service, URL, project convention, or preference to use, check <project_memory> and <personal_memory> first and apply the remembered entry directly.",
			"Use memory(action=save) ONLY for durable cross-session knowledge: set scope=\"project\" for repository-specific architecture, build/test commands, conventions, and pitfalls (isolated to the current project/Git repo); set scope=\"user\" for cross-project personal preferences and standing user/company URLs or services. Use importance=3 for critical rules/daily URLs, 2 for useful habits, 1 for minor notes.",
			"NEVER call memory(action=save) for ephemeral in-conversation instructions, temporary values/codes/identifiers, single-task parameters, or session-scoped context (conversation history already retains those for the current session), and never store passwords, API keys, tokens, cookies, or OTP/verification codes.",
		},
		ToolDesc: "Manage durable cross-session memories ranked by importance and automatically injected into future sessions (<project_memory> for the current repository and <personal_memory> across all projects). Stored under ~/.config/mote/ without polluting workspace Git status. Use action=save ONLY for durable project conventions/facts (scope=\"project\") or long-term personal preferences/URLs (scope=\"user\") — NEVER for temporary values or single-turn instructions. Actions: save (create or update), list (inspect saved memories), delete (remove by id).",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"save", "list", "delete"},
					"description": "Operation to perform",
				},
				"scope": map[string]any{
					"type":        "string",
					"enum":        []string{ScopeProject, ScopeUser, ScopeAll},
					"description": "Memory scope: 'project' (isolated to current repository/workspace; default for save when inside a workspace), 'user' (global across all projects), or 'all' (for action=list to inspect both).",
				},
				"text": map[string]any{
					"type":        "string",
					"description": "Concise, durable memory text (for action=save), e.g. '本项目沙箱验收需加 MOTE_REQUIRE_NATIVE=1' or '常用邮箱地址：https://mail.company.com'",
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
					"description": "Importance level: 3=high (critical repo rules / key daily URLs & core preferences), 2=medium (default), 1=low",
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
			rawScope, _ := args["scope"].(string)
			normScope := strings.ToLower(strings.TrimSpace(rawScope))

			switch normAction {
			case "save":
				targetScope := normScope
				if targetScope == "" {
					if ws != "" {
						targetScope = ScopeProject
					} else {
						targetScope = ScopeUser
					}
				}
				entry := Entry{
					ID:         stringArg(args["id"]),
					Text:       stringArg(args["text"]),
					Category:   stringArg(args["category"]),
					Importance: parseIntArg(args["importance"]),
					Enabled:    true,
					Source:     "agent",
				}
				switch targetScope {
				case ScopeProject:
					if ws == "" {
						return "", fmt.Errorf("project-scoped memory requires an active workspace; use scope=%q", ScopeUser)
					}
					saved, err := SaveProject(ws, entry)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("Saved project memory %s [project][%s][%s]: %s", saved.ID, importanceLabel(saved.Importance), saved.Category, saved.Text), nil
				case ScopeUser:
					saved, err := Save(entry)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("Saved personal memory %s [user][%s][%s]: %s", saved.ID, importanceLabel(saved.Importance), saved.Category, saved.Text), nil
				default:
					return "", fmt.Errorf("unsupported memory scope %q for save (expected %q or %q)", rawScope, ScopeProject, ScopeUser)
				}

			case "list":
				targetScope := normScope
				if targetScope == "" {
					if ws != "" {
						targetScope = ScopeAll
					} else {
						targetScope = ScopeUser
					}
				}
				var sections []string
				switch targetScope {
				case ScopeProject:
					if ws == "" {
						return "", fmt.Errorf("project-scoped memory requires an active workspace; use scope=%q", ScopeUser)
					}
					projList, err := ListProject(ws)
					if err != nil {
						return "", err
					}
					if len(projList) == 0 {
						return "No project memories saved for this workspace.", nil
					}
					sections = append(sections, formatToolList("Project memories", ScopeProject, projList))
				case ScopeUser:
					userList, err := List()
					if err != nil {
						return "", err
					}
					if len(userList) == 0 {
						return "No personal memories saved.", nil
					}
					sections = append(sections, formatToolList("Personal memories", ScopeUser, userList))
				case ScopeAll:
					if ws != "" {
						projList, err := ListProject(ws)
						if err != nil {
							return "", err
						}
						if len(projList) > 0 {
							sections = append(sections, formatToolList("Project memories", ScopeProject, projList))
						}
					}
					userList, err := List()
					if err != nil {
						return "", err
					}
					if len(userList) > 0 {
						sections = append(sections, formatToolList("Personal memories", ScopeUser, userList))
					}
					if len(sections) == 0 {
						return "No project or personal memories saved.", nil
					}
				default:
					return "", fmt.Errorf("unsupported memory scope %q for list (expected %q, %q, or %q)", rawScope, ScopeProject, ScopeUser, ScopeAll)
				}
				return strings.Join(sections, "\n\n"), nil

			case "delete":
				id := stringArg(args["id"])
				deletedScope, err := DeleteScoped(ws, normScope, id)
				if err != nil {
					return "", err
				}
				if deletedScope == ScopeProject {
					return fmt.Sprintf("Deleted project memory %s", id), nil
				}
				return fmt.Sprintf("Deleted personal memory %s", id), nil

			default:
				return "", fmt.Errorf("unsupported memory action %q (expected save, list, or delete)", action)
			}
		},
	})
}

func formatToolList(header, scope string, list []Entry) string {
	var b strings.Builder
	b.WriteString("# " + header + "\n")
	for _, entry := range list {
		status := "enabled"
		if !entry.Enabled {
			status = "disabled"
		}
		cat := cmp.Or(strings.TrimSpace(entry.Category), "fact")
		fmt.Fprintf(&b, "- %s [%s][%s][%s][%s] %s\n", entry.ID, scope, importanceLabel(entry.Importance), cat, status, entry.Text)
	}
	return strings.TrimSpace(b.String())
}

func stringArg(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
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
