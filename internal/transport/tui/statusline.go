package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
)

func shortenStatusCwd(p string, maxCols int) string {
	if p == "" || maxCols <= 0 {
		return ""
	}
	display := shortenPath(p, 1<<30)
	if lipgloss.Width(display) <= maxCols {
		return display
	}
	parts := strings.Split(strings.ReplaceAll(display, "\\", "/"), "/")
	kept := parts[:0]
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	parts = kept
	if len(parts) >= 2 {
		two := "…/" + parts[len(parts)-2] + "/" + parts[len(parts)-1]
		if lipgloss.Width(two) <= maxCols {
			return two
		}
	}
	if len(parts) >= 1 {
		tail := "…/" + parts[len(parts)-1]
		if lipgloss.Width(tail) <= maxCols {
			return tail
		}
	}
	return truncateCells(display, maxCols)
}

// statusBadge is an optional state chip (background jobs, subagents) shown on
// the left side of the status line.
type statusBadge struct {
	text    string
	warning bool
}

// statusInfo is the transport-agnostic input for the bottom status line.
// Mote, jig and ris share this layout contract:
//
//	● <mode> · <model>[:<effort>] · <cwd> (<branch>)   ctx N% · ↑in ↓out tok   <hint>
//
// The left side is session identity/state, the right side is context/usage
// telemetry and an optional contextual hint. Narrow terminals drop optional
// segments in a fixed order (hint, tokens, branch/long cwd) and never wrap.
type statusInfo struct {
	mode          string
	model         string
	cwd           string
	branch        string
	contextTokens int
	contextWindow int
	inputTokens   int
	outputTokens  int
	badges        []statusBadge
	hintFull      string
	hintShort     string
}

func statusModeStyle(mode string) lipgloss.Style {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "plan":
		return infoStyle
	case "auto":
		return brandStyle
	case "yolo":
		return warningStyle
	default:
		return textStyle
	}
}

func statusContextStyle(pct int) lipgloss.Style {
	switch {
	case pct >= 90:
		return errorStyle
	case pct >= 70:
		return warningStyle
	default:
		return mutedStyle
	}
}

func statusJoin(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, dimStyle.Render(" · "))
}

func statusLeft(mode, model, cwd, branch string, badges []statusBadge) string {
	var out strings.Builder
	if mode != "" {
		out.WriteString(statusModeStyle(mode).Render("● " + mode))
	}
	sep := dimStyle.Render(" · ")
	if model != "" {
		if out.Len() > 0 {
			out.WriteString(sep)
		}
		out.WriteString(textStyle.Render(model))
	}
	if cwd != "" {
		if out.Len() > 0 {
			out.WriteString(sep)
		}
		out.WriteString(mutedStyle.Render(cwd))
		if branch != "" {
			out.WriteString(" ")
			out.WriteString(infoStyle.Render("(" + branch + ")"))
		}
	}
	for _, badge := range badges {
		if badge.text == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteString(sep)
		}
		if badge.warning {
			out.WriteString(warningStyle.Render(badge.text))
		} else {
			out.WriteString(infoStyle.Render(badge.text))
		}
	}
	return out.String()
}

func statusStats(ctxPart, tokPart string) (full, short string) {
	full = statusJoin(ctxPart, tokPart)
	if ctxPart != "" {
		short = ctxPart
	} else {
		short = tokPart
	}
	return full, short
}

func composeStatusLine(width int, left, stats, hint string) (string, bool) {
	right := stats
	if hint != "" {
		right = statusJoinWithGap(right, hint, 2)
	}
	if right == "" {
		if lipgloss.Width(left) <= width {
			return left, true
		}
		return "", false
	}
	lw, rw := lipgloss.Width(left), lipgloss.Width(right)
	if lw+2+rw > width {
		return "", false
	}
	return left + spaces(width-lw-rw) + right, true
}

func statusJoinWithGap(left, right string, gap int) string {
	if left == "" {
		return right
	}
	if right == "" {
		return left
	}
	return left + spaces(gap) + right
}

func renderStatusLine(info statusInfo, width int) string {
	if width <= 0 {
		return ""
	}
	model := info.model
	leftMin := statusLeft(info.mode, model, "", "", nil)
	leftCompact := statusLeft(info.mode, model, shortenStatusCwd(info.cwd, 16), "", info.badges)
	leftFull := statusLeft(info.mode, model, shortenStatusCwd(info.cwd, 28), info.branch, info.badges)

	ctxPart := ""
	if info.contextWindow > 0 {
		pct := info.contextTokens * 100 / info.contextWindow
		ctxPart = statusContextStyle(pct).Render(fmt.Sprintf("ctx %d%%", pct))
	}
	tokPart := ""
	if info.inputTokens > 0 || info.outputTokens > 0 {
		tokPart = mutedStyle.Render("↑" + formatCompact(info.inputTokens) + " ↓" + formatCompact(info.outputTokens) + " tok")
	}
	statsFull, statsShort := statusStats(ctxPart, tokPart)
	hintFull, hintShort := "", ""
	if info.hintFull != "" {
		hintFull = dimStyle.Render(info.hintFull)
	}
	if info.hintShort != "" {
		hintShort = dimStyle.Render(info.hintShort)
	}

	candidates := []struct{ left, stats, hint string }{
		{leftFull, statsFull, hintFull},
		{leftFull, statsFull, hintShort},
		{leftFull, statsFull, ""},
		{leftCompact, statsFull, hintShort},
		{leftCompact, statsFull, ""},
		{leftMin, statsFull, hintShort},
		{leftMin, statsFull, ""},
		{leftMin, statsShort, hintShort},
		{leftMin, statsShort, ""},
	}
	for _, c := range candidates {
		if line, ok := composeStatusLine(width, c.left, c.stats, c.hint); ok {
			return line
		}
	}
	if leftMin == "" {
		return ""
	}
	return truncateCells(leftMin, width)
}
