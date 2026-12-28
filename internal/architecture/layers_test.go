package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	enginePkg     = "internal/core/engine"
	runtimePkg    = "internal/core/runtime"
	sessionBusPkg = "internal/core/sessionbus"
	cliPkg        = "internal/cli"
	sdkPkg        = "pkg/mote"
)

func adapter(pkg string) bool {
	return strings.HasPrefix(pkg, "internal/transport/") || pkg == cliPkg
}

func isExtensionPkg(pkg string) bool {
	return pkg == "internal/mcp" || pkg == "internal/plugins" || pkg == "internal/skills" || pkg == "internal/memory"
}

// The allowlist describes individual edges. These invariants apply even
// when a new intermediate package has been added to that list.
func forbiddenDependency(source, dep string) bool {
	upper := adapter(dep) || strings.HasPrefix(dep, "cmd/") || strings.HasPrefix(dep, "platform/") || strings.HasPrefix(dep, "pkg/")
	concrete := strings.HasPrefix(dep, "internal/tools/")
	extension := isExtensionPkg(dep)
	switch {
	case strings.HasPrefix(source, "platform/") || source == "cmd/mote-gateway":
		return dep != "internal/protocol" && !strings.HasPrefix(dep, "platform/")
	case source == sdkPkg:
		return dep == enginePkg || concrete || adapter(dep) || strings.HasPrefix(dep, "cmd/") || strings.HasPrefix(dep, "platform/")
	case source == cliPkg:
		return dep == enginePkg || dep == "internal/llm" || concrete || (upper && !adapter(dep)) || (extension && dep != "internal/mcp")
	case adapter(source):
		return dep == enginePkg || dep == "internal/llm" || concrete || upper || extension
	case source == runtimePkg:
		return upper
	case source == enginePkg:
		return upper || concrete || extension || dep == runtimePkg
	case source == "internal/tools":
		return upper || concrete || strings.HasPrefix(dep, "internal/core/") || extension || dep == "internal/llm"
	case strings.HasPrefix(source, "internal/tools/"):
		return upper || strings.HasPrefix(dep, "internal/core/") || extension || dep == "internal/llm"
	case strings.HasPrefix(source, "examples/"):
		return dep == enginePkg || concrete || adapter(dep) || strings.HasPrefix(dep, "cmd/") || strings.HasPrefix(dep, "platform/")
	case strings.HasPrefix(source, "internal/"):
		return upper || dep == runtimePkg || dep == enginePkg
	}
	return false
}

// A transport, CLI, or public SDK may reach the loop and its capabilities only
// through Runtime. Stop at that boundary, not at the first helper: a second
// path that bypasses Runtime must still fail even when another path is valid.
func forbiddenPath(graph map[string][]string, source string) []string {
	seen := map[string]bool{source: true}
	queue := [][]string{{source}}
	for len(queue) > 0 {
		chain := queue[0]
		queue = queue[1:]
		for _, dep := range graph[chain[len(chain)-1]] {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			if (adapter(source) || source == sdkPkg || strings.HasPrefix(source, "examples/")) && dep == runtimePkg {
				continue
			}
			next := append(slices.Clone(chain), dep)
			if forbiddenDependency(source, dep) {
				return next
			}
			queue = append(queue, next)
		}
	}
	return nil
}

func TestTransitiveLayerBoundaries(t *testing.T) {
	for _, pkg := range slices.Sorted(maps.Keys(dependencies)) {
		if chain := forbiddenPath(dependencies, pkg); chain != nil {
			t.Errorf("forbidden dependency path: %s", strings.Join(chain, " -> "))
		}
	}
}

func TestLayerPaths(t *testing.T) {
	const ui = "internal/transport/tui"
	for _, tc := range []struct {
		from, to string
		blocked  bool
	}{
		{ui, enginePkg, true},
		{ui, "internal/llm", true},
		{ui, "internal/transport/rpc", true},
		{enginePkg, "internal/tools/browser", true},
		{enginePkg, "internal/tools", false},
		{runtimePkg, ui, true},
		{"internal/tools", "internal/tools/coding", true},
		{"internal/tools/web", enginePkg, true},
		{"internal/tools/web", "internal/skills", true},
		{"internal/tools/web", "internal/memory", true},
		{"internal/store", runtimePkg, true},
		{cliPkg, enginePkg, true},
		{cliPkg, "internal/plugins", true},
		{cliPkg, "internal/mcp", false},
		{sdkPkg, enginePkg, true},
		{sdkPkg, "internal/tools/browser", true},
		{sdkPkg, ui, true},
		{"platform/gateway", runtimePkg, true},
		{"platform/gateway", "internal/protocol", false},
		{"cmd/mote-gateway", enginePkg, true},
	} {
		graph := map[string][]string{tc.from: {"helper"}, "helper": {tc.to}}
		if tc.from == ui || tc.from == sdkPkg {
			graph[tc.from] = []string{runtimePkg, "helper"}
			graph[runtimePkg] = []string{enginePkg}
		}
		if strings.HasPrefix(tc.from, "platform/") || tc.from == "cmd/mote-gateway" {
			graph = map[string][]string{tc.from: {"platform/helper"}, "platform/helper": {tc.to}}
		}
		got := forbiddenPath(graph, tc.from)
		wantMid := "helper"
		if strings.HasPrefix(tc.from, "platform/") || tc.from == "cmd/mote-gateway" {
			wantMid = "platform/helper"
		}
		if (got != nil) != tc.blocked || (tc.blocked && !slices.Equal(got, []string{tc.from, wantMid, tc.to})) {
			t.Errorf("%s via %s to %s: got %v (blocked=%v)", tc.from, wantMid, tc.to, got, tc.blocked)
		}
	}
	for _, src := range []string{ui, sdkPkg} {
		if got := forbiddenPath(map[string][]string{src: {runtimePkg}, runtimePkg: {enginePkg}}, src); got != nil {
			t.Errorf("valid runtime path for %s: %v", src, got)
		}
	}
}

func checkAPI(pkg string) bool {
	return adapter(pkg) || pkg == enginePkg || pkg == runtimePkg || pkg == sessionBusPkg || pkg == sdkPkg
}

func isRegistryReceiver(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.SelectorExpr:
		return e.Sel.Name == "Registry" || e.Sel.Name == "registry"
	case *ast.CallExpr:
		if sel, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok {
			return sel.Sel.Name == "turnRegistry"
		}
	}
	return false
}

// TestLayerAPI enforces API-level boundaries that package imports alone cannot
// guarantee: Runtime keeps its Engine field unexported, adapters and Engine do
// not register tools or construct providers/registries, and consumers rely on
// storage interfaces rather than concrete SQLite or in-memory store types.
func TestLayerAPI(t *testing.T) {
	fset := token.NewFileSet()
	walkProductionFiles(t, func(rel, pkg, absPath string) error {
		if !checkAPI(pkg) {
			return nil
		}
		file, err := parser.ParseFile(fset, absPath, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		checkLayerAPI(pkg, file, func(pos token.Pos, msg string) {
			t.Errorf("%s: %s", fset.Position(pos), msg)
		})
		return nil
	})
}

func checkRuntimeStruct(file *ast.File, report func(token.Pos, string)) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "Runtime" {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			for _, field := range st.Fields.List {
				for _, name := range field.Names {
					if name.Name == "Engine" {
						report(name.Pos(), "keep Runtime.engine unexported so adapters must use Runtime facade methods")
					}
				}
			}
		}
	}
}

func defaultImportAlias(importPath string) string {
	base := path.Base(importPath)
	if len(base) >= 2 && base[0] == 'v' {
		if _, err := strconv.Atoi(base[1:]); err == nil {
			parent := path.Base(path.Dir(importPath))
			if parent != "." && parent != "/" {
				return parent
			}
		}
	}
	return base
}

func checkLayerAPI(pkg string, file *ast.File, report func(token.Pos, string)) {
	internalImports := map[string]string{}
	externalImports := map[string]bool{}
	for _, imp := range file.Imports {
		name, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			report(imp.Pos(), err.Error())
			continue
		}
		alias := defaultImportAlias(name)
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		if local, ok := strings.CutPrefix(name, modulePrefix); ok {
			if alias == "." {
				report(imp.Pos(), "dot import hides internal API usage")
				continue
			}
			if alias != "_" {
				internalImports[alias] = local
			}
		} else if alias != "_" && alias != "." {
			externalImports[alias] = true
		}
	}
	if pkg == runtimePkg {
		checkRuntimeStruct(file, report)
		ast.Inspect(file, func(node ast.Node) bool {
			sel, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := ast.Unparen(sel.X).(*ast.Ident); ok && internalImports[id.Name] == "internal/store" {
				switch sel.Sel.Name {
				case "SQLiteStore", "MemoryStore":
					report(sel.Pos(), "use a storage interface in runtime, not a concrete store type")
				}
			}
			return true
		})
		return
	}
	forbidRegistryMutation := adapter(pkg) || pkg == enginePkg
	ast.Inspect(file, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		member := sel.Sel.Name
		recv := ast.Unparen(sel.X)
		id, isIdent := recv.(*ast.Ident)
		if isIdent {
			if local, ok := internalImports[id.Name]; ok {
				switch local {
				case "internal/llm":
					switch member {
					case "NewProvider", "OpenAIProvider", "AnthropicProvider", "RetryProvider":
						report(sel.Pos(), "inject providers from Runtime instead of constructing concrete providers")
					}
				case "internal/tools":
					switch member {
					case "NewRegistry", "NewToolSearchTool":
						report(sel.Pos(), "inject the tool registry from Runtime")
					}
				case "internal/store":
					switch member {
					case "SQLiteStore", "MemoryStore", "NewSQLite", "NewWorkspaceSQLite", "NewMemory":
						report(sel.Pos(), "use a storage interface, not a concrete store")
					}
				}
				return true
			}
			if externalImports[id.Name] {
				return true
			}
		}
		if forbidRegistryMutation {
			switch member {
			case "MustRegister", "Register", "ReplaceExtensions", "ReplaceCatalog":
				report(sel.Pos(), "register or mutate tools in the runtime or capability package")
			case "Defer":
				if isRegistryReceiver(recv) {
					report(sel.Pos(), "configure deferred tools in the runtime package")
				}
			}
		}
		return true
	})
}

func TestLayerAPIViolations(t *testing.T) {
	for _, tc := range []struct {
		pkg, body string
		want      int
	}{
		{"internal/transport/httpapi", "_ = db.NewSQLite; _ = x.(*db.SQLiteStore); _ = db.NewMemory(); _ = &db.MemoryStore{}", 4},
		{runtimePkg, "_ = x.(*db.SQLiteStore); _ = x.(*db.MemoryStore); _ = db.NewMemory()", 2},
		{sessionBusPkg, "_ = db.NewWorkspaceSQLite; _ = x.(*db.SQLiteStore)", 2},
		{sdkPkg, "_ = model.NewProvider; _ = &model.OpenAIProvider{}; _ = tools.NewRegistry()", 3},
		{enginePkg, "f := model.NewProvider; _ = &model.AnthropicProvider{}; _ = &model.RetryProvider{}; reg.MustRegister(tool); _ = tools.NewRegistry(); _ = tools.NewToolSearchTool(reg); e.registry.Defer(\"x\"); e.registry.ReplaceExtensions(nil, nil, false)", 8},
		{cliPkg, "rt.Registry.Register(tool); rt.Registry.ReplaceCatalog(nil, nil, nil)", 2},
		{enginePkg, "_ = model.Provider(nil); _ = db.ErrNotFound; sql.Register(\"drv\", nil); gob.Register(struct{}{})", 0},
		{cliPkg, "type custom struct{ Engine string }; var c custom; _ = c.Engine; rt.RunTurn(ctx, in, emit); rt.Fork(ctx, id, msg, title)", 0},
		{sdkPkg, "a.rt.Registry.Register(tool)", 0},
	} {
		src := `package example
import (
 "database/sql"
 "encoding/gob"
 db "` + modulePrefix + `internal/store"
 model "` + modulePrefix + `internal/llm"
 "` + modulePrefix + `internal/tools"
)
func f(){` + tc.body + `}`
		file, err := parser.ParseFile(token.NewFileSet(), "example.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		checkLayerAPI(tc.pkg, file, func(token.Pos, string) { got++ })
		if got != tc.want {
			t.Errorf("%s (%s): got %d violations, want %d", tc.pkg, tc.body, got, tc.want)
		}
	}

	// Verify Runtime.Engine re-export is rejected while unexported engine passes.
	for _, tc := range []struct {
		src  string
		want int
	}{
		{`package runtime; type Runtime struct { Engine *int }`, 1},
		{`package runtime; type Runtime struct { engine *int }; type Other struct { Engine int }`, 0},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "runtime.go", tc.src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		checkLayerAPI(runtimePkg, file, func(token.Pos, string) { got++ })
		if got != tc.want {
			t.Errorf("%s: got %d violations, want %d", tc.src, got, tc.want)
		}
	}
}
