package tui

import (
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type pickerItem struct {
	label  string
	desc   string
	meta   string // optional second line, e.g. resume metadata
	search string // optional extra searchable text (e.g. full session ID, workspace, model)
	value  any
}

type pickerState struct {
	title       string
	items       []pickerItem
	index       int
	filter      string
	footerHint  string
	onSelect    func(pickerItem) tea.Cmd
	onToggleAll func()
}

func (m *model) openPicker(title string, items []pickerItem, onSelect func(pickerItem) tea.Cmd) {
	m.picker = &pickerState{title: title, items: items, onSelect: onSelect}
	m.selection = nil
}

func (m *model) closePicker() {
	m.picker = nil
}

func (m *model) filteredPickerItems() []pickerItem {
	p := m.picker
	if p == nil || strings.TrimSpace(p.filter) == "" {
		if p == nil {
			return nil
		}
		return p.items
	}
	q := strings.ToLower(strings.TrimSpace(p.filter))
	out := make([]pickerItem, 0, len(p.items))
	for _, item := range p.items {
		if strings.Contains(strings.ToLower(item.label+" "+item.desc+" "+item.meta+" "+item.search), q) {
			out = append(out, item)
		}
	}
	return out
}

func (m *model) updatePicker(msg tea.Msg) (tea.Model, tea.Cmd) {
	p := m.picker
	if p == nil {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.PasteMsg:
		p.filter += msg.Content
		p.index = 0
		return m, nil
	case tea.KeyPressMsg:
		key := msg.String()
		switch key {
		case "esc", "ctrl+c":
			m.closePicker()
			return m, nil
		case "ctrl+a":
			if p.onToggleAll != nil {
				p.onToggleAll()
			}
			return m, nil
		case "enter":
			items := m.filteredPickerItems()
			if len(items) == 0 {
				return m, nil
			}
			item := items[min(p.index, len(items)-1)]
			m.closePicker()
			if p.onSelect != nil {
				return m, p.onSelect(item)
			}
			return m, nil
		case "up":
			if len(m.filteredPickerItems()) > 0 {
				p.index = (p.index - 1 + len(m.filteredPickerItems())) % len(m.filteredPickerItems())
			}
			return m, nil
		case "down", "tab":
			if len(m.filteredPickerItems()) > 0 {
				p.index = (p.index + 1) % len(m.filteredPickerItems())
			}
			return m, nil
		case "pgup":
			p.index = max(0, p.index-8)
			return m, nil
		case "pgdown":
			p.index = min(max(0, len(m.filteredPickerItems())-1), p.index+8)
			return m, nil
		case "home":
			p.index = 0
			return m, nil
		case "end":
			p.index = max(0, len(m.filteredPickerItems())-1)
			return m, nil
		case "backspace":
			if p.filter != "" {
				_, size := utf8.DecodeLastRuneInString(p.filter)
				p.filter = p.filter[:len(p.filter)-size]
				p.index = 0
			}
			return m, nil
		}
		if msg.Text != "" {
			p.filter += msg.Text
			p.index = 0
		}
		return m, nil
	}
	return m, nil
}

func (m *model) pickerView(width, height int) string {
	p := m.picker
	if p == nil {
		return ""
	}
	panelWidth := min(max(40, width-8), 96)
	panelHeight := min(max(8, height-4), 28)
	contentWidth := max(20, panelWidth-6) // box border (2) + horizontal padding (4)
	items := m.filteredPickerItems()
	p.index = min(max(0, p.index), max(0, len(items)-1))

	lines := []string{
		"  " + brandStyle.Render(p.title),
		"",
	}
	filter := p.filter
	if filter == "" {
		filter = mutedStyle.Render("type to filter")
	}
	lines = append(lines, "  "+dimStyle.Render("Filter: ")+textStyle.Render(filter))
	lines = append(lines, "")

	itemRows := func(item pickerItem) int {
		if item.meta != "" {
			return 2
		}
		return 1
	}
	budget := max(3, panelHeight-6)
	start := 0
	if p.index > 0 {
		used := 0
		start = p.index
		for i := p.index; i >= 0; i-- {
			h := itemRows(items[i])
			if used+h > budget && i != p.index {
				break
			}
			used += h
			start = i
		}
	}
	end := start
	for used := 0; end < len(items); end++ {
		h := itemRows(items[end])
		if used+h > budget && end > p.index {
			break
		}
		used += h
	}
	for i := start; i < end; i++ {
		item := items[i]
		selected := i == p.index
		marker := "  "
		if selected {
			marker = "▸ "
		}
		if item.meta != "" {
			titleRow := marker + truncateCells(item.label, max(10, contentWidth-2))
			metaRow := "  " + truncateCells(item.meta, max(10, contentWidth-2))
			if selected {
				lines = append(lines, selectedRowStyle.Render(padCells(titleRow, contentWidth)))
				lines = append(lines, selectedRowStyle.Render(padCells(metaRow, contentWidth)))
			} else {
				lines = append(lines, textStyle.Render(titleRow))
				lines = append(lines, mutedStyle.Render(metaRow))
			}
			continue
		}
		label := truncateCells(item.label, max(10, contentWidth-2))
		row := marker + label
		if item.desc != "" {
			room := contentWidth - lipgloss.Width(row) - 2
			if room > 8 {
				row += "  " + truncateCells(item.desc, room)
			}
		}
		if selected {
			lines = append(lines, selectedRowStyle.Render(padCells(row, contentWidth)))
		} else {
			lines = append(lines, mutedStyle.Render(row))
		}
	}
	if len(items) == 0 {
		lines = append(lines, dimStyle.Render("  no matches"))
	}
	lines = append(lines, "")
	footer := p.footerHint
	if footer == "" {
		footer = "  ↑/↓ select · Enter confirm · Esc cancel"
	}
	lines = append(lines, dimStyle.Render(footer))

	box := panelStyle.Width(panelWidth).Render(strings.Join(lines, "\n"))
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, box)
}
