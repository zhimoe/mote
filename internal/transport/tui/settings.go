package tui

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/zhimoe/mote/internal/config"
)

type uiPrefs struct {
	Theme            string `json:"theme,omitempty"`
	HistoryDisabled  bool   `json:"history_disabled,omitempty"`
	ExpandToolOutput bool   `json:"expand_tool_output,omitempty"`
}

func uiPrefsPath(dataDir string) string {
	return filepath.Join(dataDir, "ui.json")
}

func loadUIPrefs(dataDir string) uiPrefs {
	var prefs uiPrefs
	data, err := os.ReadFile(uiPrefsPath(dataDir))
	if err != nil {
		return prefs
	}
	_ = json.Unmarshal(data, &prefs)
	return prefs
}

func saveUIPrefs(dataDir string, prefs uiPrefs) error {
	path := uiPrefsPath(dataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

type settingsModelOption struct {
	provider string
	model    string
}

type settingsDraft struct {
	provider         string
	model            string
	thinking         string
	mode             string
	showThoughts     bool
	expandToolOutput bool
	theme            string
	historyDisabled  bool
	clearHistory     bool
}

type settingsState struct {
	index            int
	draft            settingsDraft
	original         settingsDraft
	originalProvider string
	originalModel    string
	models           []settingsModelOption
}

var settingsLabels = []string{
	"Model",
	"Thinking level",
	"Approval mode",
	"Show thinking",
	"Tool output",
	"Theme",
	"Input history",
	"Clear input history",
}

func (m *model) currentThemeName() string {
	if env := strings.TrimSpace(os.Getenv("MOTE_THEME")); env != "" {
		return strings.ToLower(env)
	}
	if m.prefs.Theme != "" {
		return strings.ToLower(m.prefs.Theme)
	}
	if theme.name != "" {
		return theme.name
	}
	return "dark"
}

func (m *model) openSettings() {
	prov, mod := m.rt.SessionModel(m.sessionID)
	thinking := m.rt.ThinkingLevel(m.sessionID)
	mode := m.rt.Policy.SessionMode(m.sessionID)
	draft := settingsDraft{
		provider:         prov,
		model:            mod,
		thinking:         thinking,
		mode:             mode,
		showThoughts:     m.rt.Config.ShowThoughts,
		expandToolOutput: m.prefs.ExpandToolOutput,
		theme:            m.currentThemeName(),
		historyDisabled:  m.prefs.HistoryDisabled,
	}
	seen := map[string]bool{}
	var models []settingsModelOption
	add := func(p, mod string) {
		key := p + "/" + mod
		if p == "" || mod == "" || seen[key] {
			return
		}
		seen[key] = true
		models = append(models, settingsModelOption{p, mod})
	}
	profiles := m.rt.Profiles()
	for _, name := range slices.Sorted(maps.Keys(profiles)) {
		prof := profiles[name]
		add(name, prof.Model)
		if info, ok := config.ProviderInfo(providerKind(m.rt, name)); ok {
			for _, modelID := range info.Models {
				add(name, modelID)
			}
		}
	}
	if len(models) == 0 && prov != "" && mod != "" {
		models = append(models, settingsModelOption{prov, mod})
	}
	m.settings = &settingsState{
		draft:            draft,
		original:         draft,
		originalProvider: prov,
		originalModel:    mod,
		models:           models,
	}
	m.selection = nil
}

func (m *model) thinkingOptionsFor(provider, model string) []string {
	kind := providerKind(m.rt, provider)
	levels := config.ThinkingLevelsFor(kind, model)
	if len(levels) == 0 {
		return nil
	}
	return append([]string{""}, levels...)
}

func cycleString(options []string, current string, delta int) string {
	if len(options) == 0 {
		return current
	}
	idx := slices.Index(options, current)
	if idx < 0 {
		idx = 0
	} else {
		idx = (idx + delta + len(options)) % len(options)
	}
	return options[idx]
}

func (m *model) adjustSetting(delta int) {
	s := m.settings
	if s == nil {
		return
	}
	switch s.index {
	case 0:
		if len(s.models) == 0 {
			return
		}
		idx := slices.IndexFunc(s.models, func(o settingsModelOption) bool {
			return o.provider == s.draft.provider && o.model == s.draft.model
		})
		if idx < 0 {
			idx = 0
		} else {
			idx = (idx + delta + len(s.models)) % len(s.models)
		}
		s.draft.provider = s.models[idx].provider
		s.draft.model = s.models[idx].model
		if levels := m.thinkingOptionsFor(s.draft.provider, s.draft.model); !slices.Contains(levels, s.draft.thinking) {
			s.draft.thinking = ""
		}
	case 1:
		options := m.thinkingOptionsFor(s.draft.provider, s.draft.model)
		if len(options) == 0 {
			m.nextCmd = m.showToast("Thinking level is not adjustable for this model", true)
			return
		}
		s.draft.thinking = cycleString(options, s.draft.thinking, delta)
	case 2:
		if m.inPlanMode() {
			m.nextCmd = m.showToast("Plan mode is read-only; run /plan off before changing modes", true)
			return
		}
		s.draft.mode = cycleString([]string{"auto", "yolo"}, s.draft.mode, delta)
	case 3:
		s.draft.showThoughts = !s.draft.showThoughts
	case 4:
		s.draft.expandToolOutput = !s.draft.expandToolOutput
	case 5:
		if strings.TrimSpace(os.Getenv("MOTE_THEME")) != "" {
			m.nextCmd = m.showToast("MOTE_THEME overrides the theme preference", true)
			return
		}
		s.draft.theme = cycleString([]string{"dark", "light"}, s.draft.theme, delta)
	case 6:
		s.draft.historyDisabled = !s.draft.historyDisabled
	case 7:
		s.draft.clearHistory = !s.draft.clearHistory
	}
}

func (m *model) handleSettings(msg tea.Msg) (tea.Model, tea.Cmd) {
	s := m.settings
	if s == nil {
		return m, nil
	}
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "esc", "ctrl+c", "q":
		m.settings = nil
		return m, nil
	case "up", "k":
		s.index = (s.index - 1 + len(settingsLabels)) % len(settingsLabels)
	case "down", "j", "tab":
		s.index = (s.index + 1) % len(settingsLabels)
	case "left", "h":
		m.adjustSetting(-1)
	case "right", "l":
		m.adjustSetting(1)
	case "enter", " ":
		m.adjustSetting(1)
	case "s", "ctrl+s":
		if err := m.applySettings(s); err != nil {
			m.appendError("Settings: " + err.Error())
			return m, nil
		}
		m.settings = nil
		m.refreshBanner()
		m.invalidateEntries()
		m.layout()
		m.refreshViewport(false)
		return m, m.showToast("Settings saved", false)
	}
	cmd := m.nextCmd
	m.nextCmd = nil
	return m, cmd
}

func (m *model) applySettings(s *settingsState) error {
	draft := s.draft
	oldProv, oldModel := m.rt.SessionModel(m.sessionID)
	oldThinking := m.rt.ThinkingLevel(m.sessionID)
	oldMode := m.rt.Policy.SessionMode(m.sessionID)
	revertRuntime := func() {
		_ = m.rt.SwitchSessionModel(m.sessionID, oldProv, oldModel)
		_, _ = m.rt.SetThinkingLevel(m.sessionID, oldThinking)
		_, _ = m.rt.SetSessionMode(m.ctx, m.sessionID, oldMode)
	}
	if draft.provider != oldProv || draft.model != oldModel {
		if err := m.rt.SwitchSessionModel(m.sessionID, draft.provider, draft.model); err != nil {
			return err
		}
	}
	if draft.thinking != oldThinking {
		if _, err := m.rt.SetThinkingLevel(m.sessionID, draft.thinking); err != nil {
			revertRuntime()
			return err
		}
	}
	if draft.mode != oldMode {
		if m.inPlanMode() {
			revertRuntime()
			return fmt.Errorf("plan mode is read-only; run /plan off before changing modes")
		}
		if _, err := m.rt.SetSessionMode(m.ctx, m.sessionID, draft.mode); err != nil {
			revertRuntime()
			return err
		}
	}
	prefs := m.prefs
	prefs.Theme = draft.theme
	prefs.HistoryDisabled = draft.historyDisabled
	prefs.ExpandToolOutput = draft.expandToolOutput
	if err := saveUIPrefs(m.rt.Config.DataDir, prefs); err != nil {
		revertRuntime()
		return err
	}
	m.prefs = prefs
	m.rt.Config.ShowThoughts = draft.showThoughts
	if strings.TrimSpace(os.Getenv("MOTE_THEME")) == "" {
		applyThemeName(draft.theme)
	}
	if draft.clearHistory {
		if m.historyPath != "" {
			_ = os.Remove(m.historyPath)
		}
		m.history = nil
		m.historyIdx = 0
	}
	return nil
}

func (m *model) settingsView(width, height int) string {
	s := m.settings
	if s == nil {
		return ""
	}
	panelWidth := min(max(48, width-8), 96)
	inner := max(20, panelWidth-6)
	lines := []string{"  " + brandStyle.Render("Settings"), ""}
	valueFor := func(i int) string {
		switch i {
		case 0:
			return s.draft.provider + " / " + s.draft.model
		case 1:
			if s.draft.thinking == "" {
				return "default"
			}
			return s.draft.thinking
		case 2:
			if m.inPlanMode() {
				return s.draft.mode + " (plan active · read-only)"
			}
			return s.draft.mode
		case 3:
			if s.draft.showThoughts {
				return "shown"
			}
			return "hidden"
		case 4:
			if s.draft.expandToolOutput {
				return "expanded"
			}
			return "collapsed"
		case 5:
			themeVal := s.draft.theme
			if strings.TrimSpace(os.Getenv("MOTE_THEME")) != "" {
				themeVal += " (MOTE_THEME override)"
			}
			return themeVal
		case 6:
			if s.draft.historyDisabled {
				return "disabled"
			}
			return "enabled"
		case 7:
			if s.draft.clearHistory {
				return "will clear on save"
			}
			return "keep"
		}
		return ""
	}
	for i, label := range settingsLabels {
		marker := "  "
		if i == s.index {
			marker = "▸ "
		}
		row := marker + padCells(label, 22) + valueFor(i)
		row = truncateCells(row, inner)
		if i == s.index {
			lines = append(lines, selectedRowStyle.Render(padCells(row, inner)))
		} else {
			lines = append(lines, textStyle.Render(row))
		}
	}
	lines = append(lines, "")
	lines = append(lines, mutedStyle.Render("  Model / mode / thinking apply to this session."))
	lines = append(lines, mutedStyle.Render("  Theme, tool output and input history apply to this user data directory."))
	lines = append(lines, "")
	lines = append(lines, dimStyle.Render("  ↑/↓ select · ←/→/Enter change · s save · Esc cancel (no changes written)"))
	box := panelStyle.Width(panelWidth).Render(strings.Join(lines, "\n"))
	placed := lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, box)
	return strings.Join(strings.Split(placed, "\n")[:min(height, strings.Count(placed, "\n")+1)], "\n")
}
