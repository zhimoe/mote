package tui

import (
	"cmp"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
)

type slashCommand struct {
	group string
	name  string
	args  string
	desc  string
}

var slashCommands = []slashCommand{
	{"Coding", "init", "[apply|cancel]", "Preview project instructions for AGENTS.md"},
	{"Models", "context", "", "Estimate context use by source"},
	{"Models", "login", "", "Connect DeepSeek, OpenAI, Anthropic, or an OpenAI-compatible provider"},
	{"Models", "status", "", "Show workspace, session, model, mode, and usage"},
	{"Sessions", "session", "", "Show the current session summary"},
	{"Sessions", "name", "<title>", "Rename the current session"},
	{"Sessions", "new", "", "Start a new session"},
	{"Sessions", "resume", "[id] [--all]", "Resume a saved session (Ctrl+A toggles all workspaces)"},
	{"Coding", "changes", "[reject] <id> [hunks]", "Review or reject file changes"},
	{"Sessions", "rewind", "[message-id]", "Restore files and transcript to an earlier message"},
	{"Sessions", "undo", "", "Undo the last user turn and restore workspace files (reversible with /redo)"},
	{"Sessions", "redo", "", "Re-apply the most recently undone turn and its file changes"},
	{"Sessions", "btw", "<question>", "Ask a read-only side question without polluting conversation history"},
	{"Coding", "diff", "[staged|path]", "Show the workspace git diff"},
	{"Sessions", "copy", "[last|user|tool|selection|code]", "Copy transcript text to the clipboard"},
	{"Extensions", "tools", "[+name|-name|reset]", "List or toggle tools for this session"},
	{"System", "trust", "[status|allow|deny]", "Show or update workspace trust"},
	{"Models", "logout", "[provider]", "Remove a provider credential"},
	{"Coding", "plan", "[task|edit|approve|off]", "Enter read-only plan mode, edit in $EDITOR, or approve a plan"},
	{"Coding", "goal", "[status|stop|--verify <cmd> [--cycles N] [--budget $] <goal>]", "Run a multi-cycle autonomous goal with verification gate"},
	{"Coding", "review", "[staged|path]", "Review the current diff in a read-only turn"},
	{"Coding", "tasks", "[list|log <id> [page]|stop|run|tty|send|eof]", "Manage background shell jobs"},
	{"Coding", "agents", "[list|report|wait|send|answer|stop|steer|diff|merge|discard]", "Manage child subagent sessions"},
	{"Sessions", "search", "<query>", "Search the current session transcript"},
	{"Sessions", "transcript", "", "Open a frozen, scrollable transcript view"},
	{"Sessions", "settings", "", "Review and change session and UI settings"},
	{"Sessions", "export", "[path.md|.jsonl|.html]", "Export the transcript into the workspace"},
	{"Coding", "paste", "[clear]", "Attach a PNG image from the clipboard"},
	{"Coding", "queue", "[prompt]", "Manage queued messages or queue a follow-up after the active turn"},
	{"Models", "model", "[provider] [model]", "Show or switch the active model"},
	{"Models", "thinking", "[level]", "Set reasoning effort for this model"},
	{"Models", "mode", "<auto|yolo>", "Switch approval mode (use /plan for read-only planning)"},
	{"Coding", "expand", "[last|all|collapse]", "Expand or collapse thinking and tool output"},
	{"Sessions", "compact", "", "Summarize older turns to free context"},
	{"Sessions", "fork", "[title]", "Fork this session"},
	{"Sessions", "clear", "", "Clear the transcript"},
	{"Extensions", "skills", "", "List discovered Agent Skills"},
	{"Extensions", "plugins", "", "List MoeJS plugins"},
	{"Extensions", "mcp", "", "List MCP servers"},
	{"System", "audit", "", "Show recent security audit events"},
	{"System", "doctor", "", "Show provider, sandbox, tools, and MCP status"},
	{"Extensions", "reload", "", "Reload skills, plugins, MCP, and instructions"},
	{"System", "help", "[group|command]", "Browse commands and shortcuts"},
	{"System", "quit", "", "Exit mote"},
}

func (m *model) availableCommands() []slashCommand {
	if m.rt == nil {
		return slashCommands
	}
	seen := map[string]bool{"exit": true}
	for _, c := range slashCommands {
		seen[c.name] = true
	}
	var extras []slashCommand
	for name, c := range m.rt.Commands {
		if seen[name] {
			continue
		}
		seen[name] = true
		extras = append(extras, slashCommand{group: "Custom", name: name, desc: sanitizeOutput(cmp.Or(c.Description, "Custom command"))})
	}
	if m.rt.Plugins != nil {
		for _, p := range m.rt.Plugins.List() {
			for _, name := range p.Commands {
				if seen[name] {
					continue
				}
				seen[name] = true
				extras = append(extras, slashCommand{group: "Custom", name: name, desc: sanitizeOutput("Plugin command (" + p.Name + ")")})
			}
		}
	}
	slices.SortFunc(extras, func(a, b slashCommand) int { return cmp.Compare(a.name, b.name) })

	return append(slashCommands[:len(slashCommands):len(slashCommands)], extras...)
}

var shortcuts = [][2]string{
	{"Enter", "Send, accept autocomplete, or steer while busy"},
	{"Tab (while busy)", "Queue a follow-up prompt (/queue <prompt>)"},
	{"Ctrl+J · Alt+Enter · Ctrl+Enter", "Insert a newline"},
	{"Esc · Ctrl+C", "Interrupt turn; Ctrl+C clears draft, then exits"},
	{"PgUp · PgDn · Home · End", "Scroll the transcript"},
	{"Tab", "Complete a /command or @file"},
	{"Shift+Tab", "Cycle approval mode (auto/yolo)"},
	{"Ctrl+O · Ctrl+T", "Expand/collapse output · toggle thinking visibility"},
	{"Ctrl+V · Alt+V", "Paste clipboard image (Alt+V on Windows)"},
	{"↑ · ↓", "Move lines; history at first/last line"},
	{"Ctrl+P · Ctrl+N", "Previous or next input history"},
	{"Ctrl+R", "Search persistent input history"},
	{"Ctrl+G", "Edit the current draft in $VISUAL / $EDITOR"},
	{"Mouse drag", "Select transcript text and copy it"},
	{"@path", "Attach a workspace file; Tab completes paths"},
	{"!command", "Run a local shell command"},
}

// The overview keeps usage strings out of the name column. Group and command
// views use the same argument hints as slash completion.
func helpLines(width int, arg string, commands []slashCommand) []string {
	query := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(arg), "/"))
	if query == "exit" {
		query = "quit"
	}
	out := []string{"  " + brandStyle.Render("Mote · Help")}
	row := func(key, desc string, column int) {
		n := lipgloss.Width(key)
		if n > column-2 || width-column < 28 {
			for _, line := range wrapCells(key, max(1, width-4)) {
				out = append(out, "    "+textStyle.Render(line))
			}
			column = 4
			key = ""
			n = 0
		}
		for i, line := range wrapCells(desc, max(1, width-column-4)) {
			label := spaces(column)
			if i == 0 && key != "" {
				label = textStyle.Render(key) + spaces(column-n)
			}
			out = append(out, "    "+label+mutedStyle.Render(line))
		}
	}
	for _, group := range []string{"Sessions", "Coding", "Models", "Extensions", "System", "Custom"} {
		shown := false
		for _, c := range commands {
			if c.group != group || (query != "" && !strings.EqualFold(query, group) && !strings.EqualFold(query, c.name)) {
				continue
			}
			if !shown {
				out = append(out, "", "  "+brandStyle.Render(group))
				shown = true
			}
			name := "/" + c.name
			if query != "" {
				name = commandLabel(c)
			}
			row(sanitizeOutput(name), c.desc, 14)
		}
	}
	if query == "" || query == "shortcuts" {
		out = append(out, "", "  "+brandStyle.Render("Shortcuts"))
		for _, k := range shortcuts {
			row(k[0], k[1], 30)
		}
	}
	switch query {
	case "init":
		out = append(out, "", "  /init previews a local draft without calling a model.", "  /init apply writes the reviewed change. /init cancel discards it.")
	case "context":
		out = append(out, "", "  Estimates the next input after compaction and tool filtering.", "  See /status for cumulative usage or /compact to shorten history.")
	case "agents":
		out = append(out, "", "  /agents send <id> <message>", "  /agents wait <id> [seconds]", "  /agents diff <id> · /agents merge <id> · /agents discard <id>")
	case "tasks":
		out = append(out, "", "  /tasks run <command> · /tasks tty <command>", "  /tasks log <id> [page] · /tasks stop <id>", "  /tasks send <id> <line> · /tasks eof <id>")
	}
	if len(out) == 1 {
		out = append(out, "  Unknown topic. Try /help for the full list.")
	}
	if query != "" {
		return append(out, "", "  "+dimStyle.Render("/help for all commands"))
	}
	return append(out, "", "  "+dimStyle.Render("Details: /help coding · /help agents · /help shortcuts"))
}
