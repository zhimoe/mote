// Package memory manages lightweight, importance-ranked personal and
// project-scoped memories persisted under ~/.config/mote/ and injected into
// Mote's dynamic system prompt.
package memory

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/gofrs/flock"

	"github.com/zhimoe/mote/internal/config"
)

const (
	ImportanceLow    = 1
	ImportanceMedium = 2
	ImportanceHigh   = 3

	ScopeUser    = "user"
	ScopeProject = "project"
	ScopeAll     = "all"

	maxEntryRunes = 500
)

// Entry is one durable memory entry (schema shared with MoteBench's memories.json).
type Entry struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	Category   string `json:"category,omitempty"`  // url | preference | workflow | fact
	Importance int    `json:"importance,omitzero"` // 1=low, 2=medium, 3=high
	Enabled    bool   `json:"enabled"`
	Source     string `json:"source,omitempty"` // user | agent
	CreatedAt  int64  `json:"createdAt,omitempty"`
	UpdatedAt  int64  `json:"updatedAt,omitempty"`
}

var (
	fileMu sync.Mutex

	urlPattern    = regexp.MustCompile(`https?://[^\s<>"'()）\]】]+`)
	secretPattern = regexp.MustCompile(`(?i)(?:sk-[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{20,}|bearer\s+[a-z0-9._-]{16,}|(?:password|passwd|pwd|api[_-]?key|secret|token|cookie|otp)\s*[:=]\s*\S+|(?:密码|口令|验证码|秘钥|密钥)\s*[：:=]\s*\S+)`)
)

// Path returns ~/.config/mote/memories.json (honoring MOTE_CONFIG_DIR).
func Path() string {
	return filepath.Join(config.ConfigDir(), "memories.json")
}

// ResolveProjectRoot normalizes a workspace path to its canonical project root,
// resolving symlinks and mapping linked Git worktrees back to their main
// repository root so branch and subagent worktrees share one project memory store.
func ResolveProjectRoot(workspace string) string {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return ""
	}
	abs, err := filepath.Abs(ws)
	if err != nil {
		abs = filepath.Clean(ws)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	abs = filepath.Clean(abs)

	for dir := abs; ; {
		gitPath := filepath.Join(dir, ".git")
		if info, err := os.Stat(gitPath); err == nil {
			if info.IsDir() {
				return dir
			}
			if mainRoot := resolveGitWorktreeMainRoot(dir, gitPath); mainRoot != "" {
				return mainRoot
			}
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return abs
}

func resolveGitWorktreeMainRoot(worktreeDir, dotGitFile string) string {
	info, err := os.Stat(dotGitFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return ""
	}
	raw, err := os.ReadFile(dotGitFile)
	if err != nil {
		return ""
	}
	var gitDir string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:"); ok {
			gitDir = strings.TrimSpace(rest)
			break
		}
	}
	if gitDir == "" {
		return ""
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeDir, gitDir)
	}
	gitDir = filepath.Clean(gitDir)
	if resolved, err := filepath.EvalSymlinks(gitDir); err == nil {
		gitDir = resolved
	}

	if rawCommon, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		if relCommon := strings.TrimSpace(string(rawCommon)); relCommon != "" {
			commonDir := relCommon
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(gitDir, commonDir)
			}
			commonDir = filepath.Clean(commonDir)
			if resolved, err := filepath.EvalSymlinks(commonDir); err == nil {
				commonDir = resolved
			}
			if filepath.Base(commonDir) == ".git" {
				return filepath.Clean(filepath.Dir(commonDir))
			}
		}
	}

	worktreesDir := filepath.Dir(gitDir)
	dotGitDir := filepath.Dir(worktreesDir)
	if filepath.Base(worktreesDir) == "worktrees" && filepath.Base(dotGitDir) == ".git" {
		return filepath.Clean(filepath.Dir(dotGitDir))
	}
	return ""
}

func projectSlug(base string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range base {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			lastDash = false
		case (r == '-' || r == '.') && b.Len() > 0 && !lastDash:
			b.WriteByte('-')
			lastDash = true
		default:
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
		if b.Len() >= 32 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-.")
	if slug == "" {
		return "project"
	}
	return slug
}

// ProjectPath returns ~/.config/mote/projects/<slug>-<hash>/memories.json
// for workspace (honoring MOTE_CONFIG_DIR), or "" when workspace is empty.
func ProjectPath(workspace string) string {
	root := ResolveProjectRoot(workspace)
	if root == "" {
		return ""
	}
	hashInput := filepath.ToSlash(root)
	if runtime.GOOS == "windows" {
		hashInput = strings.ToLower(hashInput)
	}
	sum := sha256.Sum256([]byte(hashInput))
	key := fmt.Sprintf("%s-%s", projectSlug(filepath.Base(root)), hex.EncodeToString(sum[:8]))
	return filepath.Join(config.ConfigDir(), "projects", key, "memories.json")
}

// EffectiveImportance normalizes missing or out-of-range importance values.
func EffectiveImportance(v int) int {
	switch {
	case v >= ImportanceHigh:
		return ImportanceHigh
	case v == ImportanceLow:
		return ImportanceLow
	default:
		return ImportanceMedium
	}
}

func normalizeCategory(cat, text string) string {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "url", "link", "site", "website":
		return "url"
	case "preference", "pref", "style":
		return "preference"
	case "workflow", "process", "sop":
		return "workflow"
	case "fact", "info", "account":
		return "fact"
	default:
		if urlPattern.MatchString(text) {
			return "url"
		}
		return "fact"
	}
}

func sortEntries(list []Entry) {
	slices.SortStableFunc(list, func(a, b Entry) int {
		if c := cmp.Compare(EffectiveImportance(b.Importance), EffectiveImportance(a.Importance)); c != 0 {
			return c
		}
		if c := cmp.Compare(b.UpdatedAt, a.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func readPathLocked(path string) ([]Entry, error) {
	if path == "" {
		return []Entry{}, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return []Entry{}, nil
	}
	var list []Entry
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	if list == nil {
		list = []Entry{}
	}
	return list, nil
}

func withPathLock(path string, fn func() error) error {
	if path == "" {
		return errors.New("memory store path is empty")
	}
	fileMu.Lock()
	defer fileMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	fl := flock.New(path + ".lock")
	if err := fl.Lock(); err != nil {
		return err
	}
	defer func() {
		if err := fl.Unlock(); err != nil {
			slog.Debug("unlock memories lockfile", "path", path, "error", err)
		}
	}()
	return fn()
}

func writePathLocked(path string, list []Entry) error {
	if list == nil {
		list = []Entry{}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(list, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".mote-memories-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func listAtPath(path string) ([]Entry, error) {
	if path == "" {
		return []Entry{}, nil
	}
	fileMu.Lock()
	defer fileMu.Unlock()
	list, err := readPathLocked(path)
	if err != nil {
		return nil, err
	}
	sortEntries(list)
	return list, nil
}

// List returns all user-scoped personal memories sorted by importance descending, then updatedAt descending.
func List() ([]Entry, error) {
	return listAtPath(Path())
}

// ListProject returns all project-scoped memories for workspace sorted by importance descending, then updatedAt descending.
func ListProject(workspace string) ([]Entry, error) {
	path := ProjectPath(workspace)
	if path == "" {
		return []Entry{}, nil
	}
	return listAtPath(path)
}

func normalizeTextKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func extractURLKeys(s string) []string {
	matches := urlPattern.FindAllString(s, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, raw := range matches {
		trimmed := strings.TrimRight(raw, ".,;:!?。，；：！？")
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			continue
		}
		key := strings.ToLower(u.Host) + strings.TrimRight(u.EscapedPath(), "/")
		if !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

func sharesURL(a, b string) bool {
	ka := extractURLKeys(a)
	if len(ka) == 0 {
		return false
	}
	kb := extractURLKeys(b)
	for _, x := range ka {
		if slices.Contains(kb, x) {
			return true
		}
	}
	return false
}

func saveAtPath(path string, in Entry) (Entry, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return Entry{}, errors.New("memory text is empty")
	}
	if len([]rune(text)) > maxEntryRunes {
		return Entry{}, fmt.Errorf("memory text is too long (max %d characters); keep each memory concise", maxEntryRunes)
	}
	if secretPattern.MatchString(text) {
		return Entry{}, errors.New("refused to save secret/credential-like content in memory")
	}

	cat := normalizeCategory(in.Category, text)
	imp := in.Importance
	if imp <= 0 {
		if cat == "url" {
			imp = ImportanceHigh
		} else {
			imp = ImportanceMedium
		}
	}
	imp = EffectiveImportance(imp)

	var saved Entry
	err := withPathLock(path, func() error {
		list, err := readPathLocked(path)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		targetIdx := -1
		if id := strings.TrimSpace(in.ID); id != "" {
			targetIdx = slices.IndexFunc(list, func(e Entry) bool { return e.ID == id })
		}
		if targetIdx < 0 {
			norm := normalizeTextKey(text)
			targetIdx = slices.IndexFunc(list, func(e Entry) bool {
				return normalizeTextKey(e.Text) == norm || (cat == "url" && sharesURL(e.Text, text))
			})
		}

		if targetIdx >= 0 {
			existing := list[targetIdx]
			saved = Entry{
				ID:         existing.ID,
				Text:       text,
				Category:   cat,
				Importance: max(imp, EffectiveImportance(existing.Importance)),
				Enabled:    true,
				Source:     cmp.Or(strings.TrimSpace(in.Source), existing.Source, "agent"),
				CreatedAt:  cmp.Or(existing.CreatedAt, now),
				UpdatedAt:  now,
			}
			if in.Importance > 0 {
				saved.Importance = imp
			}
			list[targetIdx] = saved
		} else {
			saved = Entry{
				ID:         cmp.Or(strings.TrimSpace(in.ID), "mem-"+uuid.New().String()),
				Text:       text,
				Category:   cat,
				Importance: imp,
				Enabled:    true,
				Source:     cmp.Or(strings.TrimSpace(in.Source), "agent"),
				CreatedAt:  now,
				UpdatedAt:  now,
			}
			list = append(list, saved)
		}
		sortEntries(list)
		return writePathLocked(path, list)
	})
	if err != nil {
		return Entry{}, err
	}
	return saved, nil
}

// Save creates or updates a user-scoped personal memory entry, deduplicating by
// ID, normalized text, or shared URL, and rejecting credential-like text.
func Save(in Entry) (Entry, error) {
	return saveAtPath(Path(), in)
}

// SaveProject creates or updates a project-scoped memory entry isolated to
// workspace's canonical project/Git root.
func SaveProject(workspace string, in Entry) (Entry, error) {
	path := ProjectPath(workspace)
	if path == "" {
		return Entry{}, errors.New("project-scoped memory requires an active workspace")
	}
	return saveAtPath(path, in)
}

var errMemoryNotFound = errors.New("memory not found")

func deleteAtPath(path, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("memory id is required")
	}
	return withPathLock(path, func() error {
		list, err := readPathLocked(path)
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(list, func(e Entry) bool { return e.ID == id })
		if idx < 0 {
			return fmt.Errorf("%w: %q", errMemoryNotFound, id)
		}
		list = slices.Delete(list, idx, idx+1)
		return writePathLocked(path, list)
	})
}

// Delete removes a user-scoped personal memory entry by ID.
func Delete(id string) error {
	err := deleteAtPath(Path(), id)
	if errors.Is(err, errMemoryNotFound) {
		return fmt.Errorf("memory %q not found", strings.TrimSpace(id))
	}
	return err
}

// DeleteProject removes a project-scoped memory entry for workspace by ID.
func DeleteProject(workspace, id string) error {
	path := ProjectPath(workspace)
	if path == "" {
		return errors.New("project-scoped memory requires an active workspace")
	}
	err := deleteAtPath(path, id)
	if errors.Is(err, errMemoryNotFound) {
		return fmt.Errorf("project memory %q not found", strings.TrimSpace(id))
	}
	return err
}

// DeleteScoped deletes a memory entry by ID from the requested scope ("project",
// "user", or "" to search project first and fall back to user) and reports which
// scope contained the deleted entry.
func DeleteScoped(workspace, scope, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("memory id is required")
	}
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case ScopeUser:
		return ScopeUser, Delete(id)
	case ScopeProject:
		return ScopeProject, DeleteProject(workspace, id)
	case "", ScopeAll:
		if p := ProjectPath(workspace); p != "" {
			err := deleteAtPath(p, id)
			if err == nil {
				return ScopeProject, nil
			}
			if !errors.Is(err, errMemoryNotFound) {
				return "", err
			}
		}
		if err := Delete(id); err != nil {
			return "", err
		}
		return ScopeUser, nil
	default:
		return "", fmt.Errorf("unsupported memory scope %q (expected project or user)", scope)
	}
}

func importanceLabel(imp int) string {
	switch EffectiveImportance(imp) {
	case ImportanceHigh:
		return "high"
	case ImportanceLow:
		return "low"
	default:
		return "medium"
	}
}

func formatPromptAtPath(path, heading string, maxItems, maxBytes int) string {
	if path == "" {
		return ""
	}
	if maxItems <= 0 {
		maxItems = 30
	}
	if maxBytes <= 0 {
		maxBytes = 4096
	}
	list, err := listAtPath(path)
	if err != nil {
		slog.Warn("load memories failed", "path", path, "error", err)
		return ""
	}
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(heading + "\n")
	count := 0
	for _, entry := range list {
		if !entry.Enabled {
			continue
		}
		text := strings.TrimSpace(strings.ReplaceAll(entry.Text, "\n", " "))
		if text == "" {
			continue
		}
		cat := cmp.Or(strings.TrimSpace(entry.Category), normalizeCategory("", text))
		line := fmt.Sprintf("- [%s][%s] %s (id:%s)\n", importanceLabel(entry.Importance), cat, text, entry.ID)
		if b.Len()+len(line) > maxBytes {
			break
		}
		b.WriteString(line)
		count++
		if count >= maxItems {
			break
		}
	}
	if count == 0 {
		return ""
	}
	return strings.TrimSpace(b.String())
}

// FormatPrompt formats enabled user-scoped personal memories ranked by
// importance for injection into the dynamic system prompt.
func FormatPrompt(maxItems, maxBytes int) string {
	return formatPromptAtPath(Path(), "# Personal Memory (cross-project user preferences & URLs, ranked by importance)", maxItems, maxBytes)
}

// FormatProjectPrompt formats enabled project-scoped memories for workspace
// ranked by importance for injection into the dynamic system prompt.
func FormatProjectPrompt(workspace string, maxItems, maxBytes int) string {
	path := ProjectPath(workspace)
	if path == "" {
		return ""
	}
	return formatPromptAtPath(path, "# Project Memory (isolated to this repository, ranked by importance)", maxItems, maxBytes)
}
