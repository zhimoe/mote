package tui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/zhimoe/mote/internal/config"
)

type editorFinishedMsg struct {
	path     string
	original string
	target   string
	err      error
}

// splitEditorCommand parses a simple editor command line supporting single
// and double quotes without invoking a shell.
func splitEditorCommand(raw string) ([]string, error) {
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
		return nil, errors.New("unterminated quote in editor command")
	}
	if inArg {
		args = append(args, cur.String())
	}
	if len(args) == 0 {
		return nil, errors.New("editor command is empty")
	}
	return args, nil
}

func configuredEditor() string {
	if v := strings.TrimSpace(os.Getenv("VISUAL")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("EDITOR"))
}

func (m *model) openExternalEditor() tea.Cmd {
	return m.openExternalEditorFor("", "draft-*.md", m.input.Value())
}

func (m *model) openPlanEditor() tea.Cmd {
	text := m.planText()
	if strings.TrimSpace(text) == "" {
		return m.showToast("No plan draft yet; run /plan <task> first", true)
	}
	return m.openExternalEditorFor("plan", "plan-*.md", text)
}

func (m *model) openGlobalConfigEditor() tea.Cmd {
	editor := configuredEditor()
	if editor == "" {
		return m.showToast("Set $VISUAL or $EDITOR to edit "+config.GlobalConfigPath(), true)
	}
	argv, err := splitEditorCommand(editor)
	if err != nil {
		return m.showToast("Editor: "+err.Error(), true)
	}
	path := config.GlobalConfigPath()
	backup, _ := os.ReadFile(path)
	cmd := exec.Command(argv[0], append(argv[1:], path)...)
	cmd.Env = os.Environ()
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		return editorFinishedMsg{path: path, original: string(backup), target: "config", err: err}
	})
}

func (m *model) openExternalEditorFor(target, pattern, original string) tea.Cmd {
	editor := configuredEditor()
	if editor == "" {
		if target == "plan" {
			return m.showToast("Set $VISUAL or $EDITOR to edit the plan externally", true)
		}
		return m.showToast("Set $VISUAL or $EDITOR to edit the draft externally", true)
	}
	argv, err := splitEditorCommand(editor)
	if err != nil {
		return m.showToast("Editor: "+err.Error(), true)
	}
	dir := filepath.Join(m.rt.Config.DataDir, "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return m.showToast("Editor: "+err.Error(), true)
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return m.showToast("Editor: "+err.Error(), true)
	}
	path := f.Name()
	_ = f.Chmod(0o600)
	if _, err := f.WriteString(original); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return m.showToast("Editor: "+err.Error(), true)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return m.showToast("Editor: "+err.Error(), true)
	}
	cmd := exec.Command(argv[0], append(argv[1:], path)...)
	cmd.Env = os.Environ()
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		return editorFinishedMsg{path: path, original: original, target: target, err: err}
	})
}

func (m *model) handleEditorFinished(msg editorFinishedMsg) (tea.Model, tea.Cmd) {
	if msg.target == "config" {
		if msg.err != nil {
			m.appendError("External editor failed: " + msg.err.Error())
			return m, nil
		}
		if err := config.ValidateGlobalConfigFile(msg.path); err != nil {
			_ = os.WriteFile(msg.path, []byte(msg.original), 0o600)
			m.appendError("Invalid config.json (restored previous snapshot): " + err.Error())
			return m, m.showToast("Invalid config.json — restored previous snapshot", true)
		}
		if err := m.rt.ReloadProviderProfiles(m.sessionID); err != nil {
			m.appendError("Reload config failed: " + err.Error())
			return m, nil
		}
		m.bannerDirty = true
		m.refreshViewport(true)
		return m, m.showToast("Updated provider config from "+msg.path, false)
	}
	defer os.Remove(msg.path)
	label := "draft"
	if msg.target == "plan" {
		label = "plan"
	}
	if msg.err != nil {
		m.appendError("External editor failed; " + label + " kept: " + msg.err.Error())
		return m, nil
	}
	data, err := os.ReadFile(msg.path)
	if err != nil {
		m.appendError("External editor result unreadable; " + label + " kept: " + err.Error())
		return m, nil
	}
	content := strings.ReplaceAll(string(data), "\r\n", "\n")
	content = strings.TrimRight(content, "\n")
	if msg.target == "plan" {
		if strings.TrimSpace(content) == "" {
			return m, m.showToast("Plan unchanged (empty file ignored)", true)
		}
		if m.plan == nil {
			m.plan = &planState{active: m.rt.Policy.SessionMode(m.sessionID) == "plan", entry: -1}
		}
		if content != msg.original {
			m.plan.draft = content
			m.savePlanState()
			m.showPlan()
		}
		return m, m.showToast("Plan updated from external editor (/plan approve to execute)", false)
	}
	if content != msg.original {
		m.input.SetValue(content)
		m.historyIdx = len(m.history)
		m.historyDraft = ""
		m.updateAutocomplete()
		m.layout()
	}
	return m, m.showToast("Draft updated from external editor", false)
}
