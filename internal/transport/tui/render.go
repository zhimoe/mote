package tui

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/version"
)

type entryKind int

const (
	entryNotice entryKind = iota
	entryUser
	entryAssistant
	entryThinking
	entryTool
	entryError
	entryReceipt
	entryRaw
)

type entry struct {
	id         uint64
	kind       entryKind
	text       string
	title      string
	detail     string
	meta       string
	batchID    string
	durationMS int64
	startedAt  time.Time
	finishedAt time.Time
	patchFiles []string
	messageID  string
	lines      []string
	isError    bool
	running    bool
	expanded   bool
	activity   activityCounts

	rendered         []string
	renderedWidth    int
	renderedThoughts bool
	renderedOK       bool
}

// ---------------------------------------------------------------------------
// Text helpers

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\t", "  ")), " ")
}

func truncateCells(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= width {
		return s
	}
	return xansi.Truncate(s, width, "…")
}

func fitLine(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return xansi.Truncate(s, width, "")
}

func padCells(s string, width int) string {
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func spaces(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(" ", n)
}

func wrapCells(s string, width int) []string {
	width = max(1, width)
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\t", "  ")
	var out []string
	for _, logical := range strings.Split(s, "\n") {
		if logical == "" {
			out = append(out, "")
			continue
		}
		wrapped := xansi.Wordwrap(logical, width, "")
		for _, line := range strings.Split(wrapped, "\n") {
			if lipgloss.Width(line) > width {
				out = append(out, strings.Split(xansi.Hardwrap(line, width, false), "\n")...)
				continue
			}
			out = append(out, line)
		}
	}
	return out
}

func formatCompact(n int) string {
	switch {
	case n < 0:
		return "0"
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 10000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	case n < 1000000:
		return fmt.Sprintf("%dk", n/1000)
	default:
		return fmt.Sprintf("%.1fM", float64(n)/1000000)
	}
}

func shortenPath(p string, maxCols int) string {
	if p == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		prefix := home + string(os.PathSeparator)
		if goruntime.GOOS == "windows" {
			if strings.EqualFold(p, home) {
				p = "~"
			} else if len(p) > len(prefix) && strings.EqualFold(p[:len(prefix)], prefix) {
				p = "~" + p[len(home):]
			}
		} else if p == home || strings.HasPrefix(p, prefix) {
			p = "~" + strings.TrimPrefix(p, home)
		}
	}
	if lipgloss.Width(p) <= maxCols {
		return p
	}
	parts := strings.Split(filepath.ToSlash(p), "/")
	if len(parts) >= 2 {
		tail := "…/" + parts[len(parts)-2] + "/" + parts[len(parts)-1]
		if lipgloss.Width(tail) <= maxCols {
			return tail
		}
	}
	return truncateCells(p, maxCols)
}

func detectGitBranch(dir string) string {
	cur := dir
	for {
		gitPath := filepath.Join(cur, ".git")
		if info, err := os.Stat(gitPath); err == nil {
			headPath := filepath.Join(gitPath, "HEAD")
			if !info.IsDir() {
				data, err := os.ReadFile(gitPath)
				if err != nil {
					return ""
				}
				line := strings.TrimSpace(string(data))
				if rest, ok := strings.CutPrefix(line, "gitdir:"); ok {
					gitDir := strings.TrimSpace(rest)
					if !filepath.IsAbs(gitDir) {
						gitDir = filepath.Join(cur, gitDir)
					}
					headPath = filepath.Join(gitDir, "HEAD")
				}
			}
			data, err := os.ReadFile(headPath)
			if err != nil {
				return ""
			}
			head := strings.TrimSpace(string(data))
			if ref, ok := strings.CutPrefix(head, "ref: refs/heads/"); ok {
				return ref
			}
			if len(head) >= 7 {
				return head[:7]
			}
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur || parent == "" {
			return ""
		}
		cur = parent
	}
}

func lastRunes(s string, n int) string {
	if n <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[len(runes)-n:])
}

// ---------------------------------------------------------------------------
// Banner

const (
	bannerLabelWidth     = 11
	bannerSlogan         = "Coding agent written in Go"
	bannerShortcutsReady = "/resume · /model · /help · Shift+Tab mode · Ctrl+V image"
	bannerShortcutsNoKey = "/login · /resume · /model · /help · Ctrl+V image"
)

func buildBanner(rt *runtime.Runtime, sessionID string, width int) []string {
	if rt == nil {
		return nil
	}
	// Span the full content width so the longest row (Shortcuts) has room to
	// stay on a single line instead of wrapping under the label column.
	bw := max(8, width)
	rule := bannerRuleStyle.Render(strings.Repeat("─", bw))
	title := brandStyle.Render("✦ Mote") + dimStyle.Render(" · v"+versionString())

	var out []string
	out = append(out, rule)
	if 2+lipgloss.Width(title)+5+lipgloss.Width(bannerSlogan) <= bw {
		out = append(out, "  "+title+mutedStyle.Render("  —  "+bannerSlogan))
	} else {
		out = append(out, "  "+title)
		for _, line := range wrapCells(bannerSlogan, bw-4) {
			out = append(out, "    "+mutedStyle.Render(line))
		}
	}
	out = append(out, "")

	if ws := rt.Config.Workspace; ws != "" {
		wsRoom := max(20, bw-bannerLabelWidth-4)
		branch := detectGitBranch(ws)
		wsPathRoom := wsRoom
		if branch != "" {
			wsPathRoom = max(12, wsRoom-lipgloss.Width(branch)-3)
		}
		wsDisplay := shortenPath(ws, wsPathRoom)
		if branch != "" {
			wsDisplay += " (" + branch + ")"
		}
		out = append(out, bannerRowNoWrap("Workspace", wsDisplay, bw, textStyle)...)
	}

	prov, model := rt.SessionModel(sessionID)
	prof, _ := rt.Profile(prov)
	keyOK := rt.ProviderKeyConfigured(prov)
	modelText := prov + "/" + model
	if prof.ReasoningEffort != "" && prof.ReasoningEffort != "off" {
		modelText += ":" + prof.ReasoningEffort
	}
	if keyOK {
		modelText += " ✓"
	} else {
		modelText += " (no key — run /login)"
	}

	active, deferred := rt.Registry.ListNames()
	skills := len(rt.ListSkills())
	commands := len(rt.Commands)
	plugins := len(rt.Plugins.List())
	connected := 0
	for _, s := range rt.MCP.Status() {
		if s.Connected {
			connected++
		}
	}
	var resources []string
	resources = append(resources, fmt.Sprintf("%d tools", len(active)+len(deferred)))
	if skills > 0 {
		resources = append(resources, fmt.Sprintf("%d skills", skills))
	}
	if commands > 0 {
		resources = append(resources, fmt.Sprintf("%d commands", commands))
	}
	if connected > 0 {
		resources = append(resources, fmt.Sprintf("%d MCP", connected))
	}
	if plugins > 0 {
		resources = append(resources, fmt.Sprintf("%d plugins", plugins))
	}
	if mode := rt.Config.Sandbox.Mode; mode != "" {
		resources = append(resources, "sandbox:"+mode)
	}

	modelStyle := textStyle
	shortcuts := bannerShortcutsReady
	if !keyOK {
		modelStyle = warningStyle
		shortcuts = bannerShortcutsNoKey
	}
	out = append(out, bannerRow("Model", modelText, bw, modelStyle)...)
	out = append(out, bannerRow("Runtime", strings.Join(resources, " · "), bw, mutedStyle)...)
	out = append(out, bannerRowNoWrap("Shortcuts", shortcuts, bw, mutedStyle)...)
	out = append(out, rule)
	out = append(out, "")

	for _, warning := range bannerDiagnostics(rt) {
		for _, line := range wrapCells("! "+warning, bw-2) {
			out = append(out, "  "+warningStyle.Render(line))
		}
	}
	return out
}

func bannerRow(label, value string, width int, style lipgloss.Style) []string {
	if width-bannerLabelWidth-4 >= 20 {
		lines := wrapCells(value, width-bannerLabelWidth-4)
		out := make([]string, 0, len(lines))
		for i, line := range lines {
			if i == 0 {
				out = append(out, "    "+dimStyle.Render(padCells(label, bannerLabelWidth))+style.Render(line))
			} else {
				out = append(out, spaces(4+bannerLabelWidth)+style.Render(line))
			}
		}
		return out
	}
	out := []string{"    " + dimStyle.Render(label)}
	for _, line := range wrapCells(value, width-6) {
		out = append(out, "      "+style.Render(line))
	}
	return out
}

// bannerRowNoWrap renders a banner row on exactly one line. Narrow terminals
// truncate the value instead of wrapping it, so labels and their values stay
// associated on the same terminal row.
func bannerRowNoWrap(label, value string, width int, style lipgloss.Style) []string {
	if width-bannerLabelWidth-4 >= 20 {
		value = truncateCells(value, width-bannerLabelWidth-4)
		return []string{"    " + dimStyle.Render(padCells(label, bannerLabelWidth)) + style.Render(value)}
	}
	value = truncateCells(value, max(6, width-lipgloss.Width(label)-6))
	return []string{"    " + dimStyle.Render(label) + " " + style.Render(value)}
}

func bannerDiagnostics(rt *runtime.Runtime) []string {
	var out []string
	for _, s := range rt.MCP.Status() {
		if !s.Connected && s.Error != "" {
			out = append(out, "MCP "+s.Name+": "+sanitizeOutput(s.Error))
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Markdown

var markdownCache struct {
	mu    sync.Mutex
	width int
	light bool
	r     *glamour.TermRenderer
}

func renderMarkdown(text string, width int) string {
	width = max(20, width)
	text = stripControl(text)
	markdownCache.mu.Lock()
	if markdownCache.r == nil || markdownCache.width != width || markdownCache.light != (theme.name == "light") {
		// Render the structural Markdown even without color, then strip ANSI.
		opts := []glamour.TermRendererOption{
			glamour.WithWordWrap(width),
			glamour.WithStyles(markdownStyle(theme)),
			// Keep Chroma code colors in the same truecolor space as the palette.
			glamour.WithChromaFormatter("terminal16m"),
		}
		r, err := glamour.NewTermRenderer(opts...)
		if err != nil {
			markdownCache.mu.Unlock()
			return strings.Join(wrapCells(text, width), "\n")
		}
		markdownCache.r = r
		markdownCache.width = width
		markdownCache.light = theme.name == "light"
	}
	out, err := markdownCache.r.Render(text)
	markdownCache.mu.Unlock()
	if err != nil {
		return strings.Join(wrapCells(text, width), "\n")
	}
	if !theme.colorsOn {
		out = xansi.Strip(out)
	}
	return strings.TrimRight(out, "\n")
}

func markdownStyle(p palette) ansi.StyleConfig {
	base := styles.DarkStyleConfig
	if p.name == "light" {
		base = styles.LightStyleConfig
	}
	str := func(v string) *string { return &v }
	yes := func(v bool) *bool { return &v }
	set := func(block *ansi.StyleBlock, color string, bold bool) {
		block.Color = str(color)
		block.Bold = yes(bold)
	}
	set(&base.Document, string(p.text), false)
	margin := uint(0)
	base.Document.Margin = &margin
	set(&base.Heading, string(p.accent), true)
	set(&base.H1, string(p.accent), true)
	set(&base.H2, string(p.accent), true)
	set(&base.H3, string(p.info), true)
	base.H1.BackgroundColor = nil
	base.H1.Prefix, base.H1.Suffix = "", ""
	base.H2.Prefix, base.H2.Suffix = "", ""
	base.H3.Prefix, base.H3.Suffix = "", ""
	for _, block := range []*ansi.StyleBlock{&base.H4, &base.H5, &base.H6} {
		set(block, string(p.info), true)
		block.Prefix, block.Suffix = "", ""
	}
	base.Text.Color = str(string(p.text))
	base.Paragraph.Color = str(string(p.text))
	base.Strong.Color = str(string(p.text))
	base.Strong.Bold = yes(true)
	base.Emph.Color = str(string(p.text))
	base.Emph.Italic = yes(true)
	base.Code.Color = str(string(p.accent))
	base.Code.BackgroundColor = str(string(p.surface))
	base.CodeBlock.BackgroundColor = str(string(p.surface))
	base.CodeBlock.Color = str(string(p.text))
	base.CodeBlock.Chroma = &ansi.Chroma{
		Text:                ansi.StylePrimitive{Color: str(p.text)},
		Error:               ansi.StylePrimitive{Color: str(p.error)},
		Comment:             ansi.StylePrimitive{Color: str(p.codeComment)},
		CommentPreproc:      ansi.StylePrimitive{Color: str(p.codeKeyword)},
		Keyword:             ansi.StylePrimitive{Color: str(p.codeKeyword)},
		KeywordReserved:     ansi.StylePrimitive{Color: str(p.codeKeyword)},
		KeywordNamespace:    ansi.StylePrimitive{Color: str(p.codeKeyword)},
		KeywordType:         ansi.StylePrimitive{Color: str(p.codeType)},
		Operator:            ansi.StylePrimitive{Color: str(p.text)},
		Punctuation:         ansi.StylePrimitive{Color: str(p.text)},
		Name:                ansi.StylePrimitive{Color: str(p.codeVariable)},
		NameBuiltin:         ansi.StylePrimitive{Color: str(p.codeFunction)},
		NameTag:             ansi.StylePrimitive{Color: str(p.codeKeyword)},
		NameAttribute:       ansi.StylePrimitive{Color: str(p.codeVariable)},
		NameClass:           ansi.StylePrimitive{Color: str(p.codeType)},
		NameConstant:        ansi.StylePrimitive{Color: str(p.codeType)},
		NameDecorator:       ansi.StylePrimitive{Color: str(p.codeFunction)},
		NameFunction:        ansi.StylePrimitive{Color: str(p.codeFunction)},
		LiteralNumber:       ansi.StylePrimitive{Color: str(p.codeType)},
		LiteralString:       ansi.StylePrimitive{Color: str(p.codeString)},
		LiteralStringEscape: ansi.StylePrimitive{Color: str(p.codeKeyword)},
		GenericDeleted:      ansi.StylePrimitive{Color: str(p.error)},
		GenericInserted:     ansi.StylePrimitive{Color: str(p.success)},
		GenericEmph:         ansi.StylePrimitive{Color: str(p.text), Italic: yes(true)},
		GenericStrong:       ansi.StylePrimitive{Color: str(p.text), Bold: yes(true)},
	}
	base.Link.Color = str(string(p.link))
	base.LinkText.Color = str(string(p.link))
	base.LinkText.Underline = yes(true)
	base.Item.Color = str(string(p.accent))
	base.Enumeration.Color = str(string(p.accent))
	base.HorizontalRule.Color = str(string(p.border))
	base.BlockQuote.Color = str(string(p.muted))
	base.BlockQuote.Indent = new(uint)
	*base.BlockQuote.Indent = 1
	base.Table.Color = str(string(p.text))
	return base
}

// ---------------------------------------------------------------------------
// Entries

func (e *entry) render(width int, showThoughts bool) []string {
	if e.renderedOK && e.renderedWidth == width && e.renderedThoughts == showThoughts {
		return e.rendered
	}
	lines := e.renderLines(width, showThoughts)
	e.rendered = lines
	e.renderedWidth = width
	e.renderedThoughts = showThoughts
	e.renderedOK = true
	return lines
}

func (e *entry) invalidate() {
	e.renderedOK = false
}

func (e *entry) renderLines(width int, showThoughts bool) []string {
	width = max(8, width)
	switch e.kind {
	case entryUser:
		return renderUserMessage(e.text, width)
	case entryAssistant:
		md := renderMarkdown(e.text, width-4)
		lines := strings.Split(md, "\n")
		out := make([]string, 0, len(lines)+1)
		for _, line := range lines {
			if line == "" {
				out = append(out, "")
				continue
			}
			out = append(out, "  "+line)
		}
		out = append(out, "")
		return out
	case entryThinking:
		if !showThoughts || strings.TrimSpace(e.text) == "" {
			return nil
		}
		label := "Thought"
		if e.meta != "" {
			label += " for " + e.meta
		}
		if summary := e.activity.summary(); summary != "" {
			label += ", " + summary
		} else {
			lineCount := strings.Count(strings.TrimSpace(e.text), "\n") + 1
			noun := "lines"
			if lineCount == 1 {
				noun = "line"
			}
			label += fmt.Sprintf(" (%d %s)", lineCount, noun)
		}
		icon := "✧"
		headerStyle := thoughtStyle
		if e.expanded {
			icon = "✦"
			headerStyle = brandStyle
		}
		base := "  " + headerStyle.Render(icon+" "+label)
		if e.expanded {
			out := []string{appendHint(base, "click / Ctrl+O to collapse", width)}
			out = append(out, blockLines(e.text, width, 2, mutedStyle, borderStyle, false, 120)...)
			return out
		}
		const hint = "Ctrl+O to expand"
		hintWidth := lipgloss.Width(dimStyle.Render(" (" + hint + ")"))
		if preview := thoughtPreview(e.text); preview != "" {
			room := width - lipgloss.Width(base) - hintWidth - 5
			if room >= 12 {
				base += dimStyle.Render(" · ") + mutedStyle.Render(truncateCells(preview, room))
			}
		}
		return []string{appendHint(base, hint, width)}
	case entryTool:
		return renderToolEntry(e, width)
	case entryError:
		out := []string{}
		for i, line := range wrapCells(e.text, width-4) {
			var prefix string
			if i == 0 {
				prefix = "  " + errorStyle.Render("✗ ")
			} else {
				prefix = "    "
			}
			out = append(out, prefix+errorStyle.Render(line))
		}
		return append(out, "")
	case entryReceipt:
		return []string{"  " + dimStyle.Render(e.text), ""}
	case entryRaw:
		out := make([]string, 0, len(e.lines)+1)
		for _, line := range e.lines {
			for _, wrapped := range wrapCells(line, width) {
				out = append(out, fitLine(wrapped, width))
			}
		}
		return append(out, "")
	default:
		out := []string{}
		for i, line := range wrapCells(e.text, width-4) {
			var prefix string
			if i == 0 {
				prefix = "  " + brandStyle.Render("• ")
			} else {
				prefix = "    "
			}
			out = append(out, prefix+mutedStyle.Render(line))
		}
		return append(out, "")
	}
}

func renderUserLine(line string) string {
	matches := imageChipRe.FindAllStringIndex(line, -1)
	if len(matches) == 0 {
		return userTextStyle.Render(line)
	}
	var b strings.Builder
	pos := 0
	for _, loc := range matches {
		if loc[0] > pos {
			b.WriteString(userTextStyle.Render(line[pos:loc[0]]))
		}
		b.WriteString(brandStyle.Render(line[loc[0]:loc[1]]))
		pos = loc[1]
	}
	if pos < len(line) {
		b.WriteString(userTextStyle.Render(line[pos:]))
	}
	return b.String()
}

func renderUserMessage(text string, width int) []string {
	text = sanitizeOutput(text)
	inner := max(4, width-4)
	wrapped := wrapCells(text, inner)
	out := make([]string, 0, len(wrapped)+1)
	for i, line := range wrapped {
		styled := renderUserLine(line)
		if i == 0 {
			out = append(out, userPrefixStyle.Render("❯ ")+styled)
		} else {
			out = append(out, "  "+styled)
		}
	}
	return append(out, "")
}

type toolCategory int

const (
	toolStandalone toolCategory = iota
	toolExplore
	toolCommand
	toolEdit
	toolWeb
	toolGit
	toolMcp
	toolAgent
	toolSilentMeta
)

func toolCategoryOf(name string) toolCategory {
	n := strings.ToLower(strings.TrimSpace(name))
	if isSilentMetaTool(n) {
		return toolSilentMeta
	}
	if isWebTool(n) {
		return toolWeb
	}
	if isGitReadTool(n) {
		return toolGit
	}
	switch toolKindOf(n) {
	case toolKindRead, toolKindSearch:
		return toolExplore
	case toolKindExec:
		return toolCommand
	case toolKindEdit:
		return toolEdit
	case toolKindMcp:
		return toolMcp
	case toolKindTask:
		return toolAgent
	default:
		return toolStandalone
	}
}

func isMergeableToolCat(cat toolCategory) bool {
	switch cat {
	case toolExplore, toolCommand, toolEdit, toolWeb, toolGit, toolMcp:
		return true
	default:
		return false
	}
}

func isGroupableTool(e *entry) bool {
	if e.kind != entryTool {
		return false
	}
	cat := toolCategoryOf(e.title)
	return isMergeableToolCat(cat) || cat == toolAgent
}

func sameToolGroupMember(anchor *entry, candidate *entry) bool {
	if candidate.kind != entryTool {
		return false
	}
	cat := toolCategoryOf(candidate.title)
	if cat == toolSilentMeta {
		return true
	}
	anchorCat := toolCategoryOf(anchor.title)
	if cat != anchorCat {
		return false
	}
	if anchorCat == toolAgent {
		// Group consecutive subagent spawns/tasks into a single tree, while
		// keeping distinct coordination verbs (wait_agent, merge_agent, ...)
		// on their own clear rows.
		return isSubagentSpawnTool(anchor.title) && isSubagentSpawnTool(candidate.title)
	}
	return isMergeableToolCat(anchorCat)
}

// toolGroupRun returns the contiguous run of same-category tools around idx,
// silently bridging over SilentMeta tools (such as tool_search).
func toolGroupRun(entries []entry, idx int) (int, int) {
	if idx < 0 || idx >= len(entries) || !isGroupableTool(&entries[idx]) {
		return idx, idx
	}
	anchor := &entries[idx]
	start := idx
	for start > 0 && sameToolGroupMember(anchor, &entries[start-1]) {
		start--
	}
	// Do not swallow leading silent meta entries into this run.
	for start < idx && toolCategoryOf(entries[start].title) == toolSilentMeta {
		start++
	}
	end := idx + 1
	for end < len(entries) && sameToolGroupMember(anchor, &entries[end]) {
		end++
	}
	// Trim trailing silent meta entries that are not bridging to another member.
	for end > idx+1 && toolCategoryOf(entries[end-1].title) == toolSilentMeta {
		end--
	}
	return start, end
}

func toolGroupCollapsible(entries []entry) bool {
	for i := range entries {
		if canCollapse(&entries[i]) {
			return true
		}
	}
	return false
}

func toolGroupExpanded(entries []entry) bool {
	for i := range entries {
		if entries[i].expanded {
			return true
		}
	}
	return false
}

// turnCollapseMinLines is the minimum number of collapsed process lines in a
// completed turn before it automatically rolls up into a single "Worked for..."
// header line.
const turnCollapseMinLines = 8

type clickTargetKind int

const (
	clickNone clickTargetKind = iota
	clickTurn
	clickEntry
	clickGroup
)

type clickTarget struct {
	kind    clickTargetKind
	turnKey string
	start   int
	end     int
}

func turnKeyForEntry(entries []entry, userIdx int) string {
	e := entries[userIdx]
	if e.messageID != "" {
		return "m:" + e.messageID
	}
	if e.id != 0 {
		return fmt.Sprintf("e:%d", e.id)
	}
	return fmt.Sprintf("u:%d", userIdx)
}

func renderSegmentWithTargets(entries []entry, start, end, width int, showThoughts bool) ([]string, map[int]clickTarget) {
	var out []string
	targets := map[int]clickTarget{}
	for i := start; i < end; {
		if entries[i].kind == entryTool && toolCategoryOf(entries[i].title) == toolSilentMeta {
			if entries[i].expanded {
				lineIdx := len(out)
				rendered := entries[i].render(width, showThoughts)
				if len(rendered) > 0 && canCollapse(&entries[i]) {
					targets[lineIdx] = clickTarget{kind: clickEntry, start: i, end: i + 1}
				}
				out = append(out, rendered...)
			}
			i++
			continue
		}
		if isGroupableTool(&entries[i]) {
			_, runEnd := toolGroupRun(entries[:end], i)
			if runEnd > end {
				runEnd = end
			}
			group := make([]*entry, 0, runEnd-i)
			for k := i; k < runEnd; k++ {
				group = append(group, &entries[k])
			}
			lineIdx := len(out)
			rendered := renderToolGroup(group, width)
			if len(rendered) > 0 && toolGroupCollapsible(entries[i:runEnd]) {
				targets[lineIdx] = clickTarget{kind: clickGroup, start: i, end: runEnd}
			}
			out = append(out, rendered...)
			i = runEnd
			continue
		}
		lineIdx := len(out)
		rendered := entries[i].render(width, showThoughts)
		if len(rendered) > 0 && canCollapse(&entries[i]) {
			targets[lineIdx] = clickTarget{kind: clickEntry, start: i, end: i + 1}
		}
		out = append(out, rendered...)
		i++
	}
	return out, targets
}

// collapsedSegmentLineCount estimates how many lines a turn's process segment
// occupies when all inner groups/thoughts are collapsed.
func collapsedSegmentLineCount(entries []entry, start, end, width int, showThoughts bool) int {
	lines := 0
	for i := start; i < end; {
		e := entries[i]
		if e.kind == entryTool && toolCategoryOf(e.title) == toolSilentMeta {
			i++
			continue
		}
		if isGroupableTool(&entries[i]) {
			_, runEnd := toolGroupRun(entries[:end], i)
			if runEnd > end {
				runEnd = end
			}
			// 1 header line + any inline error lines + any tree child rows for parallel subagents.
			cat := toolCategoryOf(entries[i].title)
			visibleCount := 0
			errorCount := 0
			for k := i; k < runEnd; k++ {
				if toolCategoryOf(entries[k].title) == toolSilentMeta {
					continue
				}
				visibleCount++
				if entries[k].isError {
					errorCount++
				}
			}
			if visibleCount > 0 {
				lines++
				if cat == toolAgent && visibleCount >= 2 {
					lines += visibleCount + errorCount
				} else {
					lines += errorCount
				}
			}
			i = runEnd
			continue
		}
		if e.kind == entryThinking {
			if showThoughts && strings.TrimSpace(e.text) != "" {
				lines++
			}
			i++
			continue
		}
		if e.kind == entryTool {
			lines++
			if e.isError && strings.TrimSpace(e.text) != "" {
				lines += min(2, len(outputLines(e.text, width, true, 2)))
			}
			i++
			continue
		}
		lines += len(e.render(width, showThoughts))
		i++
	}
	return lines
}

func summarizeTurnProcess(entries []entry, start, end int) (string, int64, int) {
	var counts activityCounts
	var toolPtrs []*entry
	for i := start; i < end; i++ {
		e := &entries[i]
		if e.kind != entryTool {
			continue
		}
		counts.addTool(e.title)
		if e.isError {
			counts.addFailure()
		}
		if toolCategoryOf(e.title) != toolSilentMeta {
			toolPtrs = append(toolPtrs, e)
		}
	}
	return counts.summary(), groupDurationMS(toolPtrs), counts.failed
}

func renderTurnSummaryHeader(summary string, durationMS int64, failed int, expanded bool, width int) string {
	icon := "✧"
	titleStyle := thoughtStyle
	hint := "click / Ctrl+O"
	if expanded {
		icon = "✦"
		titleStyle = brandStyle
		hint = "click to collapse"
	}
	label := "Worked"
	if durationMS > 0 {
		label += " for " + formatDuration(time.Duration(durationMS)*time.Millisecond)
	}
	row := "  " + titleStyle.Render(icon+" "+label)
	if summary != "" {
		// Split off trailing "· N failed" so failures stay highlighted in red.
		baseSummary := summary
		if failed > 0 {
			failSuffix := fmt.Sprintf("%d failed", failed)
			if before, ok := strings.CutSuffix(baseSummary, " · "+failSuffix); ok {
				baseSummary = before
			} else if baseSummary == failSuffix {
				baseSummary = ""
			}
		}
		if baseSummary != "" {
			row += dimStyle.Render(" · ") + mutedStyle.Render(baseSummary)
		}
		if failed > 0 {
			row += dimStyle.Render(" · ") + errorStyle.Render(fmt.Sprintf("%d failed", failed))
		}
	}
	return appendHint(row, hint, width)
}

// collectHeavyTurnKeys returns the stable keys of all completed turns that
// currently meet the automatic roll-up threshold.
func collectHeavyTurnKeys(entries []entry, width int, showThoughts bool) []string {
	var keys []string
	for i := 0; i < len(entries); {
		if entries[i].kind != entryUser {
			i++
			continue
		}
		turnEnd := i + 1
		for turnEnd < len(entries) && entries[turnEnd].kind != entryUser {
			turnEnd++
		}
		if _, ok := turnRollupRange(entries, i, turnEnd, width, showThoughts); ok {
			keys = append(keys, turnKeyForEntry(entries, i))
		}
		i = turnEnd
	}
	return keys
}

// turnRollupRange returns the process slice end index (the final assistant
// message index) when a completed turn qualifies for automatic roll-up.
func turnRollupRange(entries []entry, userIdx, turnEnd, width int, showThoughts bool) (int, bool) {
	procStart := userIdx + 1
	if procStart >= turnEnd {
		return 0, false
	}
	finalAssistant := -1
	for k := turnEnd - 1; k >= procStart; k-- {
		switch entries[k].kind {
		case entryRunningPlaceholder:
			return 0, false
		case entryError:
			if finalAssistant == -1 {
				return 0, false
			}
		case entryAssistant:
			if finalAssistant == -1 {
				finalAssistant = k
			}
		case entryTool, entryThinking:
			if finalAssistant == -1 {
				return 0, false
			}
		}
	}
	if finalAssistant <= procStart {
		return 0, false
	}
	for k := procStart; k < turnEnd; k++ {
		if entries[k].running {
			return 0, false
		}
	}
	if collapsedSegmentLineCount(entries, procStart, finalAssistant, width, showThoughts) < turnCollapseMinLines {
		return 0, false
	}
	return finalAssistant, true
}

const entryRunningPlaceholder entryKind = -1

// renderEntries renders the transcript, grouping consecutive tool calls of the
// same semantic category and rolling up heavy completed turns (>= 8 lines).
func renderEntries(entries []entry, width int, showThoughts bool) []string {
	lines, _ := renderEntriesWithTargets(entries, width, showThoughts, nil)
	return lines
}

func renderEntriesWithTargets(entries []entry, width int, showThoughts bool, expandedTurns map[string]bool) ([]string, map[int]clickTarget) {
	var out []string
	targets := map[int]clickTarget{}

	appendMapped := func(lines []string, subTargets map[int]clickTarget, prefix string) {
		base := len(out)
		for idx, tgt := range subTargets {
			targets[base+idx] = tgt
		}
		if prefix == "" {
			out = append(out, lines...)
			return
		}
		for _, line := range lines {
			out = append(out, prefix+line)
		}
	}

	i := 0
	// Render any leading entries before the first user message flat.
	firstUser := 0
	for firstUser < len(entries) && entries[firstUser].kind != entryUser {
		firstUser++
	}
	if firstUser > 0 {
		lines, sub := renderSegmentWithTargets(entries, 0, firstUser, width, showThoughts)
		appendMapped(lines, sub, "")
		i = firstUser
	}

	for i < len(entries) {
		userIdx := i
		turnEnd := userIdx + 1
		for turnEnd < len(entries) && entries[turnEnd].kind != entryUser {
			turnEnd++
		}
		// Render user message.
		out = append(out, entries[userIdx].render(width, showThoughts)...)

		if finalAssistant, ok := turnRollupRange(entries, userIdx, turnEnd, width, showThoughts); ok {
			key := turnKeyForEntry(entries, userIdx)
			expanded := expandedTurns != nil && expandedTurns[key]
			summary, durMS, failed := summarizeTurnProcess(entries, userIdx+1, finalAssistant)
			headerLine := len(out)
			out = append(out, renderTurnSummaryHeader(summary, durMS, failed, expanded, width))
			targets[headerLine] = clickTarget{
				kind:    clickTurn,
				turnKey: key,
				start:   userIdx + 1,
				end:     finalAssistant,
			}
			if expanded {
				innerW := max(8, width-3)
				procLines, procTargets := renderSegmentWithTargets(entries, userIdx+1, finalAssistant, innerW, showThoughts)
				appendMapped(procLines, procTargets, "  "+borderStyle.Render("│"))
			}
			tailLines, tailTargets := renderSegmentWithTargets(entries, finalAssistant, turnEnd, width, showThoughts)
			if len(tailLines) > 0 && strings.TrimSpace(tailLines[0]) != "" {
				out = append(out, "")
			}
			appendMapped(tailLines, tailTargets, "")
		} else {
			bodyLines, bodyTargets := renderSegmentWithTargets(entries, userIdx+1, turnEnd, width, showThoughts)
			appendMapped(bodyLines, bodyTargets, "")
		}
		i = turnEnd
	}
	return out, targets
}

func toolEntryIcon(e *entry) (string, lipgloss.Style) {
	switch {
	case e.running:
		return "◌", brandStyle
	case e.isError:
		return "✗", errorStyle
	default:
		return "✓", successStyle
	}
}

func counted(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func groupDurationMS(group []*entry) int64 {
	var minStart, maxEnd time.Time
	allStamped := false
	hasVisible := false
	for _, e := range group {
		if toolCategoryOf(e.title) == toolSilentMeta {
			continue
		}
		if !hasVisible {
			hasVisible = true
			allStamped = true
		}
		if e.startedAt.IsZero() || e.finishedAt.IsZero() || e.finishedAt.Before(e.startedAt) {
			allStamped = false
			break
		}
		if minStart.IsZero() || e.startedAt.Before(minStart) {
			minStart = e.startedAt
		}
		if e.finishedAt.After(maxEnd) {
			maxEnd = e.finishedAt
		}
	}
	if hasVisible && allStamped && !minStart.IsZero() {
		if ms := maxEnd.Sub(minStart).Milliseconds(); ms > 0 {
			return ms
		}
	}
	// Fallback when wall-clock timestamps are unavailable (e.g. history replay):
	// take max within each parallel batch, summed across distinct batches.
	var total int64
	batchMax := map[string]int64{}
	var batchOrder []string
	for _, e := range group {
		if toolCategoryOf(e.title) == toolSilentMeta {
			continue
		}
		if e.batchID == "" {
			total += e.durationMS
			continue
		}
		if prev, ok := batchMax[e.batchID]; !ok {
			batchMax[e.batchID] = e.durationMS
			batchOrder = append(batchOrder, e.batchID)
		} else if e.durationMS > prev {
			batchMax[e.batchID] = e.durationMS
		}
	}
	for _, id := range batchOrder {
		total += batchMax[id]
	}
	return total
}

func shortenWebURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return truncateCells(oneLine(s), 44)
	}
	host := u.Host
	p := strings.Trim(u.Path, "/")
	if p == "" {
		return host
	}
	parts := strings.Split(p, "/")
	tail := parts[len(parts)-1]
	if len(parts) > 1 {
		tail = "…/" + tail
	}
	return truncateCells(host+"/"+tail, 44)
}

func mcpServerAndTool(name string) (server, tool string) {
	n := strings.TrimSpace(name)
	if rest, ok := strings.CutPrefix(n, "mcp__"); ok {
		if s, t, found := strings.Cut(rest, "__"); found && s != "" {
			return s, t
		}
		return "MCP", rest
	}
	if rest, ok := strings.CutPrefix(n, "mcp_"); ok {
		return "MCP", rest
	}
	return "MCP", n
}

func formatPreviews(previews []string, total int) string {
	if len(previews) == 0 {
		return ""
	}
	joined := strings.Join(previews, ", ")
	if extra := total - len(previews); extra > 0 {
		joined += fmt.Sprintf(" +%d", extra)
	}
	return "(" + joined + ")"
}

func firstNonEmptyLine(s string) string {
	for line := range strings.SplitSeq(sanitizeOutput(s), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return oneLine(line)
		}
	}
	return ""
}

func runningCommandHeartbeat(group []*entry) string {
	var slowest time.Duration
	var lines int
	for _, e := range group {
		if !e.running || e.startedAt.IsZero() {
			continue
		}
		d := time.Since(e.startedAt)
		if d > slowest {
			slowest = d
			if strings.TrimSpace(e.text) != "" {
				lines = strings.Count(strings.TrimRight(e.text, "\n"), "\n") + 1
			}
		}
	}
	if slowest < 2*time.Second {
		return ""
	}
	dur := formatDuration(slowest)
	if lines > 0 {
		return fmt.Sprintf(" (%s · %s)", dur, counted(lines, "line", "lines"))
	}
	return fmt.Sprintf(" (%s)", dur)
}

func toolGroupSummaryStyled(group []*entry, cat toolCategory, running, expanded bool) string {
	labelStyle := toolStyle
	if expanded {
		labelStyle = brandStyle
	}
	visible := make([]*entry, 0, len(group))
	for _, e := range group {
		if toolCategoryOf(e.title) != toolSilentMeta {
			visible = append(visible, e)
		}
	}
	if running {
		doneCount := 0
		var activePreviews []string
		addActive := func(s string) {
			s = truncateCells(oneLine(s), 40)
			if s == "" || len(activePreviews) >= 2 || slices.Contains(activePreviews, s) {
				return
			}
			activePreviews = append(activePreviews, s)
		}
		for _, e := range visible {
			if !e.running {
				doneCount++
				continue
			}
			detail := oneLine(e.detail)
			if cat == toolWeb && strings.EqualFold(e.title, "web_fetch") {
				detail = shortenWebURL(detail)
			}
			addActive(detail)
		}
		total := len(visible)
		label := "Running tool…"
		switch cat {
		case toolExplore:
			if total >= 2 {
				label = fmt.Sprintf("Exploring %s", counted(total, "item", "items"))
			} else {
				label = "Exploring…"
			}
		case toolCommand:
			if total >= 2 {
				label = fmt.Sprintf("Running %s", counted(total, "command", "commands"))
			} else {
				label = "Running command…"
			}
		case toolEdit:
			if total >= 2 {
				label = fmt.Sprintf("Editing %s", counted(total, "file", "files"))
			} else {
				label = "Editing files…"
			}
		case toolWeb:
			fetches, searches, browsers := 0, 0, 0
			for _, e := range visible {
				switch strings.ToLower(strings.TrimSpace(e.title)) {
				case "web_fetch":
					fetches++
				case "web_search":
					searches++
				case "browser":
					browsers++
				}
			}
			switch {
			case fetches > 0 && searches == 0 && browsers == 0:
				if fetches >= 2 {
					label = fmt.Sprintf("Fetching %s", counted(fetches, "page", "pages"))
				} else {
					label = "Fetching page…"
				}
			case searches > 0 && fetches == 0 && browsers == 0:
				if searches >= 2 {
					label = fmt.Sprintf("Searching web (%d queries)", searches)
				} else {
					label = "Searching web…"
				}
			default:
				label = "Browsing web…"
			}
		case toolGit:
			label = "Checking git…"
		case toolMcp:
			srv, _ := mcpServerAndTool(visible[0].title)
			label = "Querying " + srv + "…"
		}
		if total >= 2 && doneCount > 0 {
			label += fmt.Sprintf(" (%d/%d done)", doneCount, total)
		} else if total >= 2 && !strings.HasSuffix(label, "…") {
			label += "…"
		}
		row := brandStyle.Render("◌") + " " + toolStyle.Render(label)
		if len(activePreviews) > 0 {
			remaining := max(0, (total-doneCount)-len(activePreviews))
			previewText := strings.Join(activePreviews, ", ")
			if remaining > 0 {
				previewText += fmt.Sprintf(" +%d", remaining)
			}
			row += mutedStyle.Render(" (" + previewText + ")")
		}
		if cat == toolCommand {
			if hb := runningCommandHeartbeat(visible); hb != "" {
				row += dimStyle.Render(hb)
			}
		}
		return row
	}

	failedCount := 0
	files := map[string]struct{}{}
	unknownFiles := 0
	searches, listings, commands := 0, 0, 0
	fetches, webSearches, browserActions := 0, 0, 0
	var gitActions []string
	var mcpServers []string
	mcpCalls := 0
	var previews []string
	totalTargets := 0
	addPreview := func(s string) {
		s = truncateCells(oneLine(s), 44)
		if s == "" || len(previews) >= 2 || slices.Contains(previews, s) {
			return
		}
		previews = append(previews, s)
	}
	for _, e := range visible {
		if e.isError {
			failedCount++
		}
		name := strings.ToLower(strings.TrimSpace(e.title))
		detail := oneLine(e.detail)
		switch cat {
		case toolExplore, toolEdit:
			switch name {
			case "grep":
				searches++
				totalTargets++
				addPreview(detail)
			case "glob", "find", "list_dir", "list_directory", "ls":
				listings++
				totalTargets++
				addPreview(detail)
			default:
				if len(e.patchFiles) > 0 {
					for _, pf := range e.patchFiles {
						if _, ok := files[pf]; !ok {
							files[pf] = struct{}{}
							totalTargets++
							addPreview(filepath.Base(filepath.FromSlash(pf)))
						}
					}
				} else if detail == "" {
					unknownFiles++
					totalTargets++
				} else if _, ok := files[detail]; !ok {
					files[detail] = struct{}{}
					totalTargets++
					path := detail
					if before, _, found := strings.Cut(path, " → "); found {
						path = before
					}
					addPreview(filepath.Base(filepath.FromSlash(path)))
				}
			}
		case toolCommand:
			commands++
			totalTargets++
			addPreview(detail)
		case toolWeb:
			totalTargets++
			switch name {
			case "web_fetch":
				fetches++
				addPreview(shortenWebURL(detail))
			case "web_search":
				webSearches++
				if detail != "" && !strings.HasPrefix(detail, `"`) {
					addPreview(`"` + truncateCells(detail, 38) + `"`)
				} else {
					addPreview(detail)
				}
			case "browser":
				browserActions++
				addPreview(detail)
			}
		case toolGit:
			totalTargets++
			short := strings.TrimPrefix(name, "git_")
			if !slices.Contains(gitActions, short) {
				gitActions = append(gitActions, short)
			}
			addPreview(short)
		case toolMcp:
			mcpCalls++
			totalTargets++
			srv, shortTool := mcpServerAndTool(e.title)
			if !slices.Contains(mcpServers, srv) {
				mcpServers = append(mcpServers, srv)
			}
			addPreview(shortTool)
		}
	}

	var label string
	var parts []string
	switch cat {
	case toolCommand:
		label = "Ran"
		if commands > 0 {
			parts = append(parts, counted(commands, "command", "commands"))
		}
	case toolExplore, toolEdit:
		label = "Explored"
		if cat == toolEdit {
			label = "Edited"
		}
		fileCount := len(files) + unknownFiles
		if fileCount > 0 {
			parts = append(parts, counted(fileCount, "file", "files"))
		}
		if searches > 0 {
			parts = append(parts, counted(searches, "search", "searches"))
		}
		if listings > 0 {
			parts = append(parts, counted(listings, "listing", "listings"))
		}
	case toolWeb:
		switch {
		case fetches > 0 && webSearches == 0 && browserActions == 0:
			label = "Fetched"
			parts = append(parts, counted(fetches, "page", "pages"))
		case webSearches > 0 && fetches == 0 && browserActions == 0:
			label = "Searched web"
			if webSearches > 1 {
				parts = append(parts, counted(webSearches, "time", "times"))
			}
		case browserActions > 0 && fetches == 0 && webSearches == 0:
			label = "Browsed"
			parts = append(parts, counted(browserActions, "action", "actions"))
		default:
			label = "Browsed web"
			if webSearches > 0 {
				parts = append(parts, counted(webSearches, "search", "searches"))
			}
			if fetches > 0 {
				parts = append(parts, counted(fetches, "page", "pages"))
			}
			if browserActions > 0 {
				parts = append(parts, counted(browserActions, "action", "actions"))
			}
		}
	case toolGit:
		label = "Checked git"
	case toolMcp:
		label = "Queried " + strings.Join(mcpServers, ", ")
		if mcpCalls > 1 {
			parts = append(parts, counted(mcpCalls, "time", "times"))
		}
	}

	glyph, glyphStyle := "✓", successStyle
	if failedCount > 0 {
		glyph, glyphStyle = "✗", errorStyle
	}
	row := glyphStyle.Render(glyph) + " " + labelStyle.Render(label)
	if len(parts) > 0 {
		sep := " "
		if cat == toolWeb && label == "Browsed web" {
			sep = " · "
		}
		row += sep + textStyle.Render(strings.Join(parts, ", "))
	}
	if p := formatPreviews(previews, totalTargets); p != "" {
		row += " " + mutedStyle.Render(p)
	}
	if failedCount > 0 {
		row += dimStyle.Render(" · ") + errorStyle.Render(fmt.Sprintf("%d failed", failedCount))
	}
	if total := groupDurationMS(group); total > 0 {
		row += dimStyle.Render(" · " + formatDuration(time.Duration(total)*time.Millisecond))
	}
	return row
}

func renderAgentGroup(group []*entry, width int) []string {
	visible := make([]*entry, 0, len(group))
	for _, e := range group {
		if toolCategoryOf(e.title) != toolSilentMeta {
			visible = append(visible, e)
		}
	}
	if len(visible) == 0 {
		return nil
	}
	anyRunning, expandable, expanded := false, false, false
	doneCount, failedCount := 0, 0
	for _, e := range visible {
		if e.running {
			anyRunning = true
		} else {
			doneCount++
		}
		if e.isError {
			failedCount++
		}
		if canCollapse(e) {
			expandable = true
		}
		if e.expanded {
			expanded = true
		}
	}

	// Single subagent or single coordination call (wait_agent, merge_agent, ...).
	if len(visible) == 1 {
		e := visible[0]
		icon, iconStyle := toolEntryIcon(e)
		label := agentSingleLabel(e)
		labelStyle := toolStyle
		if expanded {
			labelStyle = brandStyle
		}
		row := "  " + iconStyle.Render(icon) + " " + labelStyle.Render(label)
		if e.detail != "" {
			row += mutedStyle.Render(" · " + truncateCells(oneLine(e.detail), 60))
		}
		if e.meta != "" {
			row += dimStyle.Render(" · " + e.meta)
		}
		if expandable {
			hint := "Ctrl+O to expand"
			if expanded {
				hint = "click / Ctrl+O to collapse"
			}
			row = appendHint(row, hint, width)
		} else {
			row = fitLine(row, width)
		}
		out := []string{row}
		if expanded {
			if strings.TrimSpace(e.text) != "" {
				out = append(out, outputLines(e.text, width, e.isError, 120)...)
			}
			return out
		}
		if e.running && strings.TrimSpace(e.text) != "" {
			if line := firstNonEmptyLine(e.text); line != "" {
				out = append(out, fitLine("    "+dimStyle.Render("⎿ ")+mutedStyle.Render(truncateCells(line, max(12, width-8))), width))
			}
		} else if e.isError && strings.TrimSpace(e.text) != "" {
			if line := firstNonEmptyLine(e.text); line != "" {
				out = append(out, fitLine("    "+dimStyle.Render("⎿ ")+errorStyle.Render(truncateCells(line, max(12, width-8))), width))
			}
		}
		return out
	}

	// Parallel / consecutive subagent spawns rendered as a compact tree.
	var header string
	headerStyle := toolStyle
	if expanded {
		headerStyle = brandStyle
	}
	if anyRunning {
		label := fmt.Sprintf("Running %s", counted(len(visible), "subagent", "subagents"))
		if doneCount > 0 {
			label += fmt.Sprintf(" (%d/%d done)", doneCount, len(visible))
		} else {
			label += "…"
		}
		header = "  " + brandStyle.Render("◌") + " " + headerStyle.Render(label)
	} else {
		glyph, glyphStyle := "✓", successStyle
		if failedCount > 0 {
			glyph, glyphStyle = "✗", errorStyle
		}
		label := fmt.Sprintf("%s finished", counted(len(visible), "subagent", "subagents"))
		header = "  " + glyphStyle.Render(glyph) + " " + headerStyle.Render(label)
		if failedCount > 0 {
			header += dimStyle.Render(" · ") + errorStyle.Render(fmt.Sprintf("%d failed", failedCount))
		}
		if total := groupDurationMS(group); total > 0 {
			header += dimStyle.Render(" · " + formatDuration(time.Duration(total)*time.Millisecond))
		}
	}
	if expandable {
		hint := "Ctrl+O to expand"
		if expanded {
			hint = "click / Ctrl+O to collapse"
		}
		header = appendHint(header, hint, width)
	} else {
		header = fitLine(header, width)
	}
	out := []string{header}
	if expanded {
		for _, e := range group {
			out = append(out, renderToolGroupItem(e, width)...)
		}
		return out
	}
	for i, e := range visible {
		isLast := i == len(visible)-1
		branch := "├─ "
		cont := "│  ⎿ "
		if isLast {
			branch = "└─ "
			cont = "   ⎿ "
		}
		icon, iconStyle := toolEntryIcon(e)
		name := oneLine(e.detail)
		if name == "" {
			name = oneLine(e.title)
		}
		line := "    " + dimStyle.Render(branch) + iconStyle.Render(icon) + " " + textStyle.Render(truncateCells(name, max(12, width-24)))
		if e.meta != "" {
			line += dimStyle.Render(" · " + e.meta)
		}
		if !e.running && !e.isError {
			line += dimStyle.Render(" · Done")
		}
		out = append(out, fitLine(line, width))
		if e.running {
			status := firstNonEmptyLine(e.text)
			if status == "" {
				status = "Running…"
			}
			out = append(out, fitLine("    "+dimStyle.Render(cont)+mutedStyle.Render(truncateCells(status, max(12, width-12))), width))
		} else if e.isError {
			errLine := firstNonEmptyLine(e.text)
			if errLine == "" {
				errLine = "Failed"
			}
			out = append(out, fitLine("    "+dimStyle.Render(cont)+errorStyle.Render(truncateCells(errLine, max(12, width-12))), width))
		}
	}
	return out
}

func agentSingleLabel(e *entry) string {
	n := strings.ToLower(strings.TrimSpace(e.title))
	switch n {
	case "spawn_agent", "task":
		if e.running {
			return "Subagent"
		}
		return "Spawned subagent"
	case "wait_agent":
		if e.running {
			return "Waiting for agent…"
		}
		return "Waited for agent"
	case "send_agent":
		return "Sent follow-up"
	case "cancel_agent":
		return "Cancelled agent"
	case "agent_changes":
		return "Inspected agent changes"
	case "merge_agent":
		return "Merged agent changes"
	case "list_agents":
		return "Listed agents"
	case "answer_agent":
		return "Answered agent"
	default:
		return oneLine(e.title)
	}
}

func standaloneToolTitle(e *entry) string {
	switch strings.ToLower(strings.TrimSpace(e.title)) {
	case "load_skill", "use_skill":
		return "Loaded skill"
	case "read_skill_resource":
		return "Read skill resource"
	case "git_commit":
		if e.running {
			return "Committing changes…"
		}
		return "Committed"
	case "memory":
		return "Memory"
	case "ask_question", "ask_user":
		return "Asked user"
	case "publish_artifact":
		return "Published artifact"
	default:
		return oneLine(e.title)
	}
}

func renderToolGroup(group []*entry, width int) []string {
	if len(group) == 0 {
		return nil
	}
	cat := toolCategoryOf(group[0].title)
	if cat == toolAgent {
		return renderAgentGroup(group, width)
	}
	anyRunning, expandable, expanded := false, false, false
	for _, e := range group {
		if e.running {
			anyRunning = true
		}
		if canCollapse(e) {
			expandable = true
		}
		if e.expanded {
			expanded = true
		}
	}
	row := "  " + toolGroupSummaryStyled(group, cat, anyRunning, expanded)
	if expandable {
		hint := "Ctrl+O to expand"
		if expanded {
			hint = "click / Ctrl+O to collapse"
		}
		row = appendHint(row, hint, width)
	} else {
		row = fitLine(row, width)
	}
	out := []string{row}
	if expanded {
		for _, e := range group {
			out = append(out, renderToolGroupItem(e, width)...)
		}
		return out
	}
	// Keep live output from a running tool visible under the summary.
	for _, e := range group {
		if e.running && strings.TrimSpace(e.text) != "" {
			out = append(out, tailBlockLines(e.text, width, 4, 4)...)
		}
	}
	// Surface failed items inline without tearing apart the collapsed group.
	for _, e := range group {
		if !e.running && e.isError {
			label := oneLine(e.title)
			if detail := oneLine(e.detail); detail != "" {
				if cat == toolWeb && strings.EqualFold(e.title, "web_fetch") {
					detail = shortenWebURL(detail)
				}
				label += " (" + truncateCells(detail, 32) + ")"
			}
			errMsg := firstNonEmptyLine(e.text)
			if errMsg == "" {
				errMsg = "failed"
			}
			line := "    " + dimStyle.Render("⎿ ") + errorStyle.Render("✗ "+label+": ") + errorStyle.Render(truncateCells(errMsg, max(12, width-lipgloss.Width(label)-12)))
			out = append(out, fitLine(line, width))
		}
	}
	return out
}

func renderToolGroupItem(e *entry, width int) []string {
	icon, iconStyle := toolEntryIcon(e)
	row := "    " + iconStyle.Render(icon) + " " + toolStyle.Render(oneLine(e.title))
	if e.detail != "" {
		row += mutedStyle.Render(" · " + oneLine(e.detail))
	}
	if e.meta != "" {
		row += dimStyle.Render(" (" + e.meta + ")")
	}
	out := []string{fitLine(row, width)}
	if strings.TrimSpace(e.text) != "" {
		out = append(out, outputLines(e.text, width, e.isError, 24)...)
	}
	return out
}

func renderToolEntry(e *entry, width int) []string {
	icon, iconStyle := toolEntryIcon(e)
	title := oneLine(e.title)
	if toolCategoryOf(e.title) == toolStandalone {
		title = standaloneToolTitle(e)
	}
	titleStyle := toolStyle
	if e.expanded {
		titleStyle = brandStyle
	}
	row := "  " + iconStyle.Render(icon) + " " + titleStyle.Render(title)
	if e.detail != "" {
		row += mutedStyle.Render(" · " + oneLine(e.detail))
	}
	if e.meta != "" {
		row += dimStyle.Render(" (" + e.meta + ")")
	}
	if e.running {
		out := []string{fitLine(row, width)}
		if strings.TrimSpace(e.text) != "" {
			out = append(out, tailBlockLines(e.text, width, 4, 5)...)
		}
		return out
	}
	expandable := strings.TrimSpace(e.text) != ""
	if e.expanded {
		row = appendHint(row, "Ctrl+O to collapse", width)
		out := []string{row}
		out = append(out, outputLines(e.text, width, e.isError, 120)...)
		return out
	}
	if expandable {
		row = appendHint(row, "Ctrl+O to expand", width)
	} else {
		row = fitLine(row, width)
	}
	out := []string{row}
	if e.isError && e.text != "" {
		lines := outputLines(e.text, width, true, 2)
		out = append(out, lines...)
		if total := len(outputLines(e.text, width, true, 0)); total > len(lines) {
			out = append(out, "    "+errorStyle.Render("│ ")+dimStyle.Render("… (Ctrl+O to expand)"))
		}
	}
	return out
}

func thoughtPreview(text string) string {
	clean := strings.TrimSpace(sanitizeOutput(text))
	if clean == "" {
		return ""
	}
	return truncateCells(oneLine(lastRunes(clean, 400)), 160)
}

func appendHint(row, hint string, width int) string {
	styledHint := dimStyle.Render(" (" + hint + ")")
	room := width - lipgloss.Width(styledHint)
	if room < 16 {
		return fitLine(row, width)
	}
	return truncateCells(row, room-1) + " " + styledHint
}

func isUnifiedDiffText(text string) bool {
	return strings.Contains(text, "\n@@ ") || strings.HasPrefix(text, "diff --git ") ||
		(strings.Contains(text, "--- ") && strings.Contains(text, "+++ "))
}

func styleDiffLine(line string, fallback lipgloss.Style) string {
	switch {
	case strings.HasPrefix(line, "diff --git "), strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
		return brandStyle.Render(line)
	case strings.HasPrefix(line, "@@ "):
		return infoStyle.Render(line)
	case strings.HasPrefix(line, "+"):
		return diffAddStyle.Render(line)
	case strings.HasPrefix(line, "-"):
		return diffDelStyle.Render(line)
	default:
		return fallback.Render(line)
	}
}

// blockLines renders multi-line block content (thoughts, tool output) behind a
// subtle vertical rule so it reads as a block rather than a stack of rows.
func blockLines(text string, width, indent int, style, bar lipgloss.Style, colorDiff bool, limit int) []string {
	clean := sanitizeOutput(text)
	pad := spaces(indent)
	contentWidth := max(8, width-indent-2)
	var all []string
	for _, raw := range strings.Split(clean, "\n") {
		all = append(all, wrapCells(raw, contentWidth)...)
	}
	for len(all) > 0 && strings.TrimSpace(all[len(all)-1]) == "" {
		all = all[:len(all)-1]
	}
	if len(all) == 0 {
		return nil
	}
	shown := all
	if limit > 0 && len(all) > limit {
		shown = all[:limit]
	}
	out := make([]string, 0, len(shown)+1)
	for _, line := range shown {
		styled := ""
		if line != "" {
			if colorDiff {
				styled = styleDiffLine(line, style)
			} else {
				styled = style.Render(line)
			}
		}
		out = append(out, pad+bar.Render("│ ")+styled)
	}
	if len(all) > len(shown) {
		out = append(out, pad+bar.Render("│ ")+dimStyle.Render(fmt.Sprintf("… (%d more lines)", len(all)-len(shown))))
	}
	return out
}

func tailBlockLines(text string, width, indent, limit int) []string {
	clean := sanitizeOutput(text)
	pad := spaces(indent)
	contentWidth := max(8, width-indent-2)
	var all []string
	for _, raw := range strings.Split(clean, "\n") {
		all = append(all, wrapCells(raw, contentWidth)...)
	}
	for len(all) > 0 && strings.TrimSpace(all[len(all)-1]) == "" {
		all = all[:len(all)-1]
	}
	if len(all) == 0 {
		return nil
	}
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	out := make([]string, 0, len(all))
	for _, line := range all {
		styled := ""
		if line != "" {
			styled = mutedStyle.Render(line)
		}
		out = append(out, pad+borderStyle.Render("│ ")+styled)
	}
	return out
}

func outputLines(text string, width int, isError bool, limit int) []string {
	clean := sanitizeOutput(text)
	colorDiff := !isError && isUnifiedDiffText(clean)
	style, bar := mutedStyle, borderStyle
	if isError {
		style, bar = errorStyle, errorStyle
	}
	return blockLines(clean, width, 4, style, bar, colorDiff, limit)
}

// ---------------------------------------------------------------------------
// Misc

func versionString() string {
	return version.Version
}

func usageReceipt(started time.Time, usage protocol.Usage) string {
	elapsed := time.Since(started)
	tokens := usage.InputTokens + usage.OutputTokens
	parts := []string{fmt.Sprintf("%.1fs", elapsed.Seconds())}
	if tokens > 0 {
		parts = append(parts, formatCompact(tokens)+" tok")
	}
	if usage.CostUSD > 0 {
		parts = append(parts, fmt.Sprintf("$%.4f", usage.CostUSD))
	}
	return strings.Join(parts, " · ")
}

func profileThinking(prof config.ProviderProfile) string {
	if prof.ReasoningEffort == "" || prof.ReasoningEffort == "off" {
		return ""
	}
	return prof.ReasoningEffort
}

func providerKind(rt *runtime.Runtime, provider string) config.ProviderType {
	if prof, ok := rt.Profile(provider); ok && prof.Provider != "" {
		return prof.Provider
	}
	return config.ProviderType(provider)
}
