package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/zhimoe/mote/internal/clipboard"
	"github.com/zhimoe/mote/internal/protocol"
)

var imageChipRe = regexp.MustCompile(`\[Image #([1-9]\d*)\]`)

func formatImageChip(id int) string {
	return fmt.Sprintf("[Image #%d]", id)
}

func formatImageBadges(count int) string {
	if count <= 0 {
		return ""
	}
	parts := make([]string, count)
	for i := range count {
		parts[i] = formatImageChip(i + 1)
	}
	return strings.Join(parts, " ")
}

// isSlashCommandInput reports whether line is a single-line slash command rather
// than a filesystem path (e.g. /var/folders/.../rex-clipboard-*.png).
func isSlashCommandInput(line string) bool {
	if line == "" || strings.Contains(line, "\n") || !strings.HasPrefix(line, "/") {
		return false
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	cmd := fields[0]
	if len(cmd) < 2 {
		return false
	}
	rest := cmd[1:]
	if strings.ContainsAny(rest, `/\`) {
		return false
	}
	return rest != "." && rest != ".."
}

func (m *model) resetDraftImages() {
	m.draftImages = nil
	m.draftImageIDs = nil
	m.nextImageID = 0
}

func (m *model) setDraftImages(imgs []protocol.ImageAttachment) {
	m.draftImages = slices.Clone(imgs)
	m.draftImageIDs = make([]int, len(imgs))
	for i := range imgs {
		m.draftImageIDs[i] = i + 1
	}
	m.nextImageID = len(imgs)
}

func (m *model) attachDraftImage(img protocol.ImageAttachment, insertChip bool) (string, int) {
	m.nextImageID++
	id := m.nextImageID
	m.draftImages = append(m.draftImages, img)
	m.draftImageIDs = append(m.draftImageIDs, id)
	chip := formatImageChip(id)
	if insertChip {
		m.insertImageChip(chip)
	}
	return chip, max(1, len(img.Data)*3/4/1024)
}

func (m *model) insertImageChip(chip string) {
	val := m.input.Value()
	if val != "" && !strings.HasSuffix(val, " ") && !strings.HasSuffix(val, "\n") {
		m.input.InsertString(" ")
	}
	m.input.InsertString(chip + " ")
	m.historyIdx = len(m.history)
	m.updateAutocomplete()
}

func (m *model) removeDraftImageByID(id int) bool {
	idx := slices.Index(m.draftImageIDs, id)
	if idx < 0 {
		return false
	}
	m.draftImages = slices.Delete(m.draftImages, idx, idx+1)
	m.draftImageIDs = slices.Delete(m.draftImageIDs, idx, idx+1)
	if len(m.draftImages) == 0 {
		m.nextImageID = 0
	}
	return true
}

// syncDraftImagesWithText prunes draft images whose [Image #N] chip was manually
// deleted from the input buffer, while preserving attachments that were added
// without inline chips (e.g. empty prompt or queue restore).
func (m *model) syncDraftImagesWithText(text string) []protocol.ImageAttachment {
	if len(m.draftImages) == 0 {
		return nil
	}
	if len(m.draftImageIDs) != len(m.draftImages) {
		return slices.Clone(m.draftImages)
	}
	if strings.TrimSpace(text) == "" {
		return slices.Clone(m.draftImages)
	}
	present := map[int]bool{}
	for _, match := range imageChipRe.FindAllStringSubmatch(text, -1) {
		if id, err := strconv.Atoi(match[1]); err == nil {
			present[id] = true
		}
	}
	if len(present) == 0 {
		// If the user explicitly deleted all inline chips (non-empty text without any
		// chip), only keep images if none were chip-tracked; otherwise keep matching.
		return slices.Clone(m.draftImages)
	}
	out := make([]protocol.ImageAttachment, 0, len(m.draftImages))
	for i, img := range m.draftImages {
		if present[m.draftImageIDs[i]] {
			out = append(out, img)
		}
	}
	return out
}

func (m *model) deleteImageChipAtCursor(key string) bool {
	if len(m.draftImages) == 0 {
		return false
	}
	lines := strings.Split(m.input.Value(), "\n")
	row := m.input.Line()
	if row < 0 || row >= len(lines) {
		return false
	}
	runes := []rune(lines[row])
	col := min(max(m.input.Column(), 0), len(runes))

	switch key {
	case "backspace":
		prefix := string(runes[:col])
		trailingSpace := 0
		if strings.HasSuffix(prefix, " ") {
			trimmed := strings.TrimSuffix(prefix, " ")
			if loc := imageChipRe.FindStringSubmatchIndex(trimmed); loc != nil && loc[1] == len(trimmed) {
				prefix = trimmed
				trailingSpace = 1
			}
		}
		matches := imageChipRe.FindAllStringSubmatchIndex(prefix, -1)
		if len(matches) == 0 {
			return false
		}
		last := matches[len(matches)-1]
		if last[1] != len(prefix) {
			return false
		}
		id, err := strconv.Atoi(prefix[last[2]:last[3]])
		if err != nil {
			return false
		}
		chipRunes := len([]rune(prefix[last[0]:last[1]])) + trailingSpace
		for range chipRunes {
			m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
		}
		m.removeDraftImageByID(id)
		m.layout()
		m.updateAutocomplete()
		return true

	case "delete":
		suffix := string(runes[col:])
		loc := imageChipRe.FindStringSubmatchIndex(suffix)
		if loc == nil || loc[0] != 0 {
			return false
		}
		id, err := strconv.Atoi(suffix[loc[2]:loc[3]])
		if err != nil {
			return false
		}
		chipRunes := len([]rune(suffix[loc[0]:loc[1]]))
		if loc[1] < len(suffix) && suffix[loc[1]] == ' ' {
			chipRunes++
		}
		for range chipRunes {
			m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyDelete})
		}
		m.removeDraftImageByID(id)
		m.layout()
		m.updateAutocomplete()
		return true
	}
	return false
}

func (m *model) pasteImage() tea.Cmd {
	if m.clipboardReading {
		return nil
	}
	m.clipboardReading = true
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 8*time.Second)
		defer cancel()
		img, err := clipboard.Read(ctx)
		if err != nil {
			return clipboardImageMsg{err: err}
		}
		return clipboardImageMsg{img: protocol.ImageAttachment{
			MIMEType: img.MIMEType,
			Data:     base64.StdEncoding.EncodeToString(img.Data),
			Path:     img.Name,
		}}
	}
}

func (m *model) cmdPaste(arg string) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "clear", "off":
		m.resetDraftImages()
		cleaned := strings.TrimSpace(imageChipRe.ReplaceAllString(m.input.Value(), ""))
		m.input.SetValue(cleaned)
		m.layout()
		m.refreshViewport(false)
		m.nextCmd = m.showToast("Cleared attached images", false)
	default:
		m.nextCmd = m.pasteImage()
	}
}

func (m *model) handlePastedText(raw string) (bool, tea.Cmd) {
	normalized := normalizePastedText(raw)
	if normalized == "" {
		if goruntime.GOOS == "darwin" {
			return true, m.pasteImage()
		}
		return false, nil
	}
	rewritten, attached, warnings := m.extractPastedImages(normalized)
	if len(attached) == 0 && len(warnings) == 0 {
		return false, nil
	}
	if rewritten != "" {
		m.input.InsertString(rewritten)
	}
	m.historyIdx = len(m.history)
	m.updateAutocomplete()
	m.layout()
	m.refreshViewport(false)
	if len(attached) > 0 {
		if len(attached) == 1 {
			return true, m.showToast(fmt.Sprintf("Attached %s (%s) · /paste clear removes it", attached[0].chip, attached[0].name), false)
		}
		return true, m.showToast(fmt.Sprintf("Attached %d images · /paste clear removes them", len(attached)), false)
	}
	return true, m.showToast("Image paste: "+warnings[0], true)
}

type attachedPasteInfo struct {
	chip string
	name string
}

func (m *model) extractPastedImages(text string) (string, []attachedPasteInfo, []string) {
	trimmed := strings.TrimSpace(text)
	// Fast path: single pasted image path (may include unescaped spaces or file:// URI).
	if candidate, ok := normalizeLocalImageCandidate(trimmed); ok {
		if img, err := readLocalImageFile(candidate); err == nil {
			chip, _ := m.attachDraftImage(img, false)
			prefix := ""
			if cur := m.input.Value(); cur != "" && !strings.HasSuffix(cur, " ") && !strings.HasSuffix(cur, "\n") {
				prefix = " "
			}
			return prefix + chip + " ", []attachedPasteInfo{{chip: chip, name: img.Path}}, nil
		} else if errors.Is(err, errImageFileRejected) {
			return "", nil, []string{err.Error()}
		}
	}

	// Token-aware path extraction: handles multiple paths (newline or space-separated,
	// shell-escaped spaces, quoted paths) as well as mixed text + image path pastes.
	tokens := tokenizePasteSegments(text)
	var out strings.Builder
	var attached []attachedPasteInfo
	var warnings []string

	for _, tok := range tokens {
		if tok.isWhitespace {
			out.WriteString(tok.raw)
			continue
		}
		candidate, ok := normalizeLocalImageCandidate(tok.raw)
		if !ok {
			out.WriteString(tok.raw)
			continue
		}
		img, err := readLocalImageFile(candidate)
		if err != nil {
			if errors.Is(err, errImageFileRejected) {
				warnings = append(warnings, err.Error())
				continue
			}
			out.WriteString(tok.raw)
			continue
		}
		chip, _ := m.attachDraftImage(img, false)
		attached = append(attached, attachedPasteInfo{chip: chip, name: img.Path})
		out.WriteString(chip)
	}
	if len(attached) == 0 && len(warnings) == 0 {
		return "", nil, nil
	}
	result := out.String()
	if len(attached) > 0 && !strings.HasSuffix(result, " ") && !strings.HasSuffix(result, "\n") {
		result += " "
	}
	return result, attached, warnings
}

type pasteToken struct {
	raw          string
	isWhitespace bool
}

func tokenizePasteSegments(s string) []pasteToken {
	var tokens []pasteToken
	i := 0
	for i < len(s) {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' {
			start := i
			for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n') {
				i++
			}
			tokens = append(tokens, pasteToken{raw: s[start:i], isWhitespace: true})
			continue
		}
		start := i
		quote := byte(0)
		for i < len(s) {
			ch := s[i]
			if quote != 0 {
				if ch == quote {
					quote = 0
				} else if ch == '\\' && quote == '"' && i+1 < len(s) {
					i++
				}
				i++
				continue
			}
			if ch == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if ch == '\'' || ch == '"' {
				quote = ch
				i++
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\n' {
				break
			}
			i++
		}
		tokens = append(tokens, pasteToken{raw: s[start:i]})
	}
	return tokens
}

func normalizeLocalImageCandidate(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsRune(s, 0) {
		return "", false
	}
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		s = s[1 : len(s)-1]
	} else {
		s = unescapeShellPath(s)
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		if u, err := url.Parse(s); err == nil && u.Scheme == "file" {
			if unescaped, err := url.PathUnescape(u.Path); err == nil {
				s = unescaped
			}
		}
	}
	if !isAbsoluteImagePath(s) {
		return "", false
	}
	if detectImageMIMEByExt(s) == "" {
		return "", false
	}
	return s, true
}

func unescapeShellPath(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == ' ' || next == '(' || next == ')' || next == '\'' || next == '"' || next == '\\' || next == '&' || next == ';' {
				b.WriteByte(next)
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isAbsoluteImagePath(path string) bool {
	if strings.HasPrefix(path, "/") {
		return true
	}
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	if len(path) >= 3 && ((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) && path[1] == ':' && (path[2] == '/' || path[2] == '\\') {
		return true
	}
	return false
}

func detectImageMIMEByExt(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}

var errImageFileRejected = errors.New("image file rejected")

func isProtectedImagePath(path string) bool {
	clean := filepath.ToSlash(filepath.Clean(path))
	lower := strings.ToLower(clean)
	for _, seg := range []string{"/.ssh/", "/.aws/", "/.gnupg/", "/.config/mote/credentials.json"} {
		if strings.Contains(lower, seg) {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	return strings.HasPrefix(base, ".env")
}

func readLocalImageFile(path string) (protocol.ImageAttachment, error) {
	mime := detectImageMIMEByExt(path)
	if mime == "" {
		return protocol.ImageAttachment{}, os.ErrNotExist
	}
	if isProtectedImagePath(path) {
		return protocol.ImageAttachment{}, fmt.Errorf("%w: protected path %s", errImageFileRejected, filepath.Base(path))
	}
	info, err := os.Stat(path)
	if err != nil {
		return protocol.ImageAttachment{}, err
	}
	if info.IsDir() {
		return protocol.ImageAttachment{}, os.ErrNotExist
	}
	if info.Size() <= 0 || info.Size() > clipboard.MaxImageBytes {
		return protocol.ImageAttachment{}, fmt.Errorf("%w: %s exceeds %d MiB limit", errImageFileRejected, filepath.Base(path), clipboard.MaxImageBytes/(1<<20))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return protocol.ImageAttachment{}, err
	}
	if !validateImageMagic(mime, data) {
		return protocol.ImageAttachment{}, fmt.Errorf("%w: invalid %s header in %s", errImageFileRejected, mime, filepath.Base(path))
	}
	return protocol.ImageAttachment{
		MIMEType: mime,
		Data:     base64.StdEncoding.EncodeToString(data),
		Path:     filepath.Base(path),
	}, nil
}

func validateImageMagic(mime string, data []byte) bool {
	switch mime {
	case "image/png":
		return bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	case "image/jpeg":
		return bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff})
	case "image/gif":
		return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
	case "image/webp":
		return len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && string(data[8:12]) == "WEBP"
	default:
		return false
	}
}

func (m *model) imageLine(width int) string {
	n := len(m.draftImages)
	if n == 0 {
		return ""
	}
	idOf := func(i int) int {
		if i < len(m.draftImageIDs) {
			return m.draftImageIDs[i]
		}
		return i + 1
	}
	var label string
	if n == 1 {
		chip := formatImageChip(idOf(0))
		label = "1 image attached"
		if name := strings.TrimSpace(m.draftImages[0].Path); name != "" {
			label += " · " + name
		}
		label += " · /paste clear"
		return fitLine("  "+brandStyle.Render(chip+" ")+mutedStyle.Render(truncateCells(label, max(10, width-len(chip)-4))), width)
	}
	chips := make([]string, 0, min(n, 3))
	for i := range min(n, 3) {
		chips = append(chips, formatImageChip(idOf(i)))
	}
	tag := strings.Join(chips, " ")
	if n > 3 {
		tag += fmt.Sprintf(" +%d", n-3)
	}
	label = fmt.Sprintf("%d images attached · /paste clear", n)
	return fitLine("  "+brandStyle.Render(tag+" ")+mutedStyle.Render(truncateCells(label, max(10, width-len(tag)-4))), width)
}
