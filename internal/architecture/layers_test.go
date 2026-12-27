package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	enginePkg  = "internal/core/engine"
	runtimePkg = "internal/core/runtime"
	cliPkg     = "internal/cli"
)

func adapter(pkg string) bool {
	return strings.HasPrefix(pkg, "internal/transport/") || pkg == cliPkg
}

// The allowlist describes individual edges. These invariants apply even
// when a new intermediate package has been added to that list.
func forbiddenDependency(source, dep string) bool {
	upper := adapter(dep) || strings.HasPrefix(dep, "cmd/") || strings.HasPrefix(dep, "platform/") || strings.HasPrefix(dep, "pkg/")
	concrete := strings.HasPrefix(dep, "internal/tools/")
	extension := dep == "internal/mcp" || dep == "internal/plugins" || dep == "internal/skills" || dep == "internal/memory"
	switch {
	case source == cliPkg:
		return dep == enginePkg || dep == "internal/llm" || concrete || (upper && !adapter(dep))
	case adapter(source):
		return dep == enginePkg || dep == "internal/llm" || concrete || upper || extension
	case source == runtimePkg:
		return upper
	case source == enginePkg:
		return upper || concrete || extension || dep == runtimePkg
	case strings.HasPrefix(source, "internal/tools/"):
		return upper || strings.HasPrefix(dep, "internal/core/") || dep == "internal/mcp" || dep == "internal/plugins" || dep == "internal/llm"
	case strings.HasPrefix(source, "internal/"):
		return upper || dep == runtimePkg || dep == enginePkg
	}
	return false
}

// A transport may reach the loop and its capabilities only through Runtime.
// Stop at that boundary, not at the first helper: a second path that bypasses
// Runtime must still fail even when another path is legitimate.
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
			if adapter(source) && dep == runtimePkg {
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
	for pkg := range dependencies {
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
		{ui, enginePkg, true}, {ui, "internal/llm", true}, {ui, "internal/transport/rpc", true},
		{enginePkg, "internal/tools/browser", true}, {enginePkg, "internal/tools", false},
		{runtimePkg, ui, true}, {"internal/tools/web", enginePkg, true},
		{"internal/store", runtimePkg, true}, {cliPkg, enginePkg, true},
	} {
		graph := map[string][]string{tc.from: {"helper"}, "helper": {tc.to}}
		if tc.from == ui {
			graph[ui] = []string{runtimePkg, "helper"}
			graph[runtimePkg] = []string{enginePkg}
		}
		got := forbiddenPath(graph, tc.from)
		if (got != nil) != tc.blocked || (tc.blocked && !slices.Equal(got, []string{tc.from, "helper", tc.to})) {
			t.Errorf("%s via helper to %s: got %v", tc.from, tc.to, got)
		}
	}
	if got := forbiddenPath(map[string][]string{ui: {runtimePkg}, runtimePkg: {enginePkg}}, ui); got != nil {
		t.Errorf("valid runtime path: %v", got)
	}
}

func checkSelectors(pkg string) bool { return adapter(pkg) || pkg == enginePkg }

// Imports alone cannot detect rt.Engine or a method value captured for later
// execution. Reserve these selectors in adapters and in the execution loop.
func checkLayerAPI(pkg string, file *ast.File, report func(token.Pos, string)) {
	imports := map[string]string{}
	for _, imp := range file.Imports {
		name, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			report(imp.Pos(), err.Error())
			continue
		}
		if !strings.HasPrefix(name, modulePrefix) {
			continue
		}
		alias := path.Base(name)
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		if alias == "." {
			report(imp.Pos(), "dot import hides internal API usage")
		}
		imports[alias] = strings.TrimPrefix(name, modulePrefix)
	}
	ast.Inspect(file, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		member := sel.Sel.Name
		if adapter(pkg) && member == "Engine" {
			report(sel.Pos(), "use Runtime operations instead of accessing Engine")
		}
		if member == "MustRegister" || member == "Register" {
			report(sel.Pos(), "register tools in the runtime or capability package")
		}
		id, ok := ast.Unparen(sel.X).(*ast.Ident)
		if !ok {
			return true
		}
		switch imports[id.Name] {
		case "internal/llm":
			if member == "NewProvider" {
				report(sel.Pos(), "inject providers from Runtime")
			}
		case "internal/tools":
			if member == "NewRegistry" {
				report(sel.Pos(), "inject the tool registry from Runtime")
			}
		case "internal/store":
			switch member {
			case "SQLiteStore", "MemoryStore", "NewSQLite", "NewWorkspaceSQLite", "NewMemory":
				report(sel.Pos(), "use a storage interface, not a concrete store")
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
		{cliPkg, "f := rt.Engine.Fork; e := rt.Engine", 2},
		{"internal/transport/httpapi", "_ = db.NewSQLite; _ = x.(*db.SQLiteStore)", 2},
		{enginePkg, "f := model.NewProvider; reg.MustRegister(tool); _ = tools.NewRegistry()", 3},
		{enginePkg, "_ = model.Provider(nil); _ = db.ErrNotFound", 0},
		{cliPkg, "rt.RunTurn(ctx,in,emit); rt.Fork(ctx,id,msg,title)", 0},
	} {
		src := `package example
import (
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
			t.Errorf("%s: got %d violations, want %d", tc.body, got, tc.want)
		}
	}
}
