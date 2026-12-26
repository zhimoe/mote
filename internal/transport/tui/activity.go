package tui

import (
	"fmt"
	"strings"
)

// toolKind is the protocol-level semantic kind of a tool, decoupled from TUI
// grouping buckets (toolCategory). This mirrors Ris's 10-variant ToolKind so
// both CLIs share the same classification contract.
type toolKind int

const (
	toolKindOther toolKind = iota
	toolKindRead
	toolKindEdit
	toolKindExec
	toolKindSearch
	toolKindFetch
	toolKindTask
	toolKindSkill
	toolKindPlan
	toolKindMcp
)

func toolKindOf(name string) toolKind {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "read_file", "read", "read_image", "list_dir", "list_directory", "ls":
		return toolKindRead
	case "write_file", "write", "edit_file", "edit", "apply_patch", "delete_file", "move_file":
		return toolKindEdit
	case "run_command", "bash", "write_stdin", "bash_output", "kill_shell", "shell", "shell_output", "shell_kill":
		return toolKindExec
	case "grep", "glob", "find", "web_search":
		return toolKindSearch
	case "web_fetch", "browser":
		return toolKindFetch
	case "spawn_agent", "wait_agent", "send_agent", "cancel_agent", "list_agents", "agent_changes", "merge_agent", "ask_parent", "answer_agent", "task":
		return toolKindTask
	case "load_skill", "read_skill_resource", "use_skill":
		return toolKindSkill
	case "update_plan", "update_steps", "update_focus":
		return toolKindPlan
	case "mcp_search_tools", "mcp_list_resources", "mcp_read_resource", "mcp_list_prompts", "mcp_get_prompt":
		return toolKindMcp
	}
	if strings.HasPrefix(n, "mcp__") {
		return toolKindMcp
	}
	return toolKindOther
}

func isSilentMetaTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "update_plan", "update_steps", "update_focus", "tool_search", "mcp_search_tools":
		return true
	default:
		return false
	}
}

func isGitReadTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "git_status", "git_diff", "git_log":
		return true
	default:
		return false
	}
}

func isWebTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "web_fetch", "web_search", "browser":
		return true
	default:
		return false
	}
}

func isSubagentSpawnTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "spawn_agent", "task":
		return true
	default:
		return false
	}
}

// activityCounts summarizes the tools executed after a thinking block so the
// collapsed thought header reads cleanly: "Thought for 4s, ran 5 shell commands".
type activityCounts struct {
	searches int
	reads    int
	listings int
	shell    int
	edits    int
	web      int
	git      int
	mcp      int
	agents   int
	other    int
	failed   int
}

func (a *activityCounts) addTool(name string) {
	n := strings.ToLower(strings.TrimSpace(name))
	if isSilentMetaTool(n) {
		return
	}
	switch n {
	case "grep":
		a.searches++
	case "read_file", "read", "read_image":
		a.reads++
	case "glob", "list_dir", "list_directory", "ls", "find":
		a.listings++
	case "run_command", "bash", "bash_output", "kill_shell", "write_stdin", "shell", "shell_output", "shell_kill":
		a.shell++
	case "write_file", "write", "edit_file", "edit", "apply_patch", "delete_file", "move_file":
		a.edits++
	case "web_fetch", "web_search", "browser":
		a.web++
	case "git_status", "git_diff", "git_log", "git_commit":
		a.git++
	default:
		switch toolKindOf(n) {
		case toolKindMcp:
			a.mcp++
		case toolKindTask:
			a.agents++
		default:
			a.other++
		}
	}
}

func (a *activityCounts) addFailure() {
	a.failed++
}

func (a activityCounts) summary() string {
	var parts []string
	add := func(n int, one, format string) {
		if n <= 0 {
			return
		}
		if n == 1 {
			parts = append(parts, one)
			return
		}
		parts = append(parts, fmt.Sprintf(format, n))
	}
	add(a.searches, "searched for 1 pattern", "searched for %d patterns")
	add(a.reads, "read 1 file", "read %d files")
	add(a.listings, "listed 1 directory", "listed %d directories")
	add(a.shell, "ran 1 shell command", "ran %d shell commands")
	add(a.edits, "edited 1 file", "edited %d files")
	add(a.web, "checked 1 web source", "checked %d web sources")
	add(a.git, "checked git", "ran %d git operations")
	add(a.mcp, "queried 1 MCP tool", "queried %d MCP tools")
	add(a.agents, "ran 1 subagent", "ran %d subagents")
	add(a.other, "ran 1 other tool", "ran %d other tools")
	out := strings.Join(parts, ", ")
	if a.failed > 0 {
		if out != "" {
			out += " · "
		}
		out += fmt.Sprintf("%d failed", a.failed)
	}
	return out
}

func (m *model) noteToolActivity(name string) {
	if m.thoughtEntry < 0 || m.thoughtEntry >= len(m.entries) {
		return
	}
	e := &m.entries[m.thoughtEntry]
	if e.kind != entryThinking {
		return
	}
	e.activity.addTool(name)
	e.invalidate()
}

func (m *model) noteToolFailure() {
	if m.thoughtEntry < 0 || m.thoughtEntry >= len(m.entries) {
		return
	}
	e := &m.entries[m.thoughtEntry]
	if e.kind != entryThinking {
		return
	}
	e.activity.addFailure()
	e.invalidate()
}

func toolFocusPhrase(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "read_file", "read", "read_image":
		return "Reading file"
	case "write_file", "write":
		return "Writing file"
	case "edit_file", "edit", "apply_patch":
		return "Editing file"
	case "delete_file", "move_file":
		return "Updating files"
	case "glob", "list_dir", "list_directory", "ls", "find":
		return "Listing files"
	case "grep", "tool_search", "mcp_search_tools":
		return "Searching code"
	case "run_command", "bash", "bash_output", "kill_shell", "write_stdin", "shell", "shell_output", "shell_kill":
		return "Running command"
	case "update_plan", "update_steps", "update_focus":
		return "Updating steps"
	case "web_fetch":
		return "Fetching web page"
	case "web_search":
		return "Searching web"
	case "browser":
		return "Browsing web"
	case "git_status", "git_diff", "git_log":
		return "Checking git"
	case "git_commit":
		return "Committing changes"
	case "spawn_agent", "task":
		return "Running subagent"
	case "wait_agent":
		return "Waiting for subagent"
	case "send_agent", "merge_agent", "agent_changes", "list_agents", "cancel_agent", "answer_agent":
		return "Coordinating subagents"
	case "load_skill", "read_skill_resource", "use_skill":
		return "Loading skill"
	case "memory":
		return "Updating memory"
	case "":
		return "Working"
	}
	if toolKindOf(n) == toolKindMcp {
		return "Querying MCP"
	}
	return "Running " + name
}
