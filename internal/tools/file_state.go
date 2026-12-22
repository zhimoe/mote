package tools

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// FileStateEntry tracks the last observed content hash and read/write metadata
// for one workspace-relative file within an agent session.
type FileStateEntry struct {
	RelPath   string
	SHA256    [32]byte
	ModTime   time.Time
	Size      int64
	IsPartial bool
	Modified  bool
	AccessAt  time.Time
}

// FileStateCache enforces read-before-edit, read-before-overwrite, and external
// modification detection across turns of a session, and tracks recently active
// files for post-compaction context restoration.
type FileStateCache struct {
	mu      sync.RWMutex
	entries map[string]FileStateEntry
}

func NewFileStateCache() *FileStateCache {
	return &FileStateCache{
		entries: make(map[string]FileStateEntry),
	}
}

// Clone returns an independent deep copy of the cache (used when forking sessions).
func (c *FileStateCache) Clone() *FileStateCache {
	if c == nil {
		return NewFileStateCache()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return &FileStateCache{
		entries: maps.Clone(c.entries),
	}
}

func normalizeCachePath(relPath string) (clean string, key string) {
	clean = filepath.ToSlash(filepath.Clean(relPath))
	key = clean
	if runtime.GOOS == "windows" {
		key = strings.ToLower(clean)
	}
	return clean, key
}

// RecordRead records that relPath was read with the given on-disk bytes.
// If the full file with the exact same hash was already read earlier in this
// session, a subsequent partial slice read preserves IsPartial=false.
func (c *FileStateCache) RecordRead(relPath string, data []byte, modTime time.Time, isPartial bool) {
	if c == nil {
		return
	}
	clean, key := normalizeCachePath(relPath)
	if clean == "." || clean == "" {
		return
	}
	sum := sha256.Sum256(data)
	now := time.Now().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.entries[key]; ok && prev.SHA256 == sum {
		if !prev.IsPartial {
			isPartial = false
		}
		c.entries[key] = FileStateEntry{
			RelPath:   clean,
			SHA256:    sum,
			ModTime:   modTime,
			Size:      int64(len(data)),
			IsPartial: isPartial,
			Modified:  prev.Modified,
			AccessAt:  now,
		}
		return
	}
	c.entries[key] = FileStateEntry{
		RelPath:   clean,
		SHA256:    sum,
		ModTime:   modTime,
		Size:      int64(len(data)),
		IsPartial: isPartial,
		AccessAt:  now,
	}
}

// RecordWrite records that relPath was created or updated in full by a workspace mutation tool.
func (c *FileStateCache) RecordWrite(relPath string, data []byte, modTime time.Time) {
	if c == nil {
		return
	}
	clean, key := normalizeCachePath(relPath)
	if clean == "." || clean == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = FileStateEntry{
		RelPath:   clean,
		SHA256:    sha256.Sum256(data),
		ModTime:   modTime,
		Size:      int64(len(data)),
		IsPartial: false,
		Modified:  true,
		AccessAt:  time.Now().UTC(),
	}
}

// RecordDelete removes relPath from the session file cache.
func (c *FileStateCache) RecordDelete(relPath string) {
	if c == nil {
		return
	}
	_, key := normalizeCachePath(relPath)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

// RecordMove updates the cache after moving/renaming fromRel to toRel.
func (c *FileStateCache) RecordMove(fromRel, toRel string, data []byte, modTime time.Time) {
	if c == nil {
		return
	}
	c.RecordDelete(fromRel)
	c.RecordWrite(toRel, data, modTime)
}

// CheckBeforeEdit verifies that relPath was read in this session and its on-disk
// content still matches the cached SHA-256 hash.
func (c *FileStateCache) CheckBeforeEdit(relPath string, diskData []byte) error {
	if c == nil {
		return nil
	}
	clean, key := normalizeCachePath(relPath)
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return fmt.Errorf("cannot edit %s before reading it in this session; call read_file on %s first", clean, clean)
	}
	if sha256.Sum256(diskData) != entry.SHA256 {
		return fmt.Errorf("%s was modified externally since it was last read; call read_file on %s again before editing", clean, clean)
	}
	return nil
}

// CheckBeforeOverwrite verifies that an existing file being overwritten via write_file
// was read in full in this session and has not changed externally on disk.
func (c *FileStateCache) CheckBeforeOverwrite(relPath string, diskData []byte) error {
	if c == nil {
		return nil
	}
	clean, key := normalizeCachePath(relPath)
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return fmt.Errorf("cannot overwrite existing file %s before reading it in this session; call read_file on %s first", clean, clean)
	}
	if entry.IsPartial {
		return fmt.Errorf("cannot overwrite existing file %s with write_file after only a partial read; read the full file first or use edit_file for targeted changes", clean)
	}
	if sha256.Sum256(diskData) != entry.SHA256 {
		return fmt.Errorf("%s was modified externally since it was last read; call read_file on %s again before overwriting", clean, clean)
	}
	return nil
}

// CheckIfTracked verifies that if relPath was previously read/modified in this
// session, its on-disk SHA-256 has not diverged externally (used for apply_patch).
func (c *FileStateCache) CheckIfTracked(relPath string, diskData []byte) error {
	if c == nil {
		return nil
	}
	clean, key := normalizeCachePath(relPath)
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil
	}
	if sha256.Sum256(diskData) != entry.SHA256 {
		return fmt.Errorf("%s was modified externally since it was last read; call read_file on %s again before patching", clean, clean)
	}
	return nil
}

// RecentFiles returns up to limit workspace-relative paths ordered by most
// recent access (modified files tie-break ahead of read-only files).
func (c *FileStateCache) RecentFiles(limit int) []FileStateEntry {
	if c == nil || limit <= 0 {
		return nil
	}
	c.mu.RLock()
	list := make([]FileStateEntry, 0, len(c.entries))
	for _, entry := range c.entries {
		list = append(list, entry)
	}
	c.mu.RUnlock()
	slices.SortFunc(list, func(a, b FileStateEntry) int {
		if cmp := b.AccessAt.Compare(a.AccessAt); cmp != 0 {
			return cmp
		}
		if a.Modified != b.Modified {
			if a.Modified {
				return -1
			}
			return 1
		}
		return strings.Compare(a.RelPath, b.RelPath)
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list
}

type (
	fileStateCacheKey struct{}
	readOnlyCtxKey    struct{}
	interactiveAskKey struct{}
)

// WithFileStateCache binds a session-scoped FileStateCache to ctx.
func WithFileStateCache(ctx context.Context, cache *FileStateCache) context.Context {
	if cache == nil {
		return ctx
	}
	return context.WithValue(ctx, fileStateCacheKey{}, cache)
}

// FileStateCacheFrom retrieves the session-scoped FileStateCache from ctx, or nil if unset.
func FileStateCacheFrom(ctx context.Context) *FileStateCache {
	c, _ := ctx.Value(fileStateCacheKey{}).(*FileStateCache)
	return c
}

// WithReadOnly marks ctx as executing inside a read-only turn or plan mode.
func WithReadOnly(ctx context.Context, readOnly bool) context.Context {
	return context.WithValue(ctx, readOnlyCtxKey{}, readOnly)
}

// IsReadOnly reports whether ctx is marked read-only.
func IsReadOnly(ctx context.Context) bool {
	ro, _ := ctx.Value(readOnlyCtxKey{}).(bool)
	return ro
}

// WithInteractiveAsk records whether the active turn has an interactive AskHook attached.
func WithInteractiveAsk(ctx context.Context, available bool) context.Context {
	return context.WithValue(ctx, interactiveAskKey{}, available)
}

// HasInteractiveAsk reports whether ctx explicitly recorded AskHook availability.
// The second return value is false when WithInteractiveAsk was not set on ctx.
func HasInteractiveAsk(ctx context.Context) (available bool, set bool) {
	v, ok := ctx.Value(interactiveAskKey{}).(bool)
	return v, ok
}
