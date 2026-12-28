package tui

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

type menuKind int

const (
	menuNone menuKind = iota
	menuSlash
	menuFile
)

type menuItem struct {
	label     string
	value     string
	desc      string
	directory bool
	fullPath  bool
}

var skippedDirs = map[string]bool{
	".git": true, "node_modules": true, ".venv": true, "venv": true,
	"vendor": true, "dist": true, "build": true, "target": true,
	"__pycache__": true, ".mypy_cache": true, ".pytest_cache": true,
}

// activeMention reports the @path token immediately before the cursor.
// Quoted mentions (@"path with spaces") are supported; a closing quote or any
// whitespace after an unquoted mention ends completion.
func (m *model) activeMention() (start int, partial string, ok bool) {
	lines := strings.Split(m.input.Value(), "\n")
	row := m.input.Line()
	if row < 0 || row >= len(lines) {
		return 0, "", false
	}
	line := []rune(lines[row])
	col := min(max(m.input.Column(), 0), len(line))
	prefix := line[:col]
	at := -1
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] != '@' {
			continue
		}
		if i == 0 || unicode.IsSpace(prefix[i-1]) {
			at = i
			break
		}
	}
	if at < 0 {
		return 0, "", false
	}
	rest := prefix[at+1:]
	if len(rest) > 0 && rest[0] == '"' {
		quoted := rest[1:]
		for _, r := range quoted {
			if r == '"' {
				return 0, "", false // mention is already closed
			}
		}
		return at, string(quoted), true
	}
	for _, r := range rest {
		if unicode.IsSpace(r) {
			return 0, "", false
		}
	}
	partial = string(rest)
	if strings.HasPrefix(partial, "/") || strings.HasPrefix(partial, "~") || strings.Contains(partial, ":") {
		return 0, "", false
	}
	return at, partial, true
}

// completeFile replaces the active @mention with the selected entry. Directories
// stay open for further completion; files finish with a space.
func (m *model) completeFile(item menuItem) {
	at, partial, ok := m.activeMention()
	if !ok {
		return
	}
	lines := strings.Split(m.input.Value(), "\n")
	row := m.input.Line()
	if row < 0 || row >= len(lines) {
		return
	}
	runes := []rune(lines[row])
	quoted := at+1 < len(runes) && runes[at+1] == '"'
	normPartial := strings.ReplaceAll(partial, "\\", "/")
	dirPart, base := "", normPartial
	if idx := strings.LastIndex(normPartial, "/"); idx >= 0 {
		dirPart, base = normPartial[:idx+1], normPartial[idx+1:]
	}
	fullVal := item.value
	if !item.fullPath {
		fullVal = dirPart + item.value
	}
	hasSpace := strings.ContainsAny(fullVal, " \t")

	// Replace the entire partial when completing a recursive fullPath match,
	// normalizing Windows backslashes, or adding an opening quote around a
	// space-containing path inside a subdirectory.
	replaceAll := item.fullPath || strings.Contains(partial, "\\") || (!quoted && hasSpace && dirPart != "")
	backspaces := utf8.RuneCountInString(base)
	insert := item.value
	if replaceAll {
		backspaces = utf8.RuneCountInString(partial)
		insert = fullVal
	}
	for range backspaces {
		m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	switch {
	case item.directory:
		if quoted {
			insert += "/"
		} else if hasSpace {
			insert = "\"" + insert + "/"
		} else {
			insert += "/"
		}
	default:
		switch {
		case quoted:
			insert += "\" "
		case hasSpace:
			insert = "\"" + insert + "\" "
		default:
			insert += " "
		}
	}
	m.input.InsertString(insert)
	m.autoIndex = 0
	m.updateAutocomplete()
	m.layout()
}

// completeFiles lists matching entries for the current directory of partial.
// Only paths inside the workspace are readable.
func completeFiles(root, partial string) []menuItem {
	if root == "" {
		return nil
	}
	partial = strings.ReplaceAll(partial, "\\", "/")
	if strings.HasPrefix(partial, "/") || strings.HasPrefix(partial, "~") || strings.Contains(partial, ":") {
		return nil
	}
	dirPart, base := "", partial
	if idx := strings.LastIndex(partial, "/"); idx >= 0 {
		dirPart, base = partial[:idx+1], partial[idx+1:]
	}
	for _, segment := range strings.Split(strings.Trim(dirPart, "/"), "/") {
		if segment == ".." {
			return nil
		}
	}
	dir := filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(dirPart, "/")))
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	showHidden := strings.HasPrefix(base, ".")
	type match struct {
		item  menuItem
		score int
	}
	var matches []match
	needle := strings.ToLower(base)
	for _, entry := range entries {
		name := entry.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		isDir := entry.IsDir()
		if isDir && skippedDirs[name] {
			continue
		}
		lower := strings.ToLower(name)
		score := -1
		switch {
		case needle == "", strings.HasPrefix(lower, needle):
			score = 0
		case strings.Contains(lower, needle):
			score = 1
		}
		if score < 0 {
			continue
		}
		label := name
		desc := "file"
		if isDir {
			label += "/"
			desc = "directory"
		}
		matches = append(matches, match{
			item:  menuItem{label: label, value: name, desc: desc, directory: isDir},
			score: score,
		})
	}

	// For a non-empty root query without a slash, also search subdirectories
	// recursively so users can type `@main` and find `src/main.go`.
	if dirPart == "" && needle != "" && len(matches) < 12 {
		seen := make(map[string]bool, len(matches))
		for _, m := range matches {
			seen[m.item.value] = true
		}
		visited := 0
		if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return filepath.SkipDir
			}
			relPath, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return filepath.SkipDir
			}
			if relPath == "." {
				return nil
			}
			slash := filepath.ToSlash(relPath)
			depth := strings.Count(slash, "/")
			name := d.Name()
			if !showHidden && strings.HasPrefix(name, ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if skippedDirs[name] || depth >= 4 {
					return filepath.SkipDir
				}
				return nil
			}
			visited++
			if visited > 1000 {
				return fs.SkipAll
			}
			if depth == 0 || seen[slash] {
				return nil
			}
			lowerName := strings.ToLower(name)
			lowerPath := strings.ToLower(slash)
			score := -1
			switch {
			case strings.HasPrefix(lowerName, needle):
				score = 2
			case strings.Contains(lowerName, needle):
				score = 3
			case strings.Contains(lowerPath, needle):
				score = 4
			}
			if score < 0 {
				return nil
			}
			seen[slash] = true
			matches = append(matches, match{
				item:  menuItem{label: slash, value: slash, desc: "file", fullPath: true},
				score: score,
			})
			return nil
		}); err != nil && len(matches) == 0 {
			return nil
		}
	}

	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score < matches[j].score
		}
		if matches[i].item.directory != matches[j].item.directory {
			return matches[i].item.directory
		}
		return strings.ToLower(matches[i].item.label) < strings.ToLower(matches[j].item.label)
	})
	if len(matches) > 12 {
		matches = matches[:12]
	}
	items := make([]menuItem, 0, len(matches))
	for _, m := range matches {
		items = append(items, m.item)
	}
	return items
}
