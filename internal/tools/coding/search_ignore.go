package coding

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/zhimoe/mote/internal/workspace"
)

// Keep the Go fallback rooted at the workspace. Rules are inherited from
// parents even when a search starts inside a subdirectory.
type searchIgnores map[string][]string

func (rules searchIgnores) ignored(root *os.Root, file string, directory bool) (bool, error) {
	dir, rel := ".", file
	ignored := false
	for {
		patterns, ok := rules[dir]
		if !ok {
			name := filepath.FromSlash(path.Join(dir, ".gitignore"))
			if info, err := root.Lstat(name); err == nil && info.Mode().IsRegular() {
				img, err := workspace.ReadLimited(root, name, 1<<20)
				if err != nil {
					return false, err
				}
				patterns = strings.Split(string(img.Data), "\n")
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
			rules[dir] = patterns
		}
		for _, line := range patterns {
			p := strings.TrimRight(line, " \r")
			if p == "" || strings.HasPrefix(p, "#") {
				continue
			}
			p, negated := strings.CutPrefix(p, "!")
			p, dirOnly := strings.CutSuffix(p, "/")
			if dirOnly && !directory {
				continue
			}
			candidate := rel
			if !strings.Contains(p, "/") {
				candidate = path.Base(rel)
			}
			if match, err := doublestar.Match(strings.TrimPrefix(p, "/"), candidate); err == nil && match {
				ignored = !negated
			}
		}
		part, rest, more := strings.Cut(rel, "/")
		if !more {
			return ignored, nil
		}
		dir, rel = path.Join(dir, part), rest
	}
}
