package cli

import (
	"fmt"
	"strconv"
	"strings"
)

// headlessArgs is the parsed form of `mote -p ...` / `mote run ...`.
// It deliberately accepts flags before or after the positional prompt, unlike
// the standard flag package which stops at the first non-flag argument.
type headlessArgs struct {
	commonFlags

	Goal         bool
	Verify       string
	Print        bool
	JSON         bool
	Help         bool
	Positional   []string
	Images       []string
	SessionID    string
	OutputFormat string
	OutputFile   string
	OutputSchema string
}

func parseHeadlessArgs(args []string) (headlessArgs, error) {
	out := headlessArgs{OutputFormat: "text"}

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
		// Print harness. These are booleans; a value is not accepted so the
		// old `-p=prompt` form fails loudly instead of being reinterpreted.
		case "--goal", "-goal":
			if hasValue {
				return out, fmt.Errorf("%s does not accept an inline value", key)
			}
			out.Goal = true
			out.Print = true
		case "--verify", "-verify":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.Verify = v
			out.Goal = true
			out.Print = true
		case "-p", "--print", "-print":
			if hasValue {
				return out, fmt.Errorf("%s does not take a value; pass the prompt positionally or via stdin", key)
			}
			out.Print = true
		case "-h", "--help":
			out.Help = true
		case "--json", "-json":
			v, err := headlessBool(key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.JSON = v
		case "--prompt", "-prompt":
			return out, fmt.Errorf("%s is not supported; pass the prompt positionally or via stdin", key)

		// Common runtime flags.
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

		// Headless-only flags.
		case "--image", "-image":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.Images = append(out.Images, v)
		case "--session", "-session":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.SessionID = v
		case "--output-format", "-output-format":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.OutputFormat = v
		case "--output-file", "-output-file":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.OutputFile = v
		case "--output-schema", "-output-schema":
			v, err := takeHeadlessValue(args, &i, key, value, hasValue)
			if err != nil {
				return out, err
			}
			out.OutputSchema = v
		default:
			return out, fmt.Errorf("unknown flag %q", key)
		}
	}

	return out, nil
}

func takeHeadlessValue(args []string, index *int, key, inline string, hasInline bool) (string, error) {
	if hasInline {
		return inline, nil
	}
	if *index+1 >= len(args) {
		return "", fmt.Errorf("flag %s requires a value", key)
	}
	*index = *index + 1
	return args[*index], nil
}

func headlessBool(key, inline string, hasInline bool) (bool, error) {
	if !hasInline {
		return true, nil
	}
	v, err := strconv.ParseBool(inline)
	if err != nil {
		return false, fmt.Errorf("invalid boolean value %q for %s", inline, key)
	}
	return v, nil
}
