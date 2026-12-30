package coding

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/diff"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

type Options struct {
	Sandbox            *sandbox.Sandbox
	Workspace          string
	SpillDir           string
	MaxReadBytes       int
	Journal            workspace.Journal
	AllowRead          func(ctx context.Context, relPath string) bool
	AllowExternalRead  func(ctx context.Context, absPath string) bool
	AllowExternalWrite func(ctx context.Context, absPath string) bool
	OnPlanUpdate       func(ctx context.Context, items []protocol.PlanItem)
}

const (
	noVerifyAfterWriteNote   = "Do NOT call read_file after edit_file or write_file to verify changes — failed edits return an error, and the kernel tracks file state automatically."
	defaultMaxReadChunkBytes = 60000
	defaultReadLines         = 1200
)

func fileModTime(root *os.Root, rel string) time.Time {
	if info, err := root.Lstat(rel); err == nil {
		return info.ModTime()
	}
	return time.Now().UTC()
}

func resolveExternalPath(p string) string {
	cleaned := filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(cleaned); err == nil {
		return real
	}
	cur := cleaned
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			return filepath.Join(append([]string{real}, tail...)...)
		}
	}
}

// openReadTarget resolves rawPath inside opts.Workspace first, falling back to a
// dedicated read-only os.Root on opts.SpillDir (<DataDir>/tool-output) when
// rawPath points to a spilled tool-output file, to an external non-sensitive
// host path when opts.AllowExternalRead permits it, or to an arbitrary host
// path when fullAccess is true.
func openReadTarget(ctx context.Context, opts Options, rawPath string, fullAccess bool) (root *os.Root, rel string, resolvedBase string, isSpill bool, isExternal bool, err error) {
	ws := opts.Workspace
	rel, err = workspace.Relative(ws, rawPath)
	if err == nil {
		root, err = os.OpenRoot(ws)
		return root, rel, ws, false, false, err
	}
	if opts.SpillDir != "" && filepath.IsAbs(rawPath) {
		if spillRel, sErr := workspace.Relative(opts.SpillDir, rawPath); sErr == nil {
			sRoot, openErr := os.OpenRoot(opts.SpillDir)
			if openErr != nil {
				return nil, "", "", false, false, openErr
			}
			return sRoot, spillRel, opts.SpillDir, true, false, nil
		}
	}
	if fullAccess && strings.TrimSpace(rawPath) != "" {
		target := rawPath
		if !filepath.IsAbs(target) && ws != "" {
			target = filepath.Join(ws, target)
		}
		target = filepath.Clean(target)
		info, statErr := os.Stat(target)
		if statErr == nil && info.IsDir() {
			extRoot, openErr := os.OpenRoot(target)
			return extRoot, ".", target, false, true, openErr
		}
		parent := filepath.Dir(target)
		base := filepath.Base(target)
		extRoot, openErr := os.OpenRoot(parent)
		if openErr != nil {
			return nil, "", "", false, false, openErr
		}
		return extRoot, base, parent, false, true, nil
	}
	if opts.AllowExternalRead != nil && filepath.IsAbs(rawPath) {
		target := resolveExternalPath(rawPath)
		if !opts.AllowExternalRead(ctx, target) {
			return nil, "", "", false, false, fmt.Errorf("reading %s denied by security policy", rawPath)
		}
		info, statErr := os.Stat(target)
		if statErr == nil && info.IsDir() {
			extRoot, openErr := os.OpenRoot(target)
			return extRoot, ".", target, false, true, openErr
		}
		parent := filepath.Dir(target)
		base := filepath.Base(target)
		extRoot, openErr := os.OpenRoot(parent)
		if openErr != nil {
			return nil, "", "", false, false, openErr
		}
		return extRoot, base, parent, false, true, nil
	}
	return nil, "", "", false, false, err
}

func imageMIMEType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	default:
		return ""
	}
}

func readImageFromRoot(root *os.Root, rel, displayPath string) (tools.Output, []byte, error) {
	mime := imageMIMEType(rel)
	if mime == "" {
		return tools.Output{}, nil, fmt.Errorf("unsupported image type %q (use png, jpeg, gif, webp, or bmp)", filepath.Ext(rel))
	}
	const maxImageBytes = 8 << 20
	img, err := workspace.ReadLimited(root, rel, maxImageBytes)
	if err != nil {
		return tools.Output{}, nil, err
	}
	if !img.Exists {
		return tools.Output{}, nil, fmt.Errorf("%s: %w", displayPath, os.ErrNotExist)
	}
	return tools.Output{
		Text: fmt.Sprintf("Attached image %s (%d bytes, %s).", displayPath, len(img.Data), mime),
		Images: []protocol.ImageAttachment{{
			MIMEType: mime,
			Data:     base64.StdEncoding.EncodeToString(img.Data),
			Path:     filepath.ToSlash(rel),
		}},
	}, img.Data, nil
}

func summarizeJSONBytes(data []byte) string {
	if !json.Valid(data) || !utf8.Valid(data) {
		return ""
	}
	var rootValue any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&rootValue); err != nil {
		return ""
	}
	summary := tools.SummarizeJSONStructure(rootValue, 0)
	encoded, err := json.Marshal(summary)
	if err != nil {
		return fmt.Sprintf("%v", summary)
	}
	return string(encoded)
}

type editHunk struct {
	target      string
	replacement string
	replaceAll  bool
}

func parseEditHunks(args map[string]any) ([]editHunk, error) {
	rawEdits, hasEdits := args["edits"]
	_, hasTarget := args["target"]
	if hasEdits && rawEdits != nil {
		if hasTarget {
			return nil, fmt.Errorf("specify either target/replacement or edits, not both")
		}
		var items []any
		switch typed := rawEdits.(type) {
		case []any:
			items = typed
		case []map[string]any:
			items = make([]any, len(typed))
			for i, m := range typed {
				items[i] = m
			}
		default:
			return nil, fmt.Errorf("edits must be a non-empty array of {target, replacement} objects")
		}
		if len(items) == 0 {
			return nil, fmt.Errorf("edits must be a non-empty array")
		}
		hunks := make([]editHunk, 0, len(items))
		for i, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("edits[%d] must be an object", i)
			}
			t, _ := m["target"].(string)
			if t == "" {
				return nil, fmt.Errorf("edits[%d].target must not be empty", i)
			}
			r, ok := m["replacement"].(string)
			if !ok {
				return nil, fmt.Errorf("edits[%d].replacement must be a string", i)
			}
			all, _ := m["replace_all"].(bool)
			hunks = append(hunks, editHunk{target: t, replacement: r, replaceAll: all})
		}
		return hunks, nil
	}

	target, _ := args["target"].(string)
	if target == "" {
		return nil, fmt.Errorf("target must not be empty (or provide edits array)")
	}
	repl, ok := args["replacement"].(string)
	if !ok {
		return nil, fmt.Errorf("replacement must be a string")
	}
	all, _ := args["replace_all"].(bool)
	return []editHunk{{target: target, replacement: repl, replaceAll: all}}, nil
}

func collapseLineSpace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSuffix(s, "\r")), " ")
}

func diagnoseEditMismatch(fileText, target string) string {
	fileLines := strings.Split(fileText, "\n")
	var targetNorm []string
	var firstTargetLine string
	for raw := range strings.SplitSeq(target, "\n") {
		norm := collapseLineSpace(raw)
		if firstTargetLine == "" && norm != "" {
			firstTargetLine = norm
		}
		targetNorm = append(targetNorm, norm)
	}
	// 1. Check exact match after whitespace/indentation normalization across contiguous lines.
	if len(targetNorm) > 0 && len(fileLines) >= len(targetNorm) {
		fileNorm := make([]string, len(fileLines))
		for i, l := range fileLines {
			fileNorm[i] = collapseLineSpace(l)
		}
		for i := 0; i+len(targetNorm) <= len(fileNorm); i++ {
			matched := true
			nonEmpty := 0
			for j, tn := range targetNorm {
				if tn != "" {
					nonEmpty++
				}
				if fileNorm[i+j] != tn {
					matched = false
					break
				}
			}
			if matched && nonEmpty > 0 {
				endLine := min(len(fileLines), i+min(len(targetNorm), 5))
				var snippet strings.Builder
				for k := i; k < endLine; k++ {
					fmt.Fprintf(&snippet, "\n  %4d | %s", k+1, strings.TrimSuffix(fileLines[k], "\r"))
				}
				return fmt.Sprintf(" [hint: whitespace/indentation mismatch near line %d:%s]", i+1, snippet.String())
			}
		}
	}
	// 2. Find closest matching line by shared tokens / substring similarity.
	if firstTargetLine == "" {
		return ""
	}
	lowerFirst := strings.ToLower(firstTargetLine)
	targetTokens := strings.Fields(lowerFirst)
	bestLine := -1
	bestScore := 0
	for i, raw := range fileLines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if trimmed == "" {
			continue
		}
		lowerLine := strings.ToLower(trimmed)
		score := 0
		if strings.Contains(lowerLine, lowerFirst) || strings.Contains(lowerFirst, lowerLine) {
			score += 10
		}
		for _, tok := range targetTokens {
			if len(tok) >= 3 && strings.Contains(lowerLine, tok) {
				score += 2
			}
		}
		if score > bestScore {
			bestScore = score
			bestLine = i
		}
	}
	if bestLine >= 0 && bestScore >= 4 {
		shown := strings.TrimSuffix(fileLines[bestLine], "\r")
		if len(shown) > 160 {
			shown = strings.ToValidUTF8(shown[:160], "") + "..."
		}
		return fmt.Sprintf(" [hint: closest line in file is line %d: %q]", bestLine+1, shown)
	}
	return ""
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

var smartQuoteReplacer = strings.NewReplacer(
	"\u201c", `"`, "\u201d", `"`, "\u201e", `"`, "\u00ab", `"`, "\u00bb", `"`,
	"\u2018", `'`, "\u2019", `'`, "\u201a", `'`,
)

// normalizeEditCRLF adapts LF-normalized target/replacement text to CRLF files
// when an exact match is not present, preserving the file's CRLF line endings.
// When exact and CRLF matches both miss and !replaceAll, it also performs an
// unambiguous (unique match only) fallback for smart quotes and trailing line spaces.
func normalizeEditCRLF(fileText, target, repl string, allowFuzzy ...bool) (string, string) {
	if strings.Contains(fileText, target) {
		return target, repl
	}
	hasCRLF := strings.Contains(fileText, "\r\n")
	if hasCRLF && !strings.Contains(target, "\r\n") && strings.Contains(target, "\n") {
		crlfTarget := strings.ReplaceAll(target, "\n", "\r\n")
		if strings.Contains(fileText, crlfTarget) {
			crlfRepl := repl
			if !strings.Contains(crlfRepl, "\r\n") {
				crlfRepl = strings.ReplaceAll(crlfRepl, "\n", "\r\n")
			}
			return crlfTarget, crlfRepl
		}
	}
	if len(allowFuzzy) > 0 && !allowFuzzy[0] {
		return target, repl
	}
	normLine := func(s string) string {
		s = strings.TrimRight(strings.TrimSuffix(s, "\r"), " \t")
		return smartQuoteReplacer.Replace(s)
	}
	tLines := strings.Split(strings.ReplaceAll(target, "\r\n", "\n"), "\n")
	if len(tLines) == 0 {
		return target, repl
	}
	for i := range tLines {
		tLines[i] = normLine(tLines[i])
	}
	lineSep := "\n"
	fRawLines := strings.Split(fileText, "\n")
	if hasCRLF {
		lineSep = "\r\n"
	}
	fNorm := make([]string, len(fRawLines))
	for i, l := range fRawLines {
		fNorm[i] = normLine(l)
	}
	matchIdx := -1
	for i := 0; i+len(tLines) <= len(fNorm); i++ {
		ok := true
		for j := range tLines {
			if fNorm[i+j] != tLines[j] {
				ok = false
				break
			}
		}
		if ok {
			if matchIdx >= 0 {
				return target, repl
			}
			matchIdx = i
		}
	}
	if matchIdx >= 0 {
		span := make([]string, len(tLines))
		for j := range tLines {
			span[j] = strings.TrimSuffix(fRawLines[matchIdx+j], "\r")
		}
		matchedSpan := strings.Join(span, lineSep)
		if strings.Count(fileText, matchedSpan) == 1 {
			adjRepl := repl
			if hasCRLF && !strings.Contains(adjRepl, "\r\n") && strings.Contains(adjRepl, "\n") {
				adjRepl = strings.ReplaceAll(adjRepl, "\n", "\r\n")
			}
			return matchedSpan, adjRepl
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
	mutate := func(ctx context.Context, p string, build func(string, workspace.Image) (workspace.Image, error)) (string, workspace.Image, *os.Root, error) {
		mu.Lock()
		defer mu.Unlock()
		if opts.SpillDir != "" && filepath.IsAbs(p) {
			if _, sErr := workspace.Relative(opts.SpillDir, p); sErr == nil {
				return "", workspace.Image{}, nil, fmt.Errorf("tool-output spill directory is read-only: %s", p)
			}
		}
		rel, relErr := workspace.Relative(ws, p)
		if relErr == nil {
			root, err := os.OpenRoot(ws)
			if err != nil {
				return "", workspace.Image{}, nil, err
			}
			before, err := workspace.Read(root, rel)
			if err != nil {
				closeRoot(root)
				return "", workspace.Image{}, nil, err
			}
			after, err := build(rel, before)
			if err != nil {
				closeRoot(root)
				return "", workspace.Image{}, nil, err
			}
			changes := []workspace.Change{{Path: filepath.Join(ws, rel), Before: before, After: after}}
			if err := apply(ctx, changes, func() error { return workspace.Replace(root, rel, after) }); err != nil {
				closeRoot(root)
				return "", workspace.Image{}, nil, err
			}
			return rel, after, root, nil
		}
		fullAccess := tools.FullAccess(ctx)
		if !fullAccess {
			if opts.AllowExternalWrite == nil || !filepath.IsAbs(p) || !opts.AllowExternalWrite(ctx, resolveExternalPath(p)) {
				return "", workspace.Image{}, nil, relErr
			}
		}
		target := p
		if !filepath.IsAbs(target) && ws != "" {
			target = filepath.Join(ws, target)
		}
		target = filepath.Clean(target)
		openTarget := target
		if !fullAccess {
			openTarget = resolveExternalPath(target)
		}
		parent := filepath.Dir(openTarget)
		base := filepath.Base(openTarget)
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return "", workspace.Image{}, nil, err
		}
		extRoot, err := os.OpenRoot(parent)
		if err != nil {
			return "", workspace.Image{}, nil, err
		}
		before, err := workspace.Read(extRoot, base)
		if err != nil {
			closeRoot(extRoot)
			return "", workspace.Image{}, nil, err
		}
		after, err := build(target, before)
		if err != nil {
			closeRoot(extRoot)
			return "", workspace.Image{}, nil, err
		}
		if err := workspace.Replace(extRoot, base, after); err != nil {
			closeRoot(extRoot)
			return "", workspace.Image{}, nil, err
		}
		return target, after, extRoot, nil
	}

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "read_file",
		PromptSnippet: "Read a file with line numbers, view images, or extract JSON via select", PromptGuidelines: []string{"Use read_file instead of cat/head/sed; for large files continue with start_line/end_line.", "For targeted JSON fields pass select. Batch independent read_file calls in parallel in one turn; avoid reading one file per turn."},
		ToolDesc: "Read text lines with optional start_line and end_line (1-based), attach workspace image files (PNG, JPEG, GIF, WebP, BMP) directly for visual inspection, or extract JSON fields with select. Also reads spilled tool-output files. " + noVerifyAfterWriteNote,
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":       map[string]any{"type": "string", "description": "File path (relative to workspace, absolute workspace path, /tmp, non-sensitive external library/toolchain path, or spilled tool-output path)"},
				"select":     map[string]any{"type": "string", "description": "Extract a JSON field, index, slice, or projection, e.g. [4].title or data[0:5].title. Use instead of line ranges."},
				"start_line": map[string]any{"type": "integer", "description": "1-based start line"},
				"end_line":   map[string]any{"type": "integer", "description": "1-based inclusive end line"},
			},
			"required": []string{"path"},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		OutputFn: func(ctx context.Context, args map[string]any) (tools.Output, error) {
			p, _ := args["path"].(string)
			root, rel, _, isSpill, isExternal, err := openReadTarget(ctx, opts, p, tools.FullAccess(ctx))
			if err != nil {
				return tools.Output{}, err
			}
			defer closeRoot(root)
			cacheKey := rel
			if isExternal {
				target := p
				if !filepath.IsAbs(target) && ws != "" {
					target = filepath.Join(ws, target)
				}
				cacheKey = filepath.Clean(target)
			}

			sel, _ := args["select"].(string)
			sel = strings.TrimSpace(sel)
			if sel == "" && imageMIMEType(rel) != "" {
				out, rawBytes, imgErr := readImageFromRoot(root, rel, p)
				if imgErr != nil {
					return tools.Output{}, imgErr
				}
				if !isSpill {
					tools.FileStateCacheFrom(ctx).RecordRead(cacheKey, rawBytes, fileModTime(root, rel), false)
				}
				return out, nil
			}

			img, err := workspace.Read(root, rel)
			if err != nil {
				return tools.Output{}, err
			}
			if !img.Exists {
				return tools.Output{}, fmt.Errorf("%s: %w", p, os.ErrNotExist)
			}
			modTime := fileModTime(root, rel)
			data := img.Data
			if sel != "" {
				if args["start_line"] != nil || args["end_line"] != nil {
					return tools.Output{}, fmt.Errorf("use select without line ranges")
				}
				var rootValue any
				decoder := json.NewDecoder(bytes.NewReader(data))
				decoder.UseNumber()
				if !json.Valid(data) || !utf8.Valid(data) {
					return tools.Output{}, fmt.Errorf("invalid JSON in %s", p)
				}
				if err := decoder.Decode(&rootValue); err != nil {
					return tools.Output{}, fmt.Errorf("invalid JSON: %w", err)
				}
				isFull := sel == "$"
				value, ok := tools.SelectJSONPath(rootValue, sel)
				if !ok {
					if !isSpill {
						tools.FileStateCacheFrom(ctx).RecordRead(cacheKey, data, modTime, len(data) > 4096)
					}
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
						return tools.Output{Text: string(encoded)}, nil
					}
					return tools.Output{}, fmt.Errorf("JSON selector %q did not match; structure: %v", sel, tools.SummarizeJSONStructure(rootValue, 0))
				}
				out, err := json.Marshal(value)
				if len(out) > 20000 {
					return tools.Output{}, fmt.Errorf("JSON result too large. Select a narrower field or slice")
				}
				if !isSpill {
					tools.FileStateCacheFrom(ctx).RecordRead(cacheKey, data, modTime, !isFull)
				}
				return tools.Output{Text: string(out)}, err
			}
			validUTF8 := utf8.Valid(data)
			text := string(data)
			if !validUTF8 {
				text = strings.ToValidUTF8(text, "\uFFFD")
			}
			lines := strings.Split(text, "\n")
			start := max(1, intArg(args, "start_line", 1))
			end := intArg(args, "end_line", min(len(lines), start+defaultReadLines-1))
			if end > len(lines) {
				end = len(lines)
			}
			if start > len(lines) {
				if !isSpill {
					tools.FileStateCacheFrom(ctx).RecordRead(cacheKey, data, modTime, true)
				}
				return tools.Output{Text: fmt.Sprintf("(file has %d lines; start_line=%d is past EOF)", len(lines), start)}, nil
			}

			readChunkLimit := cmp.Or(opts.MaxReadBytes, defaultMaxReadChunkBytes)
			var body strings.Builder
			actualEnd := start - 1
			byteTruncated := false
			for i := start - 1; i < end; i++ {
				lineText := strings.TrimSuffix(lines[i], "\r")
				formatted := fmt.Sprintf("%4d | %s\n", i+1, lineText)
				if body.Len()+len(formatted) > readChunkLimit {
					if body.Len() == 0 {
						// Single oversized line (e.g. minified JSON): emit a UTF-8 safe prefix.
						avail := max(256, readChunkLimit-32)
						cut := min(len(lineText), avail)
						for cut > 0 && cut < len(lineText) && !utf8.RuneStart(lineText[cut]) {
							cut--
						}
						fmt.Fprintf(&body, "%4d | %s... [line truncated]\n", i+1, lineText[:cut])
						actualEnd = i + 1
					}
					byteTruncated = true
					break
				}
				body.WriteString(formatted)
				actualEnd = i + 1
			}

			isPartial := start > 1 || actualEnd < len(lines) || byteTruncated
			if !isSpill {
				tools.FileStateCacheFrom(ctx).RecordRead(cacheKey, data, modTime, isPartial)
			}

			var b strings.Builder
			if validUTF8 {
				fmt.Fprintf(&b, "File: %s (lines %d-%d of %d)\n", p, start, actualEnd, len(lines))
			} else {
				fmt.Fprintf(&b, "File: %s (%d bytes, invalid UTF-8; invalid bytes replaced with U+FFFD, lines %d-%d of %d)\n", p, len(data), start, actualEnd, len(lines))
				previewBytes := data[:min(len(data), 128)]
				fmt.Fprintf(&b, "Hex preview (first %d of %d bytes): % x\n", len(previewBytes), len(data), previewBytes)
			}
			b.WriteString(body.String())

			if actualEnd < len(lines) || byteTruncated {
				nextLine := min(len(lines), actualEnd+1)
				if strings.EqualFold(filepath.Ext(rel), ".json") {
					if structSummary := summarizeJSONBytes(data); structSummary != "" {
						fmt.Fprintf(&b, "[truncated at line %d of %d; top-level JSON structure: %s — pass select to extract specific fields/slices or start_line=%d to read further]\n", actualEnd, len(lines), structSummary, nextLine)
					} else {
						fmt.Fprintf(&b, "[truncated at line %d of %d; call read_file with start_line=%d to continue]\n", actualEnd, len(lines), nextLine)
					}
				} else {
					fmt.Fprintf(&b, "[truncated at line %d of %d; call read_file with start_line=%d to continue]\n", actualEnd, len(lines), nextLine)
				}
			}
			return tools.Output{Text: b.String()}, nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "read_image",
		PromptSnippet: "Read a workspace image and attach it for viewing", PromptGuidelines: []string{"Use read_file or read_image to inspect screenshots or images instead of guessing from bytes."},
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
		OutputFn: func(ctx context.Context, args map[string]any) (tools.Output, error) {
			p, _ := args["path"].(string)
			root, rel, _, isSpill, isExternal, err := openReadTarget(ctx, opts, p, tools.FullAccess(ctx))
			if err != nil {
				return tools.Output{}, err
			}
			defer closeRoot(root)
			out, rawBytes, err := readImageFromRoot(root, rel, p)
			if err != nil {
				return tools.Output{}, err
			}
			if !isSpill {
				cacheKey := rel
				if isExternal {
					target := p
					if !filepath.IsAbs(target) && ws != "" {
						target = filepath.Join(ws, target)
					}
					cacheKey = filepath.Clean(target)
				}
				tools.FileStateCacheFrom(ctx).RecordRead(cacheKey, rawBytes, fileModTime(root, rel), false)
			}
			return out, nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "write_file",
		PromptSnippet: "Create or overwrite a file with full content", PromptGuidelines: []string{"Use write_file for new files or complete rewrites; prefer edit_file for targeted changes, and read existing files before overwriting."},
		ToolDesc: "Create a new file or overwrite an existing file with the given content (overwriting an existing file requires having read the full file via read_file in this session). " + noVerifyAfterWriteNote,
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
			rel, after, root, err := mutate(ctx, p, func(key string, img workspace.Image) (workspace.Image, error) {
				if img.Exists {
					if err := tools.FileStateCacheFrom(ctx).CheckBeforeOverwrite(key, img.Data); err != nil {
						return img, err
					}
				} else {
					img.Mode = 0644
				}
				img.Exists = true
				img.Data = []byte(content)
				return img, nil
			})
			if err != nil {
				return "", err
			}
			modKey := rel
			if filepath.IsAbs(rel) {
				modKey = filepath.Base(rel)
			}
			modTime := fileModTime(root, modKey)
			closeRoot(root)
			tools.FileStateCacheFrom(ctx).RecordWrite(rel, after.Data, modTime)
			return fmt.Sprintf("Wrote %d bytes to %s", len(content), p), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "edit_file",
		PromptSnippet: "Replace exact text in an existing file (single change or atomic multi-hunk edits)", PromptGuidelines: []string{"Use edit_file for targeted changes (read_file first); keep target text unique and pass edits=[...] to apply multiple changes to one file atomically."},
		ToolDesc: "Replace exact text in an existing file (requires reading the file via read_file in this session first). Pass target and replacement for one edit, or edits=[{target, replacement, replace_all}] to apply multiple changes atomically in one transaction. " + noVerifyAfterWriteNote,
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":        map[string]any{"type": "string", "description": "Target file path"},
				"target":      map[string]any{"type": "string", "description": "Exact text to replace (for a single edit)"},
				"replacement": map[string]any{"type": "string", "description": "Replacement text (for a single edit)"},
				"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences (default false)"},
				"edits": map[string]any{
					"type":        "array",
					"description": "Batch of atomic edits applied sequentially to the file in one transaction (use instead of single target/replacement for multiple changes in the same file)",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"target":      map[string]any{"type": "string", "description": "Exact text to replace"},
							"replacement": map[string]any{"type": "string", "description": "Replacement text"},
							"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences (default false)"},
						},
						"required": []string{"target", "replacement"},
					},
				},
			},
			"required": []string{"path"},
		},
		Risk:     protocol.RiskWrite,
		Parallel: false,
		PreviewFn: func(args map[string]any) string {
			p, _ := args["path"].(string)
			hunks, err := parseEditHunks(args)
			if err != nil {
				return ""
			}
			oldStr, err := preview(ws, p)
			if err != nil {
				return ""
			}
			next := oldStr
			for _, h := range hunks {
				matchTarget, matchRepl := normalizeEditCRLF(next, h.target, h.replacement)
				if h.replaceAll {
					next = strings.ReplaceAll(next, matchTarget, matchRepl)
				} else {
					next = strings.Replace(next, matchTarget, matchRepl, 1)
				}
			}
			return diff.Unified(p, oldStr, next)
		},
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			if strings.TrimSpace(p) == "" {
				return "", fmt.Errorf("path must be a non-empty string")
			}
			hunks, err := parseEditHunks(args)
			if err != nil {
				return "", err
			}
			rel, after, root, err := mutate(ctx, p, func(key string, img workspace.Image) (workspace.Image, error) {
				if !img.Exists {
					return img, os.ErrNotExist
				}
				if err := tools.FileStateCacheFrom(ctx).CheckBeforeEdit(key, img.Data); err != nil {
					return img, err
				}
				text := string(img.Data)
				for idx, h := range hunks {
					matchTarget, matchRepl := normalizeEditCRLF(text, h.target, h.replacement, !h.replaceAll)
					count := strings.Count(text, matchTarget)
					if count == 0 {
						hint := diagnoseEditMismatch(text, h.target)
						if len(hunks) > 1 {
							return img, fmt.Errorf("edits[%d]: target text not found in %s%s", idx, p, hint)
						}
						return img, fmt.Errorf("target text not found in %s%s", p, hint)
					}
					if count > 1 && !h.replaceAll {
						if len(hunks) > 1 {
							return img, fmt.Errorf("edits[%d]: target appears %d times in %s; provide more context or set replace_all=true", idx, count, p)
						}
						return img, fmt.Errorf("target appears %d times in %s; provide more context or set replace_all=true", count, p)
					}
					if h.replaceAll {
						text = strings.ReplaceAll(text, matchTarget, matchRepl)
					} else {
						text = strings.Replace(text, matchTarget, matchRepl, 1)
					}
				}
				img.Data = []byte(text)
				return img, nil
			})
			if err != nil {
				return "", err
			}
			modKey := rel
			if filepath.IsAbs(rel) {
				modKey = filepath.Base(rel)
			}
			modTime := fileModTime(root, modKey)
			closeRoot(root)
			tools.FileStateCacheFrom(ctx).RecordWrite(rel, after.Data, modTime)
			if len(hunks) > 1 {
				return fmt.Sprintf("Applied %d edits to %s successfully", len(hunks), p), nil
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
			rel, _, root, err := mutate(ctx, p, func(_ string, img workspace.Image) (workspace.Image, error) {
				if !img.Exists {
					return img, os.ErrNotExist
				}
				return workspace.Image{}, nil
			})
			if err != nil {
				return "", err
			}
			closeRoot(root)
			tools.FileStateCacheFrom(ctx).RecordDelete(rel)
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
			cache := tools.FileStateCacheFrom(ctx)
			if err := cache.CheckIfTracked(from, source.Data); err != nil {
				return "", err
			}
			if dest.Exists {
				if err := cache.CheckBeforeOverwrite(to, dest.Data); err != nil {
					return "", err
				}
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
			cache.RecordMove(from, to, source.Data, fileModTime(root, to))
			return fmt.Sprintf("Moved %s -> %s", src, dst), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "list_dir",
		PromptSnippet: "List entries in a directory", PromptGuidelines: []string{"Use list_dir for directory overviews; prefer glob or grep when searching for specific files or symbols."},
		ToolDesc: "List entries in a directory.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Directory path (default workspace root)"},
			},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			fullAccess := tools.FullAccess(ctx)
			rel, relErr := workspace.Relative(ws, p)
			var root *os.Root
			var err error
			externalDir := ""
			if relErr == nil {
				if !fullAccess && opts.AllowRead != nil && rel != "." && !opts.AllowRead(ctx, rel) {
					return "", os.ErrPermission
				}
				root, err = os.OpenRoot(ws)
				if err != nil {
					return "", err
				}
				defer closeRoot(root)
			} else if fullAccess && strings.TrimSpace(p) != "" {
				target := p
				if !filepath.IsAbs(target) && ws != "" {
					target = filepath.Join(ws, target)
				}
				root, err = os.OpenRoot(filepath.Clean(target))
				if err != nil {
					return "", err
				}
				defer closeRoot(root)
				rel = "."
			} else if opts.AllowExternalRead != nil && filepath.IsAbs(p) {
				target := resolveExternalPath(p)
				if !opts.AllowExternalRead(ctx, target) {
					return "", fmt.Errorf("reading %s denied by security policy", p)
				}
				root, err = os.OpenRoot(target)
				if err != nil {
					return "", err
				}
				defer closeRoot(root)
				rel = "."
				externalDir = target
			} else {
				return "", relErr
			}
			entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(rel))
			if err != nil {
				return "", err
			}
			var b strings.Builder
			for _, e := range entries {
				name := e.Name()
				if relErr == nil && !fullAccess && opts.AllowRead != nil {
					childRel := name
					if rel != "." {
						childRel = filepath.Join(rel, name)
					}
					if !opts.AllowRead(ctx, childRel) {
						continue
					}
				} else if externalDir != "" && !fullAccess && opts.AllowExternalRead != nil {
					if !opts.AllowExternalRead(ctx, filepath.Join(externalDir, name)) {
						continue
					}
				}
				if e.IsDir() {
					name += "/"
				}
				b.WriteString(name + "\n")
			}
			return b.String(), nil
		},
	})
}
