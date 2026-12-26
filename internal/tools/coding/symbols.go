package coding

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

type symbol struct {
	path, name, kind string
	line, end, score int
}

var declPattern = regexp.MustCompile(`(?m)^(?:(?:export|default|async|pub|public|private|static|abstract|final|protected|internal|open)\s+)*(class|struct|def|fn|function|interface|type|enum|trait|const|let|var|func|impl|mod|record)\s+([\w$]+)|^[ \t]+(?:(?:export|default|async|pub|public|private|static|abstract|final|protected|internal|open)\s+)*(class|struct|def|fn|function|interface|type|enum|trait|func|impl|mod|record)\s+([\w$]+)`)

func declarations(path string, data []byte) []symbol {
	var out []symbol
	if filepath.Ext(path) == ".go" {
		set := token.NewFileSet()
		f, parseErr := parser.ParseFile(set, path, data, parser.SkipObjectResolution)
		if parseErr != nil && f == nil {
			return nil
		}
		add := func(n ast.Node, kind, name string) {
			out = append(out, symbol{path, name, kind, set.PositionFor(n.Pos(), false).Line, set.PositionFor(n.End(), false).Line, 0})
		}
		for _, d := range f.Decls {
			switch n := d.(type) {
			case *ast.FuncDecl:
				add(n, "func", n.Name.Name)
			case *ast.GenDecl:
				for _, spec := range n.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						add(s, "type", s.Name.Name)
					case *ast.ValueSpec:
						for _, id := range s.Names {
							add(s, n.Tok.String(), id.Name)
						}
					}
				}
			}
		}
		return out
	}
	i := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		i++
		if m := declPattern.FindStringSubmatch(line); m != nil {
			kind, name := m[1], m[2]
			if kind == "" {
				kind, name = m[3], m[4]
			}
			out = append(out, symbol{path, name, kind, i, i, 0})
		}
	}
	return out
}
func RegisterSymbols(reg *tools.Registry, ws string, allow func(context.Context, string) bool) {
	// Reuse parsed declarations across calls, including same-size edits.
	type entry struct {
		digest  [32]byte
		symbols []symbol
	}
	index := map[string]entry{}
	var mu sync.Mutex
	lookup := func(path string, data []byte) []symbol {
		digest := sha256.Sum256(data)
		mu.Lock()
		cached, ok := index[path]
		mu.Unlock()
		if ok && cached.digest == digest {
			return cached.symbols
		}
		symbols := declarations(path, data)
		mu.Lock()
		if len(index) >= 4096 {
			clear(index)
		}
		if len(symbols) < 1024 {
			index[path] = entry{digest, symbols}
		}
		mu.Unlock()
		return symbols
	}
	reg.MustRegister(&tools.FuncTool{ToolName: "repo_map", Risk: protocol.RiskRead, Parallel: true, ToolDesc: "Rank declarations by identifier, path and implementation terms. Go AST with body line ranges; declaration patterns for JS/TS, Python, Rust, Java and others. Omit query for a map. Use read_file on hits.", ToolParams: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}, "path": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}}}, ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
		target, err := workspace.Relative(ws, stringArg(args, "path"))
		if err != nil {
			return "", err
		}
		root, err := os.OpenRoot(ws)
		if err != nil {
			return "", err
		}
		defer func() {
			if err := root.Close(); err != nil {
				slog.Debug("failed to close root")
			}
		}()
		terms := strings.Fields(strings.ToLower(stringArg(args, "query")))
		var hits []symbol
		budget := 64 << 20
		visit := func(path string) error {
			switch filepath.Ext(path) {
			case ".go", ".py", ".rs", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".java", ".kt", ".c", ".cc", ".cpp", ".h", ".hpp", ".swift", ".cs":
			default:
				return nil
			}
			if !allow(ctx, path) {
				return nil
			}
			info, err := root.Lstat(path)
			if err != nil {
				slog.Debug("skipping inaccessible symbol source")
				return ctx.Err()
			}
			if !info.Mode().IsRegular() || info.Size() > 1<<20 {
				return nil
			}
			if budget < int(info.Size()) || len(hits) > 50000 {
				return fs.SkipAll
			}
			img, err := workspace.ReadLimited(root, path, 1<<20)
			if err != nil {
				slog.Debug("skipping unreadable symbol source")
				return ctx.Err()
			}
			budget -= len(img.Data)
			var lines []string
			if len(terms) > 0 {
				lines = strings.Split(strings.ToLower(string(img.Data)), "\n")
			}
			for _, s := range lookup(path, img.Data) {
				name := strings.ToLower(s.name)
				for _, term := range terms {
					switch {
					case name == term:
						s.score += 100
					case strings.Contains(name, term):
						s.score += 25
					case strings.Contains(strings.ToLower(path), term):
						s.score += 4
					default:
						for _, line := range lines[max(0, s.line-1):min(len(lines), s.end)] {
							if strings.Contains(line, term) {
								s.score++
								break
							}
						}
					}
				}
				if len(terms) == 0 || s.score > 0 {
					hits = append(hits, s)
				}
			}
			return nil
		}
		if len(terms) > 16 {
			return "", errors.New("use at most 16 query terms")
		}
		info, err := root.Stat(target)
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			err = walkSearch(ctx, ws, root, target, visit)
		} else {
			err = visit(target)
		}
		var b strings.Builder
		if errors.Is(err, fs.SkipAll) {
			b.WriteString("Partial index: narrow path to search more.\n")
		} else if err != nil {
			return "", err
		}
		slices.SortFunc(hits, func(a, b symbol) int {
			return cmp.Or(cmp.Compare(b.score, a.score), strings.Compare(a.path, b.path), cmp.Compare(a.line, b.line))
		})
		for _, s := range hits[:min(len(hits), max(1, min(500, intArg(args, "limit", 100))))] {
			fmt.Fprintf(&b, "%s:%d-%d %s %s\n", s.path, s.line, s.end, s.kind, s.name)
		}
		return cmp.Or(b.String(), "(no symbols)"), nil
	}})
}
