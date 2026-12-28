package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/zhimoe/mote/internal/protocol"
)

const maxVisibleSteps = 7

func stepTerminal(status string) bool {
	switch status {
	case "completed", "done", "failed", "skipped":
		return true
	default:
		return false
	}
}

func (m *model) liveSteps() []protocol.PlanItem {
	if m.plan == nil {
		return nil
	}
	return m.plan.items
}

func (m *model) stepChecklistVisible() bool {
	items := m.liveSteps()
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if !stepTerminal(item.Status) {
			return true
		}
	}
	return false
}

func stepWindow(items []protocol.PlanItem) (start, shown, earlier, more int) {
	total := len(items)
	if total == 0 {
		return 0, 0, 0, 0
	}
	shown = min(maxVisibleSteps, total)
	if total <= maxVisibleSteps {
		return 0, total, 0, 0
	}
	anchor := total
	for i, item := range items {
		if item.Status == "in_progress" {
			anchor = i
			break
		}
	}
	if anchor == total {
		for i, item := range items {
			if !stepTerminal(item.Status) {
				anchor = i
				break
			}
		}
	}
	if anchor < total {
		start = max(0, anchor-3)
		if start+shown > total {
			start = total - shown
		}
	} else {
		start = total - shown
	}
	return start, shown, start, total - start - shown
}

func (m *model) stepChecklistHeight() int {
	if !m.stepChecklistVisible() {
		return 0
	}
	_, shown, earlier, more := stepWindow(m.liveSteps())
	height := 1 + shown
	if earlier > 0 {
		height++
	}
	if more > 0 {
		height++
	}
	return height
}

func (m *model) stepFocus() string {
	if !m.busy || m.shellCancel != nil || m.asyncOp != "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(m.phase)) {
	case "running tool":
		return toolFocusPhrase(m.phaseDetail)
	case "thinking", "thought":
		return "Thinking"
	case "generating":
		return "Writing response"
	case "error":
		return ""
	}
	if m.phase != "" {
		return m.phase
	}
	return ""
}

func (m *model) stepChecklistLines(width int) []string {
	items := m.liveSteps()
	if len(items) == 0 || !m.stepChecklistVisible() {
		return nil
	}
	completed, failed, skipped := 0, 0, 0
	for _, item := range items {
		switch item.Status {
		case "completed", "done":
			completed++
		case "failed":
			failed++
		case "skipped":
			skipped++
		}
	}
	finished := completed + failed + skipped
	var counts strings.Builder
	if finished == 0 {
		fmt.Fprintf(&counts, "%d steps", len(items))
	} else {
		fmt.Fprintf(&counts, "%d/%d steps", finished, len(items))
	}
	if failed > 0 {
		fmt.Fprintf(&counts, " · %d failed", failed)
	}
	if skipped > 0 {
		fmt.Fprintf(&counts, " · %d skipped", skipped)
	}
	header := "  " + mutedStyle.Render(counts.String())
	if focus := m.stepFocus(); focus != "" {
		room := max(8, width-lipgloss.Width(header)-6)
		header += " " + dimStyle.Render("·") + " " + dimStyle.Render(truncateCells(focus+"…", room))
	}
	out := []string{header}
	start, shown, earlier, more := stepWindow(items)
	if earlier > 0 {
		out = append(out, "  "+dimStyle.Render(fmt.Sprintf("⋮ %d earlier", earlier)))
	}
	activeTitleStyle := textStyle.Bold(true)
	for _, item := range items[start : start+shown] {
		var icon string
		var iconStyle, titleStyle lipgloss.Style
		switch item.Status {
		case "in_progress":
			icon, iconStyle, titleStyle = "▸", taskStyle, activeTitleStyle
		case "completed", "done":
			icon, iconStyle, titleStyle = "✓", successStyle, mutedStyle
		case "failed":
			icon, iconStyle, titleStyle = "✗", errorStyle, warningStyle
		case "skipped":
			icon, iconStyle, titleStyle = "⊘", dimStyle, dimStyle
		default:
			icon, iconStyle, titleStyle = "-", mutedStyle, dimStyle
		}
		title := truncateCells(oneLine(item.Title), max(10, width-6))
		out = append(out, "  "+iconStyle.Render(icon)+" "+titleStyle.Render(title))
	}
	if more > 0 {
		out = append(out, "  "+dimStyle.Render(fmt.Sprintf("⋮ %d more", more)))
	}
	return out
}
