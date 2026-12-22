package coding

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/diff"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

type Options struct {
	Sandbox      *sandbox.Sandbox
	Workspace    string
	Journal      workspace.Journal
	OnPlanUpdate func(ctx context.Context, items []protocol.PlanItem)
}

func closeRoot(root *os.Root) {
	if err := root.Close(); err != nil {
		slog.Error("close workspace", "error", err)
	}
}

func preview(ws, path string) (string, error) {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return "", err
	}
	defer closeRoot(root)
	rel, err := workspace.Relative(ws, path)
	if err != nil {
		return "", err
	}
	img, err := workspace.Read(root, rel)
	return strings.ToValidUTF8(string(img.Data), "\uFFFD"), err
}

// normalizeEditCRLF adapts LF-normalized target/replacement text to CRLF files
// when an exact match is not present, preserving the file's CRLF line endings.
func normalizeEditCRLF(fileText, target, repl string) (string, string) {
	if strings.Contains(fileText, target) {
		return target, repl
	}
	if strings.Contains(fileText, "\r\n") && !strings.Contains(target, "\r\n") && strings.Contains(target, "\n") {
		crlfTarget := strings.ReplaceAll(target, "\n", "\r\n")
		if strings.Contains(fileText, crlfTarget) {
			crlfRepl := repl
			if !strings.Contains(crlfRepl, "\r\n") {
				crlfRepl = strings.ReplaceAll(crlfRepl, "\n", "\r\n")
			}
			return crlfTarget, crlfRepl
		}
	}
	return target, repl
}

func intArg(args map[string]any, key string, def int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// RegisterFilesystem registers read_file, write_file, edit_file, delete_file, move_file, and list_dir.
func RegisterFilesystem(reg *tools.Registry, opts Options) {
	ws := opts.Workspace
	var mu sync.Mutex
	registerPatch(reg, opts, &mu)
	apply := func(ctx context.Context, changes []workspace.Change, commit func() error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		checked := func() error {
			root, err := os.OpenRoot(ws)
			if err != nil {
				return err
			}
			defer closeRoot(root)
			for _, change := range changes {
				rel, err := workspace.Relative(ws, change.Path)
				if err != nil {
					return err
				}
				current, err := workspace.Read(root, rel)
				if err != nil {
					return err
				}
				if current.Exists != change.Before.Exists || current.Mode != change.Before.Mode || !bytes.Equal(current.Data, change.Before.Data) {
					return fmt.Errorf("file changed during operation: %s", change.Path)
				}
			}
			return commit()
		}
		if opts.Journal != nil {
			return opts.Journal(ctx, changes, checked)
		}
		return checked()
	}
	mutate := func(ctx context.Context, p string, build func(workspace.Image) (workspace.Image, error)) error {
		mu.Lock()
		defer mu.Unlock()
		root, err := os.OpenRoot(ws)
		if err != nil {
			return err
		}
		defer closeRoot(root)
		rel, err := workspace.Relative(ws, p)
		if err != nil {
			return err
		}
		before, err := workspace.Read(root, rel)
		if err != nil {
			return err
		}
		after, err := build(before)
		if err != nil {
			return err
		}
		changes := []workspace.Change{{Path: filepath.Join(ws, rel), Before: before, After: after}}
		return apply(ctx, changes, func() error { return workspace.Replace(root, rel, after) })
	}

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "read_file",
		PromptSnippet: "Read a file with line numbers or extract JSON via select", PromptGuidelines: []string{"Use read_file instead of cat/head/sed; for large files continue with start_line/end_line.", "For JSON fields pass select immediately. Only batch required independent reads."},
		ToolDesc: "Read JSON fields with select, or text lines with optional start_line and end_line (1-based).",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":       map[string]any{"type": "string", "description": "File path (relative to workspace or absolute)"},
				"select":     map[string]any{"type": "string", "description": "Extract a JSON field, index or slice, e.g. [4].title or data[0:5].title. Use instead of line ranges."},
				"start_line": map[string]any{"type": "integer", "description": "1-based start line"},
				"end_line":   map[string]any{"type": "integer", "description": "1-based inclusive end line"},
			},
			"required": []string{"path"},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(_ context.Context, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			root, err := os.OpenRoot(ws)
			if err != nil {
				return "", err
			}
			defer closeRoot(root)
			rel, err := workspace.Relative(ws, p)
			if err != nil {
				return "", err
			}
			img, err := workspace.Read(root, rel)
			if err != nil {
				return "", err
			}
			if !img.Exists {
				return "", fmt.Errorf("%s: %w", p, os.ErrNotExist)
			}
			data := img.Data
			if sel, _ := args["select"].(string); strings.TrimSpace(sel) != "" {
				if args["start_line"] != nil || args["end_line"] != nil {
					return "", fmt.Errorf("use select without line ranges")
				}
				var rootValue any
				decoder := json.NewDecoder(bytes.NewReader(data))
				decoder.UseNumber()
				if !json.Valid(data) || !utf8.Valid(data) {
					return "", fmt.Errorf("invalid JSON in %s", p)
				}
				if err := decoder.Decode(&rootValue); err != nil {
					return "", fmt.Errorf("invalid JSON: %w", err)
				}
				value, ok := tools.SelectJSONPath(rootValue, sel)
				if !ok {
					fallback := map[string]any{
						"select_error": fmt.Sprintf("JSON selector %q did not match", sel),
						"structure":    tools.SummarizeJSONStructure(rootValue, 0),
					}
					if len(data) <= 4096 {
						fallback["data"] = rootValue
					} else {
						fallback["preview"] = strings.ToValidUTF8(string(data[:min(1000, len(data))]), "\uFFFD")
					}
					if encoded, mErr := json.Marshal(fallback); mErr == nil {
						return string(encoded), nil
					}
					return "", fmt.Errorf("JSON selector %q did not match; structure: %v", sel, tools.SummarizeJSONStructure(rootValue, 0))
				}
				out, err := json.Marshal(value)
				if len(out) > 20000 {
					return "", fmt.Errorf("JSON result too large. Select a narrower field or slice")
				}
				return string(out), err
			}
			validUTF8 := utf8.Valid(data)
			text := string(data)
			if !validUTF8 {
				text = strings.ToValidUTF8(text, "\uFFFD")
			}
			if len(text) > 8192 && strings.EqualFold(filepath.Ext(p), ".json") && args["start_line"] == nil && args["end_line"] == nil {
				return strings.ToValidUTF8(text[:8192], "") + "\n[JSON preview truncated. Use select for a field or slice, or explicit line ranges for text.]", nil
			}
			lines := strings.Split(text, "\n")
			start := max(1, intArg(args, "start_line", 1))
			end := intArg(args, "end_line", min(len(lines), start+499))
			if end > len(lines) {
				end = len(lines)
			}
			if start > len(lines) {
				return fmt.Sprintf("(file has %d lines; start_line=%d is past EOF)", len(lines), start), nil
			}
			var b strings.Builder
			if validUTF8 {
				fmt.Fprintf(&b, "File: %s (lines %d-%d of %d)\n", p, start, end, len(lines))
			} else {
				fmt.Fprintf(&b, "File: %s (%d bytes, invalid UTF-8; invalid bytes replaced with U+FFFD, lines %d-%d of %d)\n", p, len(data), start, end, len(lines))
				previewBytes := data[:min(len(data), 128)]
				fmt.Fprintf(&b, "Hex preview (first %d of %d bytes): % x\n", len(previewBytes), len(data), previewBytes)
			}
			for i := start - 1; i < end; i++ {
				fmt.Fprintf(&b, "%4d | %s\n", i+1, strings.TrimSuffix(lines[i], "\r"))
			}
			return b.String(), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "read_image",
		PromptSnippet: "Read a workspace image and attach it for viewing", PromptGuidelines: []string{"Use read_image to inspect screenshots or images instead of guessing from bytes."},
		ToolDesc: "Read a workspace image file (PNG, JPEG, GIF, WebP, BMP) and attach it to the conversation so you can see it. Use this instead of guessing image contents from file bytes.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Image path (relative to workspace or absolute)"},
			},
			"required": []string{"path"},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		OutputFn: func(_ context.Context, args map[string]any) (tools.Output, error) {
			p, _ := args["path"].(string)
			root, err := os.OpenRoot(ws)
			if err != nil {
				return tools.Output{}, err
			}
			defer closeRoot(root)
			rel, err := workspace.Relative(ws, p)
			if err != nil {
				return tools.Output{}, err
			}
			mime := ""
			switch strings.ToLower(filepath.Ext(rel)) {
			case ".png":
				mime = "image/png"
			case ".jpg", ".jpeg":
				mime = "image/jpeg"
			case ".gif":
				mime = "image/gif"
			case ".webp":
				mime = "image/webp"
			case ".bmp":
				mime = "image/bmp"
			default:
				return tools.Output{}, fmt.Errorf("unsupported image type %q (use png, jpeg, gif, webp, or bmp)", filepath.Ext(rel))
			}
			const maxImageBytes = 8 << 20
			img, err := workspace.ReadLimited(root, rel, maxImageBytes)
			if err != nil {
				return tools.Output{}, err
			}
			if !img.Exists {
				return tools.Output{}, fmt.Errorf("%s: %w", p, os.ErrNotExist)
			}
			return tools.Output{
				Text: fmt.Sprintf("Attached image %s (%d bytes, %s).", p, len(img.Data), mime),
				Images: []protocol.ImageAttachment{{
					MIMEType: mime,
					Data:     base64.StdEncoding.EncodeToString(img.Data),
					Path:     filepath.ToSlash(rel),
				}},
			}, nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "write_file",
		PromptSnippet: "Create or overwrite a file with full content", PromptGuidelines: []string{"Use write_file for new files or complete rewrites; prefer edit_file for small changes."},
		ToolDesc: "Create or overwrite a file with the given content.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Target file path"},
				"content": map[string]any{"type": "string", "description": "Full file content"},
			},
			"required": []string{"path", "content"},
		},
		Risk:     protocol.RiskWrite,
		Parallel: false,
		PreviewFn: func(args map[string]any) string {
			p, _ := args["path"].(string)
			content, _ := args["content"].(string)
			oldBytes, err := preview(ws, p)
			if err != nil {
				return ""
			}
			return diff.Unified(p, oldBytes, content)
		},
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			p, ok := args["path"].(string)
			if !ok || strings.TrimSpace(p) == "" {
				return "", fmt.Errorf("path must be a non-empty string")
			}
			rawContent, present := args["content"]
			if !present {
				return "", fmt.Errorf("content is required")
			}
			content, ok := rawContent.(string)
			if !ok {
				return "", fmt.Errorf("content must be a string")
			}
			err := mutate(ctx, p, func(img workspace.Image) (workspace.Image, error) {
				if !img.Exists {
					img.Mode = 0644
				}
				img.Exists = true
				img.Data = []byte(content)
				return img, nil
			})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Wrote %d bytes to %s", len(content), p), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "edit_file",
		PromptSnippet: "Replace exact text in an existing file", PromptGuidelines: []string{"Use edit_file for targeted changes; keep target text unique and batch nearby edits in one call."},
		ToolDesc: "Replace exact text target with replacement in an existing file.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":        map[string]any{"type": "string", "description": "Target file path"},
				"target":      map[string]any{"type": "string", "description": "Exact text to replace"},
				"replacement": map[string]any{"type": "string", "description": "Replacement text"},
				"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences (default false)"},
			},
			"required": []string{"path", "target", "replacement"},
		},
		Risk:     protocol.RiskWrite,
		Parallel: false,
		PreviewFn: func(args map[string]any) string {
			p, _ := args["path"].(string)
			target, _ := args["target"].(string)
			repl, _ := args["replacement"].(string)
			all, _ := args["replace_all"].(bool)
			oldBytes, err := preview(ws, p)
			if err != nil {
				return ""
			}
			oldStr := oldBytes
			matchTarget, matchRepl := normalizeEditCRLF(oldStr, target, repl)
			var next string
			if all {
				next = strings.ReplaceAll(oldStr, matchTarget, matchRepl)
			} else {
				next = strings.Replace(oldStr, matchTarget, matchRepl, 1)
			}
			return diff.Unified(p, oldStr, next)
		},
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			target, _ := args["target"].(string)
			repl, _ := args["replacement"].(string)
			all, _ := args["replace_all"].(bool)
			if target == "" {
				return "", fmt.Errorf("target must not be empty")
			}
			if _, ok := args["replacement"].(string); !ok {
				return "", fmt.Errorf("replacement must be a string")
			}
			err := mutate(ctx, p, func(img workspace.Image) (workspace.Image, error) {
				if !img.Exists {
					return img, os.ErrNotExist
				}
				text := string(img.Data)
				matchTarget, matchRepl := normalizeEditCRLF(text, target, repl)
				count := strings.Count(text, matchTarget)
				if count == 0 {
					return img, fmt.Errorf("target text not found in %s", p)
				}
				if count > 1 && !all {
					return img, fmt.Errorf("target appears %d times in %s; provide more context or set replace_all=true", count, p)
				}
				img.Data = []byte(strings.Replace(text, matchTarget, matchRepl, count))
				return img, nil
			})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Edited %s successfully", p), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "delete_file",
		PromptSnippet: "Delete a workspace file", PromptGuidelines: []string{"Confirm the path before deleting; do not delete files outside the task scope."},
		ToolDesc: "Delete a file from the workspace.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "File path to delete"},
			},
			"required": []string{"path"},
		},
		Risk:     protocol.RiskWrite,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			p, ok := args["path"].(string)
			if !ok || strings.TrimSpace(p) == "" {
				return "", fmt.Errorf("path must be a non-empty string")
			}
			err := mutate(ctx, p, func(img workspace.Image) (workspace.Image, error) {
				if !img.Exists {
					return img, os.ErrNotExist
				}
				return workspace.Image{}, nil
			})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Deleted %s", p), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "move_file",
		PromptSnippet: "Move or rename a workspace file", PromptGuidelines: []string{"Prefer move_file over shell mv for workspace paths."},
		ToolDesc: "Move or rename a file.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"source":      map[string]any{"type": "string", "description": "Source path"},
				"destination": map[string]any{"type": "string", "description": "Destination path"},
			},
			"required": []string{"source", "destination"},
		},
		Risk:     protocol.RiskWrite,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			src, okSrc := args["source"].(string)
			dst, okDst := args["destination"].(string)
			if !okSrc || strings.TrimSpace(src) == "" || !okDst || strings.TrimSpace(dst) == "" {
				return "", fmt.Errorf("source and destination must be non-empty strings")
			}
			mu.Lock()
			defer mu.Unlock()
			root, err := os.OpenRoot(ws)
			if err != nil {
				return "", err
			}
			defer closeRoot(root)
			from, err := workspace.Relative(ws, src)
			if err != nil {
				return "", err
			}
			to, err := workspace.Relative(ws, dst)
			if err != nil {
				return "", err
			}
			if from == to {
				return "", fmt.Errorf("source and destination are identical")
			}
			source, err := workspace.Read(root, from)
			if err != nil {
				return "", err
			}
			if !source.Exists {
				return "", os.ErrNotExist
			}
			dest, err := workspace.Read(root, to)
			if err != nil {
				return "", err
			}
			changes := []workspace.Change{
				{Path: filepath.Join(ws, from), Before: source},
				{Path: filepath.Join(ws, to), Before: dest, After: source},
			}
			err = apply(ctx, changes, func() error {
				if err := root.MkdirAll(filepath.Dir(to), 0755); err != nil {
					return err
				}
				return root.Rename(from, to)
			})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Moved %s -> %s", src, dst), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "list_dir",
		PromptSnippet: "List entries in a directory", PromptGuidelines: []string{"Use list_dir for directory overviews only. For a single setting, grep the bare key directly instead of listing files."},
		ToolDesc: "List entries in a directory.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Directory path (default workspace root)"},
			},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(_ context.Context, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			root, err := os.OpenRoot(ws)
			if err != nil {
				return "", err
			}
			defer closeRoot(root)
			rel, err := workspace.Relative(ws, p)
			if err != nil {
				return "", err
			}
			entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(rel))
			if err != nil {
				return "", err
			}
			var b strings.Builder
			configs := 0
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				} else if isConfigPath(name) {
					configs++
				}
				b.WriteString(name + "\n")
			}
			if configs > 1 {
				b.WriteString("[hint] For one setting, grep the bare key once across this directory. Do not read every candidate file.\n")
			}
			return b.String(), nil
		},
	})
}
