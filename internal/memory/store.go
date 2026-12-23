// Package memory manages lightweight, importance-ranked personal memories
// persisted in ~/.config/mote/memories.json and injected into Mote's prompt.
package memory

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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

	maxEntryRunes = 500
)

// Entry is one durable personal memory shared with MoteBench's memories.json.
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

func readLocked() ([]Entry, error) {
	raw, err := os.ReadFile(Path())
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

func withFileLock(fn func() error) error {
	fileMu.Lock()
	defer fileMu.Unlock()
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	fl := flock.New(path + ".lock")
	if err := fl.Lock(); err != nil {
		return err
	}
	defer func() {
		if err := fl.Unlock(); err != nil {
			slog.Debug("unlock memories lockfile", "error", err)
		}
	}()
	return fn()
}

func writeLocked(list []Entry) error {
	if list == nil {
		list = []Entry{}
	}
	path := Path()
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

// List returns all memories sorted by importance descending, then updatedAt descending.
func List() ([]Entry, error) {
	fileMu.Lock()
	defer fileMu.Unlock()
	list, err := readLocked()
	if err != nil {
		return nil, err
	}
	sortEntries(list)
	return list, nil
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

// Save creates or updates a personal memory entry, deduplicating by ID,
// normalized text, or shared URL, and rejecting credential-like text.
func Save(in Entry) (Entry, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return Entry{}, errors.New("memory text is empty")
	}
	if len([]rune(text)) > maxEntryRunes {
		return Entry{}, fmt.Errorf("memory text is too long (max %d characters); keep each memory concise", maxEntryRunes)
	}
	if secretPattern.MatchString(text) {
		return Entry{}, errors.New("refused to save secret/credential-like content in personal memory")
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
	err := withFileLock(func() error {
		list, err := readLocked()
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
		return writeLocked(list)
	})
	if err != nil {
		return Entry{}, err
	}
	return saved, nil
}

// Delete removes a personal memory entry by ID.
func Delete(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("memory id is required")
	}
	return withFileLock(func() error {
		list, err := readLocked()
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(list, func(e Entry) bool { return e.ID == id })
		if idx < 0 {
			return fmt.Errorf("memory %q not found", id)
		}
		list = slices.Delete(list, idx, idx+1)
		return writeLocked(list)
	})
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

// FormatPrompt formats enabled personal memories ranked by importance for
// injection into the dynamic system prompt.
func FormatPrompt(maxItems, maxBytes int) string {
	if maxItems <= 0 {
		maxItems = 30
	}
	if maxBytes <= 0 {
		maxBytes = 4096
	}
	list, err := List()
	if err != nil {
		slog.Warn("load personal memories failed", "path", Path(), "error", err)
		return ""
	}
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Personal Memory (ranked by importance)\n")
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
