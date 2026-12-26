package instructions

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/config"
	"gopkg.in/yaml.v3"
)

// CustomCommand is a Markdown-defined slash command (.mote/commands/*.md).
type CustomCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Prompt      string `json:"-"`
	Path        string `json:"path"`
}

// Expand substitutes $ARGUMENTS and $1..$9 in a single pass so argument values
// containing "$1".."$9" are never double-substituted.
func (c CustomCommand) Expand(rawArgs string) string {
	fields := strings.Fields(rawArgs)
	pairs := make([]string, 0, 20)
	pairs = append(pairs, "$ARGUMENTS", rawArgs)
	for i := range 9 {
		val := ""
		if i < len(fields) {
			val = fields[i]
		}
		pairs = append(pairs, fmt.Sprintf("$%d", i+1), val)
	}
	return strings.NewReplacer(pairs...).Replace(c.Prompt)
}

// SubagentProfile defines a named subagent role and its tool/permission constraints.
type SubagentProfile struct {
	Model        string   `yaml:"model" json:"model,omitempty"`
	MaxTurns     int      `yaml:"max_turns" json:"max_turns,omitzero"`
	Name         string   `yaml:"name" json:"name"`
	Description  string   `yaml:"description" json:"description"`
	SystemPrompt string   `yaml:"-" json:"-"`
	ReadOnly     bool     `yaml:"read_only" json:"read_only"`
	AllowedTools []string `yaml:"allowed_tools" json:"allowed_tools,omitempty"`
}

// LoadProjectInstructions reads MOTE.md, AGENTS.md, AGENTS.override.md, and CLAUDE.md up to 32KB.
func LoadProjectInstructions(workspace string) string {
	if workspace == "" {
		return ""
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		slog.Warn("open instruction root", "error", err)
		return ""
	}
	defer func() {
		if err := root.Close(); err != nil {
			slog.Warn("close instruction root", "error", err)
		}
	}()
	const budget = 32 << 10
	var b strings.Builder
	agentFile := "AGENTS.md"
	if data, err := readInstruction(root, "AGENTS.override.md", budget); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		agentFile = "AGENTS.override.md"
	}
	for _, name := range []string{"MOTE.md", agentFile, "CLAUDE.md"} {
		remaining := budget - b.Len()
		header := "\n## " + name + "\n"
		limit := remaining - len(header) - 1
		if limit <= 0 {
			break
		}
		data, err := readInstruction(root, name, limit+1)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("read project instruction", "file", name, "error", err)
			}
			continue
		}
		if len(data) == 0 {
			continue
		}
		truncated := len(data) > limit
		if truncated {
			header = "\n## " + name + " (truncated)\n"
			limit = remaining - len(header) - 1
			if limit <= 0 {
				break
			}
			data = data[:limit]
		}
		text := strings.TrimSpace(strings.ToValidUTF8(string(data), ""))
		if !utf8.Valid(data) && !truncated {
			slog.Warn("invalid UTF-8 in project instruction", "file", name)
		}
		b.WriteString(header)
		b.WriteString(text)
		b.WriteByte('\n')
		if truncated {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func readInstruction(root *os.Root, name string, limit int) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(file, int64(limit)))
	return data, errors.Join(readErr, file.Close())
}

// LoadCustomCommands discovers Markdown commands from ~/.config/mote/commands and (when trusted) .mote/commands.
func LoadCustomCommands(workspace string, trusted bool) map[string]CustomCommand {
	out := make(map[string]CustomCommand)
	dirs := []string{filepath.Join(config.ConfigDir(), "commands")}
	if trusted && workspace != "" {
		dirs = append(dirs, filepath.Join(workspace, ".mote", "commands"))
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			p := filepath.Join(dir, e.Name())
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			var fm struct {
				Name        string `yaml:"name"`
				Description string `yaml:"description"`
			}
			body := splitFM(string(data), &fm)
			name := cmp.Or(strings.TrimSpace(fm.Name), strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())))
			out[name] = CustomCommand{
				Name:        name,
				Description: cmp.Or(strings.TrimSpace(fm.Description), "Custom command"),
				Prompt:      strings.TrimSpace(body),
				Path:        p,
			}
		}
	}
	return out
}

// LoadSubagentProfiles returns built-in profiles merged with ~/.config/mote/agents/*.md
// and (when trusted) .mote/agents/*.md. Built-in read-only profiles cannot be downgraded to writable.
func LoadSubagentProfiles(workspace string, trusted bool) map[string]SubagentProfile {
	profiles := map[string]SubagentProfile{
		"general": {
			Name:         "general",
			Description:  "General-purpose coding and research subagent",
			SystemPrompt: "You are a focused subagent. Complete the delegated task thoroughly and return a concise, factual summary.",
			ReadOnly:     false,
		},
		"explore": {
			Name:         "explore",
			Description:  "Read-only codebase exploration and search subagent",
			SystemPrompt: "You are a codebase exploration subagent. Trace call paths, interpret evidence, and cite exact file paths and line numbers for your findings.",
			ReadOnly:     true,
		},
		"reviewer": {
			Name:         "reviewer",
			Description:  "Read-only code & security review subagent",
			SystemPrompt: "You are a code and security reviewer. Focus on impact analysis, concrete bugs, security boundaries, evidence interpretation, and targeted test selection.",
			ReadOnly:     true,
		},
	}

	dirs := []string{filepath.Join(config.ConfigDir(), "agents")}
	if trusted && workspace != "" {
		dirs = append(dirs, filepath.Join(workspace, ".mote", "agents"))
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			p := filepath.Join(dir, e.Name())
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			var prof SubagentProfile
			body := splitFM(string(data), &prof)
			prof.Name = cmp.Or(strings.TrimSpace(prof.Name), strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())))
			prof.SystemPrompt = strings.TrimSpace(body)
			if orig, exists := profiles[prof.Name]; exists && orig.ReadOnly {
				prof.ReadOnly = true
			}
			profiles[prof.Name] = prof
		}
	}
	return profiles
}

func splitFM(content string, target any) string {
	trimmed := strings.TrimPrefix(content, "\ufeff")
	if !strings.HasPrefix(trimmed, "---\n") && !strings.HasPrefix(trimmed, "---\r\n") {
		return content
	}
	rest := trimmed[4:]
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return content
	}
	_ = yaml.Unmarshal([]byte(rest[:idx]), target)
	body := rest[idx+4:]
	body = strings.TrimPrefix(body, "\r")
	body = strings.TrimPrefix(body, "\n")
	return body
}

// Scoped returns nested rules in ancestor order. Root rules are already in the
// system prompt. Never follow a project instruction outside the workspace.
func Scoped(ws, path string) string {
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(ws, path)
		if err != nil {
			return ""
		}
	}
	if !filepath.IsLocal(path) {
		return ""
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return ""
	}
	defer func() {
		if err := root.Close(); err != nil {
			slog.Debug("failed to close root")
		}
	}()
	dir := filepath.Clean(path)
	if info, err := root.Lstat(dir); err != nil || !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	var b strings.Builder
	prefix := ""
	for part := range strings.SplitSeq(dir, string(filepath.Separator)) {
		if part == "." || part == ".git" {
			break
		}
		prefix = filepath.Join(prefix, part)
		if info, err := root.Lstat(prefix); err != nil || !info.IsDir() {
			break
		}
		for _, name := range []string{"AGENTS.override.md", "AGENTS.md"} {
			file := filepath.Join(prefix, name)
			remaining := (32 << 10) - b.Len() - len(file) - 64
			if remaining <= 0 {
				return b.String()
			}
			data, err := readInstruction(root, file, remaining+1)
			if err != nil || len(strings.TrimSpace(string(data))) == 0 {
				continue
			}
			if len(data) > remaining {
				data = append(data[:remaining], []byte(" [truncated]")...)
			}
			fmt.Fprintf(&b, "\nScoped project instructions (%s):\n%s\n", file, strings.ToValidUTF8(string(data), ""))
			break
		}
	}
	return b.String()
}
