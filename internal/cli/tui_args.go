package cli

import (
	"fmt"
	"io"
	"strings"
)

type tuiArgs struct {
	commonFlags

	SessionID  string
	Positional []string
	Help       bool
}

func parseTUIArgs(args []string) (tuiArgs, error) {
	var out tuiArgs
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out.Positional = append(out.Positional, args[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			out.Positional = append(out.Positional, arg)
			continue
		}

		key, value, hasValue := strings.Cut(arg, "=")
		switch key {
		case "-h", "--help":
			if hasValue {
				return out, fmt.Errorf("%s does not take a value", key)
			}
			out.Help = true
		case "--workspace", "-workspace":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.workspace = v
		case "--config", "-config":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.configPath = v
		case "--provider", "-provider":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.provider = v
		case "--model", "-model":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.model = v
		case "--approval", "-approval":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.approval = v
		case "--yolo", "-yolo", "--dangerously-skip-permissions", "-dangerously-skip-permissions":
			v, err := headlessBool(key, value, hasValue)
			if err != nil {
				return out, err
			}
			if v {
				out.approval = "yolo"
			}
		case "--sandbox", "-sandbox":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.sandboxMode = v
		case "--no-net", "-no-net":
			v, err := headlessBool(key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.noNet = v
		case "--no-session", "-no-session":
			v, err := headlessBool(key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.noSession = v
		case "--no-mcp", "-no-mcp":
			v, err := headlessBool(key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.noMCP = v
		case "--trust", "-trust":
			v, err := headlessBool(key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.trustProject = v
		case "--session", "-session":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.SessionID = v
		default:
			return out, fmt.Errorf("unknown flag %q (use `mote -- <prompt>` for prompts starting with '-')", key)
		}
	}
	return out, nil
}

func (a tuiArgs) prompt() string {
	return strings.TrimSpace(strings.Join(a.Positional, " "))
}

func printTUIHelp(w io.Writer) {
	fmt.Fprint(w, `Usage:
  mote [options] ["prompt"]
  mote tui [options] ["prompt"]
  mote -- "prompt"

Start the terminal UI. When a prompt is supplied, it is sent once as the first
message after the TUI opens; the conversation remains interactive afterward.

Options may appear before or after the prompt unless -- is used. Everything
after -- is treated as prompt text, even if it matches a subcommand or starts
with '-'.

Options:
  --workspace DIR      Workspace directory (default cwd)
  --config FILE        Config file path
  --provider NAME      Provider override
  --model MODEL        Model override
  --session ID         Resume session ID
  --approval MODE      auto | yolo (plan is read-only)
  --sandbox MODE       off | workspace-write | read-only
  --no-net             Disable network inside OS sandbox
  --no-session         Use ephemeral in-memory session store
  --no-mcp             Disable MCP servers
  --trust              Trust project-local config/plugins
  -h, --help           Show this help
`)
}
