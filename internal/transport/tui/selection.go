package tui

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"
	xansi "github.com/charmbracelet/x/ansi"
)

type cellPos struct {
	line, col int
}

type selectionState struct {
	anchor, head cellPos
	dragging     bool
}

type copiedMsg struct {
	chars int
	text  string
	err   error
}

func (s *selectionState) ordered() (cellPos, cellPos) {
	a, b := s.anchor, s.head
	if a.line > b.line || (a.line == b.line && a.col > b.col) {
		return b, a
	}
	return a, b
}

func (s *selectionState) empty() bool {
	return s.anchor == s.head
}

func (m *model) absPos(x, y int) cellPos {
	body := max(1, m.bodyHeight())
	y = min(max(y, 0), body-1)
	x = min(max(x, 0), m.contentWidth()-1)
	return cellPos{line: m.vp.YOffset() + y, col: x}
}

func (m *model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		m.selection = nil
		switch msg.Button {
		case tea.MouseWheelUp:
			m.vp.ScrollUp(3)
		case tea.MouseWheelDown:
			m.vp.ScrollDown(3)
		}
		return m, nil
	case tea.MouseClickMsg:
		if msg.Button != tea.MouseLeft {
			return m, nil
		}
		if msg.Y >= 0 && msg.Y < m.bodyHeight() && msg.X >= 0 && msg.X < m.contentWidth() {
			pos := m.absPos(msg.X, msg.Y)
			m.selection = &selectionState{anchor: pos, head: pos, dragging: true}
		} else {
			m.selection = nil
		}
		return m, nil
	case tea.MouseMotionMsg:
		if m.selection == nil || !m.selection.dragging {
			return m, nil
		}
		body := m.bodyHeight()
		if msg.Y <= 0 && m.vp.YOffset() > 0 {
			m.vp.ScrollUp(1)
		} else if msg.Y >= body-1 {
			m.vp.ScrollDown(1)
		}
		m.selection.head = m.absPos(msg.X, msg.Y)
		return m, nil
	case tea.MouseReleaseMsg:
		if m.selection == nil || !m.selection.dragging {
			return m, nil
		}
		m.selection.dragging = false
		if m.selection.empty() {
			pos := m.selection.anchor
			m.selection = nil
			m.handleTranscriptClick(pos.line)
			return m, nil
		}
		text := m.selectedText()
		if text == "" {
			m.selection = nil
			return m, nil
		}
		return m, copyNative(text)
	}
	return m, nil
}

func (m *model) applySelection(body []string, offset int) {
	if m.selection == nil {
		return
	}
	start, end := m.selection.ordered()
	for i := range body {
		line := offset + i
		if line < start.line || line > end.line {
			continue
		}
		from := 0
		if line == start.line {
			from = start.col
		}
		to := m.contentWidth() - 1
		if line == end.line {
			to = end.col
		}
		if to < from {
			continue
		}
		body[i] = highlightCells(body[i], from, to)
	}
}

func (m *model) selectedText() string {
	if m.selection == nil {
		return ""
	}
	start, end := m.selection.ordered()
	content := strings.Split(m.vp.GetContent(), "\n")
	if start.line < 0 || start.line >= len(content) {
		return ""
	}
	if end.line >= len(content) {
		end.line = len(content) - 1
	}
	var b strings.Builder
	for line := start.line; line <= end.line; line++ {
		from := 0
		if line == start.line {
			from = start.col
		}
		to := m.contentWidth() - 1
		if line == end.line {
			to = end.col
		}
		if to < from {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRight(cellsText(content[line], from, to), " "))
		if b.Len() > 1<<20 {
			break
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func copyNative(text string) tea.Cmd {
	return func() tea.Msg {
		chars := utf8.RuneCountInString(text)
		if strings.TrimSpace(os.Getenv("MOTE_NO_NATIVE_CLIPBOARD")) != "" {
			return copiedMsg{chars: chars, text: text, err: errors.New("native clipboard disabled")}
		}
		err := clipboard.WriteAll(text)
		return copiedMsg{chars: chars, text: text, err: err}
	}
}

func copyNotice(msg copiedMsg) string {
	if msg.chars == 0 {
		return "Nothing selected"
	}
	return fmt.Sprintf("Copied %d chars to clipboard", msg.chars)
}

// scanCells walks a rendered row and reports escape sequences (escape != "")
// and printable grapheme clusters with their starting display cell.
func scanCells(line string, fn func(cluster string, width, cell int, escape string)) {
	cell := 0
	for i := 0; i < len(line); {
		if line[i] == 0x1b {
			j := i + 1
			switch {
			case j < len(line) && line[j] == '[':
				j++
				for j < len(line) {
					c := line[j]
					j++
					if c >= 0x40 && c <= 0x7e {
						break
					}
				}
			case j < len(line) && line[j] == ']':
				j++
				for j < len(line) {
					if line[j] == 0x07 {
						j++
						break
					}
					if line[j] == 0x1b && j+1 < len(line) && line[j+1] == '\\' {
						j += 2
						break
					}
					j++
				}
			default:
				j = min(len(line), i+2)
			}
			fn("", 0, cell, line[i:j])
			i = j
			continue
		}
		cluster, width := xansi.FirstGraphemeCluster(line[i:], xansi.GraphemeWidth)
		if cluster == "" {
			i++
			continue
		}
		fn(cluster, width, cell, "")
		cell += max(width, 0)
		i += len(cluster)
	}
}

func highlightCells(line string, start, end int) string {
	var b strings.Builder
	reverse := false
	scanCells(line, func(cluster string, width, cell int, escape string) {
		if escape != "" {
			b.WriteString(escape)
			if reverse && sgrResetOrReverseOff(escape) {
				b.WriteString("\x1b[7m")
			}
			return
		}
		selected := cell+max(width, 1) > start && cell <= end
		if selected && !reverse {
			b.WriteString("\x1b[7m")
			reverse = true
		} else if !selected && reverse {
			b.WriteString("\x1b[27m")
			reverse = false
		}
		b.WriteString(cluster)
	})
	if reverse {
		b.WriteString("\x1b[27m")
	}
	return b.String()
}

func sgrResetOrReverseOff(escape string) bool {
	if !strings.HasSuffix(escape, "m") {
		return false
	}
	params := strings.TrimSuffix(strings.TrimPrefix(escape, "\x1b["), "m")
	if params == "" {
		return true
	}
	for _, part := range strings.Split(params, ";") {
		if part == "0" || part == "27" {
			return true
		}
	}
	return false
}

func cellsText(line string, start, end int) string {
	var b strings.Builder
	scanCells(line, func(cluster string, width, cell int, escape string) {
		if escape != "" {
			return
		}
		if cell >= start && cell <= end {
			b.WriteString(cluster)
		}
	})
	return strings.TrimRight(b.String(), " ")
}
