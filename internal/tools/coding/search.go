package coding

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/dlclark/regexp2"
	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

const maxGrepFileBytes = 16 << 20

func compileSearchMatcher(pat string, ignoreCase bool) (func([]byte) bool, error) {
	goPat := pat
	opts := regexp2.None
	if ignoreCase {
		goPat = "(?i)" + pat
		opts = regexp2.IgnoreCase
	}
	if re, err := regexp.Compile(goPat); err == nil {
		return re.Match, nil
	} else if re2, err2 := regexp2.Compile(pat, opts); err2 == nil {
		re2.MatchTimeout = 200 * time.Millisecond
		return func(line []byte) bool {
			matched, _ := re2.MatchString(string(line))
			return matched
		}, nil
	} else {
		return nil, err
	}
}

func matchGrepGlob(globPat, path string) bool {
	if globPat == "" {
		return true
	}
	clean := filepath.ToSlash(path)
	clean = strings.TrimPrefix(clean, "./")
	if !strings.Contains(globPat, "/") {
		matched, err := doublestar.PathMatch(globPat, filepath.Base(clean))
		return err == nil && matched
	}
	matched, err := doublestar.PathMatch(globPat, clean)
	return err == nil && matched
}

// RegisterSearch registers glob and grep tools rooted at ws.
func RegisterSearch(reg *tools.Registry, ws string) {
	RegisterSearchWithOptions(reg, Options{Workspace: ws})
}

// RegisterSearchWithOptions registers glob and grep tools with workspace and
// optional read-only tool-output spill directory access.
func RegisterSearchWithOptions(reg *tools.Registry, opts Options) {
	ws := opts.Workspace
	reg.MustRegister(&tools.FuncTool{
		ToolName:      "glob",
		PromptSnippet: "Find files matching a glob pattern", PromptGuidelines: []string{"Prefer glob over shell find/ls for locating files by pattern."},
		ToolDesc: "Find files matching a glob pattern (supports **).",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Glob pattern, e.g. **/*.go"},
				"path":    map[string]any{"type": "string", "description": "Base directory (default workspace)"},
			},
			"required": []string{"pattern"},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			pat := strings.ReplaceAll(stringArg(args, "pattern"), "\\", "/")
			rawBase := stringArg(args, "path")
			fullAccess := tools.FullAccess(ctx)
			base, relErr := workspace.Relative(ws, rawBase)
			var sub *os.Root
			externalDir := ""
			if relErr == nil {
				if !fullAccess && opts.AllowRead != nil && base != "." && !opts.AllowRead(ctx, base) {
					return "", fmt.Errorf("reading %s denied by security policy", base)
				}
				root, err := os.OpenRoot(ws)
				if err != nil {
					return "", err
				}
				defer closeRoot(root)
				sub, err = root.OpenRoot(base)
				if err != nil {
					return "", err
				}
				defer closeRoot(sub)
			} else if fullAccess && strings.TrimSpace(rawBase) != "" {
				target := rawBase
				if !filepath.IsAbs(target) && ws != "" {
					target = filepath.Join(ws, target)
				}
				var err error
				sub, err = os.OpenRoot(filepath.Clean(target))
				if err != nil {
					return "", err
				}
				defer closeRoot(sub)
			} else if opts.AllowExternalRead != nil && filepath.IsAbs(rawBase) {
				target := resolveExternalPath(rawBase)
				if !opts.AllowExternalRead(ctx, target) {
					return "", fmt.Errorf("reading %s denied by security policy", rawBase)
				}
				var err error
				sub, err = os.OpenRoot(target)
				if err != nil {
					return "", err
				}
				defer closeRoot(sub)
				externalDir = target
			} else {
				return "", relErr
			}
			var b strings.Builder
			matches := 0
			err := doublestar.GlobWalk(sub.FS(), pat, func(m string, _ fs.DirEntry) error {
				if relErr == nil && !fullAccess && opts.AllowRead != nil {
					rel := filepath.FromSlash(m)
					if base != "." {
						rel = filepath.Join(base, rel)
					}
					if !opts.AllowRead(ctx, rel) {
						return nil
					}
				} else if externalDir != "" && !fullAccess && opts.AllowExternalRead != nil {
					if !opts.AllowExternalRead(ctx, filepath.Join(externalDir, filepath.FromSlash(m))) {
						return nil
					}
				}
				if matches >= 200 {
					b.WriteString("... (truncated)\n")
					return fs.SkipAll
				}
				b.WriteString(m + "\n")
				matches++
				return nil
			}, doublestar.WithNoFollow(), doublestar.WithFailOnIOErrors())
			if err != nil && !errors.Is(err, fs.SkipAll) {
				return "", err
			}
			if b.Len() == 0 {
				return "(no matches)", nil
			}
			return b.String(), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "grep",
		PromptSnippet: "Search file contents with a regex (ripgrep-backed when available)", PromptGuidelines: []string{"Prefer grep over shell grep/rg for workspace content searches; it applies ignore rules, bounds output, and supports glob/context/limit filters."},
		ToolDesc: "Search file contents with a regular expression. Hits include file path, 1-based line number, and matching line. Supports optional path (workspace path or spilled tool-output file), glob filter, ignore_case, context lines, and match limit.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string", "description": "Regex pattern to search for"},
				"path":        map[string]any{"type": "string", "description": "File or directory path (default workspace; also accepts /tmp, non-sensitive external library/toolchain paths, and spilled tool-output paths)"},
				"glob":        map[string]any{"type": "string", "description": "Optional file glob filter, e.g. *.go or src/**/*.ts"},
				"ignore_case": map[string]any{"type": "boolean", "description": "Case-insensitive matching (default false)"},
				"context":     map[string]any{"type": "integer", "description": "Context lines before and after each match (default 0)"},
				"limit":       map[string]any{"type": "integer", "description": "Maximum matching lines to return (default 200)"},
			},
			"required": []string{"pattern"},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			pat, _ := args["pattern"].(string)
			if pat == "" {
				return "", fmt.Errorf("pattern is required")
			}
			rawPath := stringArg(args, "path")
			fullAccess := tools.FullAccess(ctx)
			root, target, baseDir, isSpill, isExternal, err := openReadTarget(ctx, opts, rawPath, fullAccess)
			if err != nil {
				return "", err
			}
			defer closeRoot(root)
			globPat := strings.TrimSpace(strings.ReplaceAll(stringArg(args, "glob"), "\\", "/"))
			globPat = strings.TrimPrefix(globPat, "./")
			if globPat != "" {
				if _, err := doublestar.PathMatch(globPat, "a"); err != nil {
					return "", fmt.Errorf("invalid glob %q: %w", globPat, err)
				}
			}
			ignoreCase, _ := args["ignore_case"].(bool)
			ctxLines := min(20, max(0, intArg(args, "context", 0)))
			limit := min(500, max(1, intArg(args, "limit", 200)))

			matchLine, err := compileSearchMatcher(pat, ignoreCase)
			if err != nil {
				return "", err
			}
			var b strings.Builder
			hits := 0
			truncated := false
			explicitFile := false
			formatPath := func(path string) string {
				if isSpill {
					if explicitFile && rawPath != "" {
						return rawPath
					}
					return filepath.Join(opts.SpillDir, path)
				}
				if isExternal {
					if explicitFile && rawPath != "" {
						return rawPath
					}
					return filepath.Join(baseDir, path)
				}
				return path
			}
			visit := func(path string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if !isSpill && !isExternal && !fullAccess && opts.AllowRead != nil && !opts.AllowRead(ctx, path) {
					if explicitFile {
						return fmt.Errorf("reading %s denied by security policy", path)
					}
					return nil
				}
				if isExternal && !fullAccess && opts.AllowExternalRead != nil && !opts.AllowExternalRead(ctx, filepath.Join(baseDir, path)) {
					if explicitFile {
						return fmt.Errorf("reading %s denied by security policy", formatPath(path))
					}
					return nil
				}
				if !explicitFile && !matchGrepGlob(globPat, path) {
					return nil
				}
				info, err := root.Lstat(path)
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return nil
				}
				if info.Size() > maxGrepFileBytes {
					if explicitFile {
						return fmt.Errorf("%s exceeds grep size limit (%d bytes > %d)", path, info.Size(), maxGrepFileBytes)
					}
					return nil
				}
				f, err := root.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()
				var probe [4096]byte
				n, readErr := f.Read(probe[:])
				if readErr != nil && readErr != io.EOF {
					return readErr
				}
				if bytes.IndexByte(probe[:n], 0) >= 0 {
					return nil
				}
				disp := formatPath(path)
				sc := bufio.NewScanner(io.MultiReader(bytes.NewReader(probe[:n]), f))
				sc.Buffer(nil, (2<<20)+1)
				if ctxLines == 0 {
					for line := 1; sc.Scan(); line++ {
						if matchLine(sc.Bytes()) {
							if hits >= limit || b.Len() >= 1<<20 {
								truncated = true
								return fs.SkipAll
							}
							fmt.Fprintf(&b, "%s:%d:%s\n", disp, line, strings.ToValidUTF8(sc.Text(), "\uFFFD"))
							hits++
						}
					}
					return sc.Err()
				}

				type numberedLine struct {
					num  int
					text string
				}
				var before []numberedLine
				lastPrinted := 0
				afterRemain := 0
				for line := 1; sc.Scan(); line++ {
					raw := sc.Bytes()
					text := strings.ToValidUTF8(string(raw), "\uFFFD")
					if matchLine(raw) {
						if hits >= limit || b.Len() >= 1<<20 {
							truncated = true
							return fs.SkipAll
						}
						for _, prev := range before {
							if prev.num > lastPrinted {
								fmt.Fprintf(&b, "%s-%d-%s\n", disp, prev.num, prev.text)
								lastPrinted = prev.num
							}
						}
						fmt.Fprintf(&b, "%s:%d:%s\n", disp, line, text)
						lastPrinted = line
						hits++
						afterRemain = ctxLines
					} else if afterRemain > 0 {
						if line > lastPrinted {
							fmt.Fprintf(&b, "%s-%d-%s\n", disp, line, text)
							lastPrinted = line
						}
						afterRemain--
					}
					before = append(before, numberedLine{num: line, text: text})
					if len(before) > ctxLines {
						before = before[1:]
					}
				}
				return sc.Err()
			}
			info, err := root.Stat(target)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				explicitFile = true
				err = visit(target)
			} else {
				err = walkSearch(ctx, baseDir, root, target, visit)
			}
			if err != nil && !errors.Is(err, fs.SkipAll) {
				return "", err
			}
			if b.Len() == 0 {
				return "(no matches)", nil
			}
			if truncated {
				fmt.Fprintf(&b, "... (truncated at %d matches; narrow with path, glob, or limit)\n", hits)
			}
			return b.String(), nil
		},
	})
}

func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

func findRipgrep() string {
	if dir := strings.TrimSpace(os.Getenv("MOTE_TOOLS_DIR")); dir != "" {
		name := "rg"
		if runtime.GOOS == "windows" {
			name = "rg.exe"
		}
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	if rg, err := exec.LookPath("rg"); err == nil {
		return rg
	}
	return ""
}

// Let ripgrep apply repository ignore rules, but never let an external process
// open a user-selected filename for reading. Content always goes through Root.
func walkSearch(ctx context.Context, ws string, root *os.Root, target string, visit func(string) error) error {
	if rg := findRipgrep(); rg != "" {
		evalRoot, err1 := filepath.EvalSymlinks(ws)
		evalTarget, err2 := filepath.EvalSymlinks(filepath.Join(ws, target))
		if err1 == nil && err2 == nil {
			if _, relErr := workspace.Relative(evalRoot, evalTarget); relErr == nil {
				cmd := exec.CommandContext(ctx, rg, "--no-config", "--files", "--null")
				proc.ConfigureGroup(cmd)
				cmd.WaitDelay = time.Second
				cmd.Dir = evalTarget
				out, err := cmd.StdoutPipe()
				if err != nil {
					return err
				}
				if err := cmd.Start(); err != nil {
					return err
				}
				if attachErr := proc.AttachGroup(cmd); attachErr != nil {
					_ = attachErr
				}
				defer proc.ReleaseGroup(cmd)
				reader := bufio.NewReader(out)
				var scanErr error
				for {
					name, err := reader.ReadString(0)
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						scanErr = err
						break
					}
					relName := strings.TrimSuffix(name, "\x00")
					if target != "." {
						relName = filepath.Join(target, relName)
					}
					if scanErr = visit(relName); scanErr != nil {
						break
					}
				}
				if scanErr != nil {
					_ = cmd.Process.Kill()
				}
				err = cmd.Wait()
				if scanErr != nil {
					return scanErr
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
					return nil
				}
				return err
			}
		}
	}
	targetSlash := filepath.ToSlash(target)
	ignores := searchIgnores{}
	return fs.WalkDir(root.FS(), targetSlash, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p != targetSlash {
			skip, err := ignores.ignored(root, p, d.IsDir())
			if err != nil {
				return err
			}
			if skip {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			if p != targetSlash {
				switch d.Name() {
				case ".git", "node_modules", "vendor", ".venv", "venv", "__pycache__", ".eval-cache", "dist", "build", "target":
					return fs.SkipDir
				}
			}
			return nil
		}
		return visit(filepath.FromSlash(p))
	})
}
