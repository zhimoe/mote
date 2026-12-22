package coding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@.*$`)

func patchRange(start, count string) (int, int, error) {
	n, err := strconv.ParseUint(start, 10, 31)
	if err != nil {
		return 0, 0, err
	}
	length := uint64(1)
	if count != "" {
		length, err = strconv.ParseUint(count, 10, 31)
	}
	if err != nil {
		return 0, 0, err
	}
	if length > 0 && n == 0 {
		return 0, 0, errors.New("invalid hunk start")
	}
	if length > 0 {
		n--
	}
	return int(n), int(length), nil
}

// Apply only at the stated positions, with exact context and deletion matches.
// Never pass the patch to a shell or let it select a path outside os.Root.
func patchChanges(root *os.Root, patch string) ([]workspace.Change, error) {
	if len(patch) > workspace.MaxFileBytes || !utf8.ValidString(patch) || strings.ContainsRune(patch, 0) {
		return nil, errors.New("expected UTF-8 text patch up to 8 MiB")
	}
	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	var changes []workspace.Change
	total := 0
	for i := 0; i < len(lines); {
		if strings.HasPrefix(lines[i], "diff --git ") {
			i++
			for i < len(lines) && (strings.HasPrefix(lines[i], "index ") || strings.HasPrefix(lines[i], "new file mode 100644") || strings.HasPrefix(lines[i], "deleted file mode 100644")) {
				i++
			}
		}
		if i+2 >= len(lines) || !strings.HasPrefix(lines[i], "--- ") || !strings.HasPrefix(lines[i+1], "+++ ") {
			return nil, fmt.Errorf("expected --- and +++ at patch line %d", i+1)
		}
		old, _, _ := strings.Cut(lines[i][4:], "\t")
		next, _, _ := strings.Cut(lines[i+1][4:], "\t")
		i += 2
		add, del := old == "/dev/null", next == "/dev/null"
		if (add || strings.HasPrefix(old, "a/")) && (del || strings.HasPrefix(next, "b/")) {
			old = strings.TrimPrefix(old, "a/")
			next = strings.TrimPrefix(next, "b/")
		}
		name := old
		if add {
			name = next
		}
		if name == "" || !filepath.IsLocal(name) || filepath.ToSlash(filepath.Clean(name)) != name || strings.Contains(name, "\\") || (!add && !del && old != next) || len(changes) >= 128 {
			return nil, fmt.Errorf("invalid patch path or unsupported rename: %q", name)
		}
		before, err := workspace.Read(root, name)
		if err != nil {
			return nil, err
		}
		total += len(before.Data)
		if total > 64<<20 || before.Exists == add || !utf8.Valid(before.Data) || bytes.IndexByte(before.Data, 0) >= 0 {
			return nil, fmt.Errorf("unexpected file state, binary or batch too large: %s", name)
		}
		src := before.Data
		var dst bytes.Buffer
		oldLine, newLine := 0, 0
		start := i
		for i < len(lines) && strings.HasPrefix(lines[i], "@@ ") {
			m := hunkHeader.FindStringSubmatch(lines[i])
			if m == nil {
				return nil, fmt.Errorf("invalid hunk header at line %d", i+1)
			}
			a, remove, err := patchRange(m[1], m[2])
			if err != nil {
				return nil, err
			}
			b, insert, err := patchRange(m[3], m[4])
			if err != nil {
				return nil, err
			}
			if a < oldLine || a-oldLine != b-newLine {
				return nil, fmt.Errorf("inconsistent hunk offsets for %s", name)
			}
			for oldLine < a {
				n := bytes.IndexByte(src, '\n')
				if n < 0 {
					return nil, fmt.Errorf("hunk beyond EOF in %s", name)
				}
				dst.Write(src[:n+1])
				src = src[n+1:]
				oldLine++
				newLine++
			}
			i++
			for remove > 0 || insert > 0 {
				if i >= len(lines) || len(lines[i]) == 0 || !strings.ContainsRune(" +-", rune(lines[i][0])) {
					return nil, fmt.Errorf("incomplete hunk for %s", name)
				}
				op, text := lines[i][0], lines[i][1:]
				i++
				if i < len(lines) && lines[i] == `\ No newline at end of file` {
					i++
				} else {
					text += "\n"
				}
				if op != '+' {
					if remove == 0 || !bytes.HasPrefix(src, []byte(text)) || (!strings.HasSuffix(text, "\n") && len(text) != len(src)) {
						return nil, fmt.Errorf("patch conflict in %s at line %d", name, oldLine+1)
					}
					src = src[len(text):]
					oldLine++
					remove--
				}
				if op != '-' {
					if insert == 0 {
						return nil, fmt.Errorf("invalid new line count in %s", name)
					}
					dst.WriteString(text)
					newLine++
					insert--
				}
			}
		}
		if i == start {
			return nil, fmt.Errorf("missing hunks for %s", name)
		}
		dst.Write(src)
		if dst.Len() > workspace.MaxFileBytes || del && dst.Len() != 0 {
			return nil, fmt.Errorf("invalid result for %s", name)
		}
		after := workspace.Image{Exists: !del, Data: dst.Bytes(), Mode: before.Mode}
		if add {
			after.Mode = 0600
		}
		changes = append(changes, workspace.Change{Path: filepath.Join(root.Name(), name), Before: before, After: after})
	}
	return changes, nil
}

func registerPatch(reg *tools.Registry, opts Options, mu *sync.Mutex) {
	reg.MustRegister(&tools.FuncTool{
		ToolName: "apply_patch", Risk: protocol.RiskWrite,
		PromptSnippet: "Apply a unified diff to one or more workspace files", PromptGuidelines: []string{"Use apply_patch for multi-file changes after loading it via tool_search; keep diffs minimal and exact."},
		ToolDesc:   "Apply a unified UTF-8 diff to one or more files in a single batch. Use --- a/path, +++ b/path, numbered @@ hunks and exact context. /dev/null creates or deletes. No renames or binary changes.",
		ToolParams: map[string]any{"type": "object", "properties": map[string]any{"patch": map[string]any{"type": "string"}}, "required": []string{"patch"}},
		PreviewFn:  func(args map[string]any) string { return stringArg(args, "patch") },
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			root, err := os.OpenRoot(opts.Workspace)
			if err != nil {
				return "", err
			}
			defer root.Close()
			batch, err := patchChanges(root, stringArg(args, "patch"))
			if err != nil {
				return "", err
			}
			cache := tools.FileStateCacheFrom(ctx)
			for _, c := range batch {
				if c.Before.Exists {
					if rel, relErr := workspace.Relative(opts.Workspace, c.Path); relErr == nil {
						if err := cache.CheckIfTracked(rel, c.Before.Data); err != nil {
							return "", err
						}
					}
				}
			}
			commit := func() error { return workspace.ApplyBatch(ctx, root, batch, nil) }
			if opts.Journal != nil {
				err = opts.Journal(ctx, batch, commit)
			} else {
				err = commit()
			}
			if err != nil {
				return "", err
			}
			for _, c := range batch {
				if rel, relErr := workspace.Relative(opts.Workspace, c.Path); relErr == nil {
					if c.After.Exists {
						cache.RecordWrite(rel, c.After.Data, fileModTime(root, rel))
					} else {
						cache.RecordDelete(rel)
					}
				}
			}
			return fmt.Sprintf("Applied patch to %d files", len(batch)), nil
		}})
}
