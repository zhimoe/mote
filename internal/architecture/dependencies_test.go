package architecture

import (
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/zhimoe/mote/"

// Every production package, including leaves and platform-specific packages,
// has an explicit policy. A new import must be reviewed together with this table.
var dependencies = map[string][]string{
	"cmd/mote": {
		"internal/cli",
	},
	"cmd/mote-gateway": {
		"platform/gateway",
	},
	"cmd/mote-server": {
		"internal/cli",
	},
	"examples/codemode": {
		"internal/core/runtime",
		"internal/llm",
		"internal/protocol",
	},
	"internal/cli": {
		"internal/config",
		"internal/core/runtime",
		"internal/mcp",
		"internal/protocol",
		"internal/security",
		"internal/transport/acp",
		"internal/transport/headless",
		"internal/transport/httpapi",
		"internal/transport/rpc",
		"internal/transport/tui",
		"internal/version",
		"internal/workspace",
	},
	"internal/clipboard": {},
	"internal/config":    {},
	"internal/core/engine": {
		"internal/config",
		"internal/llm",
		"internal/protocol",
		"internal/security",
		"internal/store",
		"internal/tools",
		"internal/workspace",
	},
	"internal/core/runtime": {
		"internal/config",
		"internal/core/engine",
		"internal/diff",
		"internal/instructions",
		"internal/llm",
		"internal/mcp",
		"internal/memory",
		"internal/plugins",
		"internal/proc",
		"internal/protocol",
		"internal/runtimeenv",
		"internal/sandbox",
		"internal/security",
		"internal/skills",
		"internal/store",
		"internal/tools",
		"internal/tools/browser",
		"internal/tools/codemode",
		"internal/tools/coding",
		"internal/tools/web",
		"internal/version",
		"internal/workspace",
	},
	"internal/core/sessionbus": {
		"internal/protocol",
		"internal/store",
	},
	"internal/diff": {},
	"internal/instructions": {
		"internal/config",
	},
	"internal/llm": {
		"internal/config",
		"internal/protocol",
	},
	"internal/mcp": {
		"internal/config",
		"internal/proc",
		"internal/protocol",
		"internal/sandbox",
		"internal/security",
		"internal/tools",
		"internal/version",
	},
	"internal/memory": {
		"internal/config",
		"internal/protocol",
		"internal/tools",
	},
	"internal/plugins": {
		"internal/config",
		"internal/proc",
		"internal/protocol",
		"internal/tools",
	},
	"internal/proc":       {},
	"internal/protocol":   {},
	"internal/runtimeenv": {},
	"internal/sandbox": {
		"internal/config",
	},
	"internal/security": {
		"internal/config",
		"internal/protocol",
		"internal/store",
	},
	"internal/skills": {
		"internal/config",
		"internal/protocol",
		"internal/tools",
	},
	"internal/store": {
		"internal/protocol",
	},
	"internal/tools": {
		"internal/protocol",
	},
	"internal/tools/browser": {
		"internal/config",
		"internal/proc",
		"internal/protocol",
		"internal/sandbox",
		"internal/security",
		"internal/tools",
		"internal/tools/web",
		"internal/workspace",
	},
	"internal/tools/codemode": {
		"internal/protocol",
		"internal/tools",
	},
	"internal/tools/coding": {
		"internal/diff",
		"internal/proc",
		"internal/protocol",
		"internal/sandbox",
		"internal/tools",
		"internal/workspace",
	},
	"internal/tools/web": {
		"internal/config",
		"internal/protocol",
		"internal/security",
		"internal/tools",
	},
	"internal/transport/acp": {
		"internal/config",
		"internal/core/runtime",
		"internal/protocol",
		"internal/version",
	},
	"internal/transport/headless": {
		"internal/config",
		"internal/core/runtime",
		"internal/protocol",
	},
	"internal/transport/httpapi": {
		"internal/core/runtime",
		"internal/core/sessionbus",
		"internal/protocol",
		"internal/store",
		"internal/version",
	},
	"internal/transport/rpc": {
		"internal/core/runtime",
		"internal/core/sessionbus",
		"internal/protocol",
		"internal/store",
	},
	"internal/transport/tui": {
		"internal/clipboard",
		"internal/config",
		"internal/core/runtime",
		"internal/protocol",
		"internal/security",
		"internal/tools",
		"internal/version",
		"internal/workspace",
	},
	"internal/version":   {},
	"internal/workspace": {},
	"pkg/mote": {
		"internal/core/runtime",
		"internal/llm",
		"internal/mcp",
		"internal/protocol",
		"internal/tools",
	},
	"platform/gateway": {
		"internal/protocol",
	},
}

var graphPath = flag.String("architecture.dot", "", "write the verified cross-platform import graph to this DOT file")

func walkProductionFiles(t *testing.T, visit func(rel, pkg, absPath string) error) {
	t.Helper()
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || slices.Contains([]string{"node_modules", "dist", "dist-test", "bin", "vendor"}, name)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		pkg := filepath.ToSlash(filepath.Dir(rel))
		return visit(rel, pkg, path)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestImportBoundaries(t *testing.T) {
	seen := map[string]map[string]bool{}
	fset := token.NewFileSet()
	walkProductionFiles(t, func(rel, pkg, path string) error {
		if seen[pkg] == nil {
			seen[pkg] = map[string]bool{}
		}
		allowed, ok := dependencies[pkg]
		if !ok {
			t.Errorf("%s: production package %s has no dependency policy", rel, pkg)
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			dep, local := strings.CutPrefix(name, modulePrefix)
			if !local {
				continue
			}
			seen[pkg][dep] = true
			if !slices.Contains(allowed, dep) {
				t.Errorf("%s:%d: %s imports %s outside its dependency policy (allowed %v)", rel, fset.Position(imp.Pos()).Line, pkg, dep, allowed)
			}
		}
		return nil
	})
	for _, pkg := range slices.Sorted(maps.Keys(dependencies)) {
		allowed := dependencies[pkg]
		if seen[pkg] == nil {
			t.Errorf("stale package policy: %s", pkg)
		}
		for _, dep := range allowed {
			if seen[dep] == nil {
				t.Errorf("%s allows unknown package %s", pkg, dep)
			} else if !seen[pkg][dep] {
				t.Errorf("%s no longer imports %s on any platform, remove unused permission", pkg, dep)
			}
		}
	}
	if *graphPath != "" && !t.Failed() {
		var dot strings.Builder
		dot.WriteString("digraph mote {\n  rankdir=LR;\n")
		for _, pkg := range slices.Sorted(maps.Keys(seen)) {
			fmt.Fprintf(&dot, "  %q;\n", pkg)
			for _, dep := range slices.Sorted(maps.Keys(seen[pkg])) {
				fmt.Fprintf(&dot, "  %q -> %q;\n", pkg, dep)
			}
		}
		dot.WriteString("}\n")
		if err := os.WriteFile(*graphPath, []byte(dot.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Keep hard layering constraints independent of edits to the allowlist.
func TestLayerPolicy(t *testing.T) {
	for _, leaf := range []string{
		"internal/protocol",
		"internal/config",
		"internal/runtimeenv",
		"internal/diff",
		"internal/proc",
		"internal/clipboard",
		"internal/version",
		"internal/workspace",
	} {
		if len(dependencies[leaf]) != 0 {
			t.Errorf("%s must remain a leaf", leaf)
		}
	}
	for _, dep := range dependencies["internal/llm"] {
		if dep != "internal/config" && dep != "internal/protocol" {
			t.Errorf("internal/llm may only depend on config and protocol, got %s", dep)
		}
	}
	for _, dep := range dependencies["internal/memory"] {
		if dep != "internal/config" && dep != "internal/protocol" && dep != "internal/tools" {
			t.Errorf("internal/memory may only depend on config, protocol, and tools, got %s", dep)
		}
	}
	for _, pkg := range slices.Sorted(maps.Keys(dependencies)) {
		for _, dep := range dependencies[pkg] {
			switch {
			case (pkg == "cmd/mote" || pkg == "cmd/mote-server") && dep != cliPkg:
				t.Errorf("%s may only import %s, got %s", pkg, cliPkg, dep)
			case pkg == "cmd/mote-gateway" && dep != "platform/gateway":
				t.Errorf("gateway entry point must not import %s", dep)
			case strings.HasPrefix(dep, "internal/transport/") && pkg != cliPkg:
				t.Errorf("%s must not assemble transport %s", pkg, dep)
			case dep == cliPkg && pkg != "cmd/mote" && pkg != "cmd/mote-server":
				t.Errorf("%s must not import the CLI", pkg)
			case dep == sdkPkg:
				t.Errorf("%s must not depend on the public SDK", pkg)
			case pkg == sdkPkg && (dep == enginePkg || adapter(dep) || strings.HasPrefix(dep, "internal/tools/") || strings.HasPrefix(dep, "platform/") || strings.HasPrefix(dep, "cmd/")):
				t.Errorf("%s must not depend on %s", pkg, dep)
			case (pkg == "internal/tools" || strings.HasPrefix(pkg, "internal/tools/")) && (strings.HasPrefix(dep, "internal/core/") || adapter(dep) || strings.HasPrefix(dep, "platform/") || strings.HasPrefix(dep, "cmd/") || strings.HasPrefix(dep, "pkg/") || isExtensionPkg(dep) || dep == "internal/llm"):
				t.Errorf("%s must remain a capability leaf, imports %s", pkg, dep)
			case pkg == "internal/tools" && strings.HasPrefix(dep, "internal/tools/"):
				t.Errorf("%s must not import concrete tool package %s", pkg, dep)
			case pkg == enginePkg && (strings.HasPrefix(dep, "internal/tools/") || dep == runtimePkg || isExtensionPkg(dep)):
				t.Errorf("engine must not import %s", dep)
			case pkg == runtimePkg && (adapter(dep) || strings.HasPrefix(dep, "platform/") || strings.HasPrefix(dep, "cmd/") || strings.HasPrefix(dep, "pkg/")):
				t.Errorf("runtime must not import %s", dep)
			case strings.HasPrefix(pkg, "platform/") && dep != "internal/protocol" && !strings.HasPrefix(dep, "platform/"):
				t.Errorf("%s must not depend on %s", pkg, dep)
			}
		}
	}
}
