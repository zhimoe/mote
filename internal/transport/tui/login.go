package tui

import (
	"net/url"
	"os"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/zhimoe/mote/internal/config"
)

type loginStep int

const (
	loginPickProvider loginStep = iota
	loginAPIKey
	loginPickModel
	loginCustomModel
	loginPickThinking
	loginCustomName
	loginCustomBase
	loginCustomKey
)

type loginOption struct {
	label string
	value string
	desc  string
}

type loginWizard struct {
	width   int
	step    loginStep
	kind    config.ProviderType
	name    string
	label   string
	baseURL string
	model   string
	thought string
	key     string
	index   int
	err     string

	input   textinput.Model
	options []loginOption
}

func newLoginWizard(width int, currentProvider string) *loginWizard {
	w := &loginWizard{step: loginPickProvider, width: width}
	w.setProviderOptions(currentProvider)
	w.resetInput(width, "", false)
	return w
}

func (w *loginWizard) setProviderOptions(current string) {
	w.options = []loginOption{
		{label: "DeepSeek", value: "deepseek", desc: "deepseek-flash / deepseek-v4-pro · thinking levels"},
		{label: "OpenAI", value: "openai", desc: "GPT / o-series models · reasoning effort"},
		{label: "Anthropic", value: "anthropic", desc: "Claude models"},
		{label: "Qwen", value: "qwen", desc: "Qwen3 Coder / Max / VL · DashScope"},
		{label: "Other", value: "other", desc: "Custom provider: name, base URL, API key, model"},
	}
	w.index = 0
	for i, opt := range w.options {
		if opt.value == current {
			w.index = i
		}
	}
}

func (w *loginWizard) resetInput(width int, placeholder string, secret bool) {
	ti := textinput.New()
	ti.Placeholder = placeholder
	ti.SetWidth(max(12, min(60, width-16)))
	ti.CharLimit = 4096
	ti.Prompt = ""
	ti.EchoMode = textinput.EchoNormal
	if secret {
		ti.EchoMode = textinput.EchoPassword
	}
	styles := textinput.DefaultDarkStyles()
	styles.Focused.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.text)).Background(lipgloss.Color(theme.surface))
	styles.Focused.Placeholder = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.dim)).Background(lipgloss.Color(theme.surface))
	styles.Focused.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.accent)).Background(lipgloss.Color(theme.surface))
	styles.Focused.Suggestion = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.dim)).Background(lipgloss.Color(theme.surface))
	styles.Cursor.Color = lipgloss.Color(theme.accent)
	ti.SetStyles(styles)
	ti.Focus()
	w.input = ti
}

func (w *loginWizard) textStep() bool {
	switch w.step {
	case loginAPIKey, loginCustomModel, loginCustomName, loginCustomBase, loginCustomKey:
		return true
	}
	return false
}

func (w *loginWizard) listStep() bool {
	switch w.step {
	case loginPickProvider, loginPickModel, loginPickThinking:
		return true
	}
	return false
}

func (w *loginWizard) chooseProvider(index int) {
	opt := w.options[index]
	switch opt.value {
	case "deepseek", "openai", "anthropic":
		w.name = opt.value
		w.kind = config.ProviderType(opt.value)
		w.label = opt.label
		w.step = loginAPIKey
		env := "DEEPSEEK_API_KEY"
		if info, ok := config.ProviderInfo(w.kind); ok {
			env = info.EnvVar
		}
		w.resetInput(w.width, "API key (blank uses $"+env+")", true)
	case "other":
		w.step = loginCustomName
		w.resetInput(w.width, "Provider name, e.g. moonshot or ollama", false)
	}
	w.err = ""
}

// chooseModel selects a model and reports whether the login can finish
// immediately (the model has no thinking level).
func (w *loginWizard) chooseModel(index int) bool {
	opt := w.options[index]
	if opt.value == "__custom__" {
		w.step = loginCustomModel
		w.resetInput(w.width, "Model ID", false)
		w.err = ""
		return false
	}
	w.model = opt.value
	return !w.pickThinking()
}

// pickThinking switches to the level picker and reports whether a choice is
// needed. Models without adjustable thinking levels finish immediately.
func (w *loginWizard) pickThinking() bool {
	levels := config.ThinkingLevelsFor(w.kind, w.model)
	if len(levels) == 0 {
		w.thought = ""
		return false
	}
	w.options = w.options[:0]
	for _, level := range levels {
		w.options = append(w.options, loginOption{label: level, value: level})
	}
	preferred := "high"
	if contains(levels, "medium") {
		preferred = "medium"
	}
	w.index = 0
	for i, level := range levels {
		if level == preferred {
			w.index = i
			break
		}
	}
	w.step = loginPickThinking
	w.err = ""
	return true
}

func (m *model) updateLogin(msg tea.Msg) (tea.Model, tea.Cmd) {
	w := m.login
	if w == nil {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		w.width = msg.Width
		w.input.SetWidth(max(12, min(60, msg.Width-16)))
		return m, nil
	case tea.PasteMsg:
		if w.textStep() {
			w.err = ""
			var cmd tea.Cmd
			w.input, cmd = w.input.Update(msg)
			return m, cmd
		}
		return m, nil
	case tea.KeyPressMsg:
		key := msg.String()
		switch key {
		case "esc", "ctrl+c":
			m.login = nil
			m.progRest = psIdle
			m.appendNotice("Login cancelled")
			return m, nil
		case "enter":
			m.submitLogin()
			return m, nil
		case "up", "k":
			if w.listStep() && len(w.options) > 0 {
				w.index = (w.index - 1 + len(w.options)) % len(w.options)
				return m, nil
			}
		case "down", "j":
			if w.listStep() && len(w.options) > 0 {
				w.index = (w.index + 1) % len(w.options)
				return m, nil
			}
		case "tab":
			if w.listStep() && len(w.options) > 0 {
				w.index = (w.index + 1) % len(w.options)
				return m, nil
			}
		}
		if w.textStep() {
			w.err = ""
			var cmd tea.Cmd
			w.input, cmd = w.input.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *model) submitLogin() {
	w := m.login
	if w == nil {
		return
	}
	switch w.step {
	case loginPickProvider:
		if len(w.options) > 0 {
			w.chooseProvider(w.index)
		}
	case loginAPIKey:
		w.submitAPIKey()
	case loginPickModel:
		if len(w.options) > 0 && w.chooseModel(w.index) {
			m.finishLogin()
		}
	case loginCustomModel:
		model := strings.TrimSpace(sanitizeOutput(w.input.Value()))
		if model == "" {
			w.err = "Model ID is required"
			return
		}
		w.model = model
		if !w.pickThinking() {
			m.finishLogin()
		}
	case loginPickThinking:
		if len(w.options) > 0 {
			w.thought = w.options[w.index].value
			m.finishLogin()
		}
	case loginCustomName:
		name := strings.ToLower(strings.TrimSpace(sanitizeOutput(w.input.Value())))
		if name == "" {
			w.err = "Provider name is required"
			return
		}
		if !validProviderName(name) {
			w.err = "Use lowercase letters, digits, dot, dash, or underscore"
			return
		}
		w.name = name
		w.kind = config.ProviderType(name)
		w.label = name
		w.step = loginCustomBase
		w.resetInput(w.width, "Base URL, e.g. https://api.example.com/v1", false)
	case loginCustomBase:
		base := strings.TrimSpace(sanitizeOutput(w.input.Value()))
		u, err := url.Parse(base)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			w.err = "Base URL must be an http(s) URL"
			return
		}
		w.baseURL = base
		w.step = loginCustomKey
		w.resetInput(w.width, "API key (blank for local endpoint)", true)
	case loginCustomKey:
		key := strings.TrimSpace(sanitizeOutput(w.input.Value()))
		if key == "" && !config.IsLoopbackURL(w.baseURL) {
			w.err = "API key is required for remote endpoints (localhost may stay blank)"
			return
		}
		w.key = key
		w.step = loginCustomModel
		w.resetInput(w.width, "Model ID (required)", false)
	}
}

func (w *loginWizard) submitAPIKey() {
	key := strings.TrimSpace(sanitizeOutput(w.input.Value()))
	info, ok := config.ProviderInfo(w.kind)
	if !ok {
		w.err = "Unknown provider"
		return
	}
	if key == "" {
		key = strings.TrimSpace(sanitizeOutput(os.Getenv(info.EnvVar)))
	}
	if key == "" {
		w.err = "API key is required (or set $" + info.EnvVar + ")"
		return
	}
	w.key = key
	w.options = w.options[:0]
	for _, model := range info.Models {
		w.options = append(w.options, loginOption{label: model, value: model})
	}
	w.options = append(w.options, loginOption{label: "Custom model…", value: "__custom__", desc: "Enter any model ID"})
	w.index = 0
	for i, model := range info.Models {
		if model == info.DefaultModel {
			w.index = i
			break
		}
	}
	w.model = info.DefaultModel
	w.step = loginPickModel
	w.err = ""
}

func (m *model) finishLogin() {
	w := m.login
	if w == nil {
		return
	}
	spec := config.LoginSpec{
		Provider:        w.name,
		Kind:            w.kind,
		BaseURL:         w.baseURL,
		Model:           w.model,
		APIKey:          w.key,
		ReasoningEffort: w.thought,
	}
	if err := m.rt.LoginProvider(m.ctx, m.sessionID, spec); err != nil {
		w.err = err.Error()
		return
	}
	m.login = nil
	m.progRest = psDone
	m.bannerDirty = true
	detail := spec.Provider + "/" + spec.Model
	if spec.ReasoningEffort != "" {
		detail += " · thinking " + spec.ReasoningEffort
	}
	m.appendNotice("Logged in " + detail)
	m.refreshViewport(true)
}

func (m *model) loginView(width, height int) string {
	w := m.login
	if w == nil {
		return ""
	}
	panelWidth := min(max(38, width-4), 76)
	if panelWidth+2 > width-1 {
		panelWidth = max(10, width-3)
	}
	inner := max(10, panelWidth-8)

	var lines []string
	lines = append(lines, brandStyle.Render("✦ Login")+mutedStyle.Render(" · connect a model provider"), "")

	switch w.step {
	case loginPickProvider:
		lines = append(lines, textStyle.Render("Select a provider"), "")
		lines = append(lines, w.optionLines(inner)...)
	case loginAPIKey:
		lines = append(lines, textStyle.Render("Enter the API key for "+w.label), "")
		lines = append(lines, inputBar(w.input.View(), inner))
	case loginPickModel:
		lines = append(lines, textStyle.Render("Select a model for "+w.label), "")
		lines = append(lines, w.optionLines(inner)...)
	case loginCustomModel:
		lines = append(lines, textStyle.Render("Enter a model ID"), "")
		lines = append(lines, inputBar(w.input.View(), inner))
	case loginPickThinking:
		lines = append(lines, textStyle.Render("Select reasoning effort for "+w.model), "")
		lines = append(lines, w.optionLines(inner)...)
	case loginCustomName:
		lines = append(lines, textStyle.Render("Name this provider"), "")
		lines = append(lines, mutedStyle.Render("Wire protocol: OpenAI-compatible"), "")
		lines = append(lines, inputBar(w.input.View(), inner))
	case loginCustomBase:
		lines = append(lines, textStyle.Render("Base URL for "+w.name), "")
		lines = append(lines, inputBar(w.input.View(), inner))
	case loginCustomKey:
		lines = append(lines, textStyle.Render("API key for "+w.name), "")
		lines = append(lines, mutedStyle.Render("Leave blank for a keyless local endpoint."), "")
		lines = append(lines, inputBar(w.input.View(), inner))
	}
	if w.err != "" {
		lines = append(lines, "")
		for _, line := range wrapCells("✗ "+w.err, inner) {
			lines = append(lines, errorStyle.Render(line))
		}
	}
	hint := "↑/↓ select · Enter confirm · Esc cancel"
	if w.textStep() {
		hint = "Enter confirm · Esc cancel · paste supported"
	}
	lines = append(lines, "", dimStyle.Render(hint))

	panel := panelStyle.Width(panelWidth).Render(strings.Join(lines, "\n"))
	return lipgloss.Place(max(panelWidth+2, width-1), max(5, height), lipgloss.Center, lipgloss.Center, panel)
}

func (w *loginWizard) optionLines(width int) []string {
	if len(w.options) == 0 {
		return []string{dimStyle.Render("  (no options)")}
	}
	out := make([]string, 0, len(w.options))
	for i, opt := range w.options {
		marker := "  "
		if i == w.index {
			marker = "▸ "
		}
		row := marker + opt.label
		if opt.desc != "" {
			row += "  " + opt.desc
		}
		row = fitLine(row, width)
		switch {
		case i == w.index:
			out = append(out, selectedRowStyle.Render(padCells(row, width)))
		case i%2 == 1:
			out = append(out, mutedStyle.Render(row))
		default:
			out = append(out, textStyle.Render(row))
		}
	}
	return out
}

func inputBar(view string, width int) string {
	width = max(10, width)
	view = fitLine(view, width-2)
	padding := spaces(max(0, width-2-lipgloss.Width(view)))
	return userPrefixStyle.Render("❯ ") + userTextStyle.Render(view+padding)
}

func validProviderName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			(i > 0 && (r == '.' || r == '-' || r == '_'))
		if !ok {
			return false
		}
	}
	return true
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
