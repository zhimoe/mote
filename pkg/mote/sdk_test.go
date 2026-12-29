package mote_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestExportedAPINoUnnameableInternalTypes type-checks pkg/mote and recursively
// walks every exported function, method, struct field, and aliased type to ensure
// no exported signature or field reaches an internal/* named type that is not
// itself publicly re-exported by pkg/mote.
func TestExportedAPINoUnnameableInternalTypes(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "sdk.go", nil, 0)
	if err != nil {
		t.Fatalf("parse sdk.go: %v", err)
	}
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "source", nil),
	}
	pkg, err := conf.Check("github.com/zhimoe/mote/pkg/mote", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatalf("typecheck pkg/mote: %v", err)
	}

	// Collect all underlying types publicly named (defined or aliased) in pkg/mote.
	publicNamed := make(map[types.Type]string)
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if tn, ok := obj.(*types.TypeName); ok && tn.Exported() {
			publicNamed[types.Unalias(tn.Type())] = name
		}
	}

	visited := make(map[types.Type]bool)
	var walk func(owner string, typ types.Type)
	walk = func(owner string, typ types.Type) {
		if typ == nil {
			return
		}
		typ = types.Unalias(typ)
		if named, ok := typ.(*types.Named); ok {
			if objPkg := named.Obj().Pkg(); objPkg != nil && strings.Contains(objPkg.Path(), "/internal/") {
				if _, ok := publicNamed[named]; !ok {
					t.Errorf("exported API %s exposes unnameable internal type %s.%s (not re-exported by pkg/mote)", owner, objPkg.Path(), named.Obj().Name())
				}
			}
			if visited[named] {
				return
			}
			visited[named] = true
			walk(owner, named.Underlying())
			for i := range named.NumMethods() {
				m := named.Method(i)
				if m.Exported() {
					walk(owner+"."+m.Name(), m.Type())
				}
			}
			return
		}
		switch u := typ.(type) {
		case *types.Pointer:
			walk(owner, u.Elem())
		case *types.Slice:
			walk(owner, u.Elem())
		case *types.Array:
			walk(owner, u.Elem())
		case *types.Map:
			walk(owner+"[key]", u.Key())
			walk(owner+"[val]", u.Elem())
		case *types.Chan:
			walk(owner, u.Elem())
		case *types.Struct:
			for i := range u.NumFields() {
				fld := u.Field(i)
				if fld.Exported() {
					walk(owner+"."+fld.Name(), fld.Type())
				}
			}
		case *types.Interface:
			for i := range u.NumMethods() {
				m := u.Method(i)
				if m.Exported() {
					walk(owner+"."+m.Name(), m.Type())
				}
			}
		case *types.Signature:
			for i := range u.Params().Len() {
				walk(owner+"(param)", u.Params().At(i).Type())
			}
			for i := range u.Results().Len() {
				walk(owner+"(result)", u.Results().At(i).Type())
			}
		}
	}

	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		walk(name, obj.Type())
	}
}

// TestExternalModuleUsage verifies that a separate Go module importing ONLY github.com/zhimoe/mote/pkg/mote
// can implement Provider, register a custom Tool, and run a complete turn.
func TestExternalModuleUsage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping external module build in -short mode")
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	extDir := t.TempDir()

	goMod := "module example.com/extconsumer\n\ngo 1.27.0\n\nrequire github.com/zhimoe/mote v0.0.0\n\nreplace github.com/zhimoe/mote => " + filepath.ToSlash(repoRoot) + "\n"
	if err := os.WriteFile(filepath.Join(extDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	extTest := `package extconsumer

import (
	"context"
	"testing"

	"github.com/zhimoe/mote/pkg/mote"
)

type extProvider struct{ step int }

func (p *extProvider) Name() string { return "ext-mock" }

func (p *extProvider) Stream(_ context.Context, _ mote.ModelRequest, onDelta func(mote.ModelDelta)) (mote.ModelResponse, error) {
	p.step++
	if p.step == 1 {
		return mote.ModelResponse{
			ToolCalls: []mote.ToolCall{{
				ID:        "c1",
				Name:      "ext_echo",
				Arguments: map[string]any{"msg": "ping"},
			}},
		}, nil
	}
	if onDelta != nil {
		onDelta(mote.ModelDelta{Text: "pong"})
	}
	return mote.ModelResponse{Text: "pong", StopReason: "end_turn"}, nil
}

func TestExternalSDKTurn(t *testing.T) {
	ag, err := mote.New(t.Context(), mote.Options{
		Workspace:      t.TempDir(),
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		EnableFiles:    true,
		CustomProvider: &extProvider{},
	})
	if err != nil {
		t.Fatalf("mote.New: %v", err)
	}
	defer ag.Close()

	if err := ag.RegisterTool(&mote.FuncTool{ToolName: "invalid", Risk: "typo"}); err == nil {
		t.Fatal("invalid risk accepted")
	}
	called := false
	ag.RegisterTool(&mote.FuncTool{
		ToolName: "ext_echo",
		ToolDesc: "Echo tool",
		Risk:     mote.RiskRead,
		ExecuteFn: func(_ context.Context, args map[string]any) (string, error) {
			called = true
			return "echo:" + args["msg"].(string), nil
		},
	})

	trace, err := ag.RunTurn(t.Context(), "ext-sess", "say ping", nil, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	ctx := t.Context()
	if s, err := ag.EnsureSession(ctx, "ext-sess", ""); err != nil || s.ID != "ext-sess" {
		t.Fatal(s, err)
	}
	if !ag.Doctor().FilesEnabled || len(ag.MCPStatus()) != 0 {
		t.Fatal("unexpected diagnostics")
	}
	msgs, err := ag.ListMessages(ctx, "ext-sess")
	if err != nil || len(msgs) < 2 {
		t.Fatal(msgs, err)
	}
	if _, err := ag.Fork(ctx, "ext-sess", msgs[0].ID, "fork"); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Rewind(ctx, "ext-sess", msgs[0].ID); err != nil {
		t.Fatal(err)
	}
	sess, err := ag.CreateSession(ctx, "files")
	if err != nil {
		t.Fatal(err)
	}
	if sessions, err := ag.ListSessions(ctx, 10); err != nil || len(sessions) != 3 {
		t.Fatal(sessions, err)
	}
	item, err := ag.Upload(ctx, sess.ID, "sample.txt", []byte("sample"))
	if err != nil {
		t.Fatal(err)
	}
	if items, err := ag.ListArtifacts(ctx, sess.ID); err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	if _, data, err := ag.GetArtifact(ctx, sess.ID, item.ID); err != nil || string(data) != "sample" {
		t.Fatal(err)
	}
	if _, _, err := ag.GetArtifact(ctx, "ext-sess", item.ID); err == nil {
		t.Fatal("foreign artifact")
	}
	if !called || trace.StopReason != "end_turn" || trace.Steps != 2 {
		t.Fatalf("unexpected result: called=%v trace=%+v", called, trace)
	}
}
`
	if err := os.WriteFile(filepath.Join(extDir, "consumer_test.go"), []byte(extTest), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "go", "test", "-mod=mod", "-v", "./...")
	cmd.Dir = extDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("external module test failed: %v\n%s", err, string(out))
	}
}
