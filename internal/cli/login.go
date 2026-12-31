package cli

import (
	"bufio"
	"cmp"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/zhimoe/mote/internal/config"
	"golang.org/x/term"
)

type loginEditorFunc func(path string) error

var openLoginConfigEditor loginEditorFunc = defaultOpenLoginEditor

func runLogin(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	providerFlag := fs.String("provider", "", "Provider: deepseek | openai | gemini | anthropic | custom ID")
	apiFlag := fs.String("api", "", "Wire API protocol for custom provider: openai | responses | anthropic | gemini")
	apiKeyFlag := fs.String("api-key", "", "API key")
	modelFlag := fs.String("model", "", "Default model override")
	baseURLFlag := fs.String("base-url", "", "Custom base URL override")
	thinkingFlag := fs.String("thinking", "", "Reasoning level: off | low | medium | high | max")
	if err := fs.Parse(args); err != nil {
		return err
	}

	reader := bufio.NewReader(stdin)
	interactive := stdinIsTerminal(stdin)
	chosen := strings.ToLower(strings.TrimSpace(*providerFlag))
	if chosen == "" && fs.NArg() > 0 {
		chosen = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	primary := config.PrimaryLoginProviders()
	if chosen == "" {
		fmt.Fprintln(stdout, "Select LLM provider:")
		for i, p := range primary {
			fmt.Fprintf(stdout, "  %d) %-10s (%s — default model: %s)\n", i+1, p.DisplayName, p.ID, p.DefaultModel)
		}
		fmt.Fprintf(stdout, "  %d) %-10s (custom provider)\n", len(primary)+1, "Other")
		fmt.Fprintf(stdout, "Choice [1-%d or ID] (default 1): ", len(primary)+1)
		line := readLine(reader)
		if line == "" {
			line = "1"
		}
		if idx, err := strconv.Atoi(line); err == nil && idx >= 1 && idx <= len(primary)+1 {
			if idx == len(primary)+1 {
				chosen = "other"
			} else {
				chosen = string(primary[idx-1].ID)
			}
		} else {
			chosen = strings.ToLower(line)
		}
	}

	spec := config.LoginSpec{
		Provider:        chosen,
		Model:           strings.TrimSpace(*modelFlag),
		BaseURL:         strings.TrimSpace(*baseURLFlag),
		APIKey:          strings.TrimSpace(*apiKeyFlag),
		ReasoningEffort: strings.TrimSpace(*thinkingFlag),
	}
	info, builtin := config.ProviderInfo(config.ProviderType(chosen))
	if chosen == "other" || chosen == "custom" {
		builtin = false
	}

	if !builtin {
		if spec.Provider == "other" || spec.Provider == "custom" {
			fmt.Fprint(stdout, "Provider ID (e.g. my-proxy, ollama): ")
			spec.Provider = readLine(reader)
		}
		rawAPI := strings.TrimSpace(*apiFlag)
		if rawAPI == "" && interactive {
			fmt.Fprintln(stdout, "Wire API protocol:")
			for i, proto := range config.WireProtocols {
				fmt.Fprintf(stdout, "  %d) %-20s (%s)\n", i+1, proto.ID, proto.Label)
			}
			fmt.Fprintf(stdout, "Protocol [1-%d] (default 1): ", len(config.WireProtocols))
			rawAPI = readLine(reader)
		}
		kind, ok := config.ParseWireProtocol(rawAPI)
		if !ok {
			return fmt.Errorf("invalid wire API protocol %q (use openai, responses, anthropic, or gemini)", rawAPI)
		}
		spec.Kind = kind
		if spec.BaseURL == "" {
			fmt.Fprint(stdout, "Base URL (e.g. https://api.example.com/v1): ")
			spec.BaseURL = readLine(reader)
		}
		if spec.APIKey == "" {
			spec.APIKey = promptSecret(stdin, reader, stdout, "API key (leave blank for keyless localhost)")
		}
		if spec.Model == "" {
			fmt.Fprint(stdout, "Default model ID: ")
			spec.Model = readLine(reader)
		}
	} else {
		spec.Kind = info.ID
		spec.BaseURL = cmp.Or(spec.BaseURL, info.DefaultURL)
		if spec.APIKey == "" {
			label := fmt.Sprintf("%s API key (leave blank to keep env %s)", info.DisplayName, info.EnvVar)
			spec.APIKey = promptSecret(stdin, reader, stdout, label)
		}
	}

	if spec.Model == "" && builtin {
		if interactive {
			fmt.Fprintf(stdout, "Default model [%s] (available: %s): ", info.DefaultModel, strings.Join(info.Models, ", "))
			spec.Model = cmp.Or(readLine(reader), info.DefaultModel)
		} else {
			spec.Model = info.DefaultModel
		}
	}
	if spec.Model == "" {
		return fmt.Errorf("model id is required")
	}

	levels := config.ThinkingLevelsFor(spec.Kind, spec.Model)
	if len(levels) > 0 {
		current := config.NormalizeThinkingLevel(spec.ReasoningEffort)
		defaultLevel := "high"
		if slices.Contains(levels, "medium") {
			defaultLevel = "medium"
		} else if !slices.Contains(levels, defaultLevel) {
			defaultLevel = levels[0]
		}
		if current != "" && !slices.Contains(levels, current) {
			return fmt.Errorf("thinking level %q is not supported by %s (valid: %s)", current, spec.Model, strings.Join(levels, ", "))
		}
		if interactive {
			fmt.Fprintf(stdout, "Thinking level [%s] (%s): ", cmp.Or(current, defaultLevel), strings.Join(levels, ", "))
			spec.ReasoningEffort = cmp.Or(readLine(reader), current, defaultLevel)
		} else {
			spec.ReasoningEffort = cmp.Or(current, defaultLevel)
		}
	} else {
		spec.ReasoningEffort = ""
	}

	saved, err := config.SaveProviderLogin(spec)
	if err != nil {
		return err
	}
	if spec.APIKey != "" {
		fmt.Fprintf(stdout, "✓ Saved %s API key to %s (0600)\n", spec.Provider, config.CredentialsPath())
	}
	fmt.Fprintf(stdout, "✓ Saved %s profile to %s\n", spec.Provider, config.GlobalConfigPath())
	fmt.Fprintf(stdout, "  Active provider: %s (%s) | Model: %s", spec.Provider, saved.Provider, saved.Model)
	if saved.ReasoningEffort != "" {
		fmt.Fprintf(stdout, " | Thinking: %s", saved.ReasoningEffort)
	}
	fmt.Fprintln(stdout)

	if !builtin && interactive {
		cfgPath := config.GlobalConfigPath()
		fmt.Fprintf(stdout, "Open %s in editor to customize model fields (context_window, max_tokens, capabilities, prices_per_million, headers)? [y/N]: ", cfgPath)
		ans := strings.ToLower(readLine(reader))
		if ans == "y" || ans == "yes" {
			if err := editGlobalConfigWithValidation(cfgPath, reader, stdout); err != nil {
				fmt.Fprintf(stderr, "warning: %v\n", err)
			}
		}
	}
	return nil
}

func editGlobalConfigWithValidation(path string, reader *bufio.Reader, stdout io.Writer) error {
	backup, readErr := os.ReadFile(path)
	hadBackup := readErr == nil
	for {
		if err := openLoginConfigEditor(path); err != nil {
			fmt.Fprintf(stdout, "Editor returned error: %v\n", err)
		}
		err := config.ValidateGlobalConfigFile(path)
		if err == nil {
			fmt.Fprintf(stdout, "✓ Validated %s\n", path)
			return nil
		}
		fmt.Fprintf(stdout, "Validation failed for %s: %v\n", path, err)
		fmt.Fprint(stdout, "Action: [r] Re-open editor / [d] Discard & restore snapshot [r]: ")
		choice := strings.ToLower(readLine(reader))
		if choice == "d" || choice == "discard" || choice == "restore" || choice == "n" || choice == "no" {
			if hadBackup {
				if werr := os.WriteFile(path, backup, 0o600); werr != nil {
					return fmt.Errorf("restore %s: %w", path, werr)
				}
			}
			fmt.Fprintf(stdout, "Restored previous %s\n", path)
			return nil
		}
	}
}

func defaultOpenLoginEditor(path string) error {
	editor := cmp.Or(strings.TrimSpace(os.Getenv("VISUAL")), strings.TrimSpace(os.Getenv("EDITOR")))
	if editor == "" {
		if runtime.GOOS == "windows" {
			editor = "notepad"
		} else {
			editor = "vi"
		}
	}
	argv, err := splitEditorArgs(editor)
	if err != nil {
		return err
	}
	cmd := exec.Command(argv[0], append(argv[1:], path)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func splitEditorArgs(raw string) ([]string, error) {
	var args []string
	var cur strings.Builder
	var quote rune
	inArg := false
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
			inArg = true
		case unicode.IsSpace(r):
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in editor command")
	}
	if inArg {
		args = append(args, cur.String())
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("editor command is empty")
	}
	return args, nil
}

func promptSecret(stdin io.Reader, reader *bufio.Reader, stdout io.Writer, label string) string {
	fmt.Fprintf(stdout, "Enter %s: ", label)
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		raw, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stdout)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(raw))
	}
	return readLine(reader)
}

func readLine(reader *bufio.Reader) string {
	line, _ := reader.ReadString('\n')
	return strings.TrimSpace(line)
}

func stdinIsTerminal(stdin io.Reader) bool {
	f, ok := stdin.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}
