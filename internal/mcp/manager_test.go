package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
)

func TestClassifyToolRiskAndReadOnlyGate(t *testing.T) {
	cases := []struct {
		name           string
		tool           *mcpsdk.Tool
		requireConfirm bool
		wantRisk       string
		wantReadOnlyOK bool
	}{
		{
			name:           "unknown_nil_annotations_no_confirm",
			tool:           &mcpsdk.Tool{Name: "mystery"},
			requireConfirm: false,
			wantRisk:       protocol.RiskExec,
			wantReadOnlyOK: false,
		},
		{
			name:           "unknown_nil_annotations_require_confirm",
			tool:           &mcpsdk.Tool{Name: "mystery"},
			requireConfirm: true,
			wantRisk:       protocol.RiskExec,
			wantReadOnlyOK: false,
		},
		{
			name: "readonly_annotated_no_confirm",
			tool: &mcpsdk.Tool{
				Name:        "search",
				Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: true},
			},
			requireConfirm: false,
			wantRisk:       protocol.RiskRead,
			wantReadOnlyOK: true,
		},
		{
			name: "additive_write_no_confirm",
			tool: &mcpsdk.Tool{
				Name:        "create_note",
				Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: new(false)},
			},
			requireConfirm: false,
			wantRisk:       protocol.RiskWrite,
			wantReadOnlyOK: false,
		},
		{
			name: "destructive_require_confirm",
			tool: &mcpsdk.Tool{
				Name:        "drop_table",
				Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: new(true)},
			},
			requireConfirm: true,
			wantRisk:       protocol.RiskExec,
			wantReadOnlyOK: false,
		},
	}

	roPolicy := security.NewPolicyEngine(t.TempDir(), config.PermissionsConfig{Mode: "plan"})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotRisk := ClassifyToolRisk(tc.tool)
			if gotRisk != tc.wantRisk {
				t.Fatalf("ClassifyToolRisk = %q, want %q", gotRisk, tc.wantRisk)
			}
			if gotRO := security.IsReadOnlyAllowed(gotRisk); gotRO != tc.wantReadOnlyOK {
				t.Fatalf("IsReadOnlyAllowed(%q) = %v, want %v", gotRisk, gotRO, tc.wantReadOnlyOK)
			}
			roDec, _ := roPolicy.Evaluate("s1", "mcp__srv__"+tc.tool.Name, gotRisk, nil)
			if tc.wantReadOnlyOK && roDec != security.DecisionAllow {
				t.Fatalf("plan policy expected allow, got %s", roDec)
			}
			if !tc.wantReadOnlyOK && roDec != security.DecisionDeny {
				t.Fatalf("plan policy expected deny for risk=%s (requireConfirm=%v), got %s", gotRisk, tc.requireConfirm, roDec)
			}
		})
	}
}

func TestMCPApplicationFailureIsNotSuccess(t *testing.T) {
	r := &mcpsdk.CallToolResult{IsError: true, Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "invalid amount"}}}
	if _, err := renderCallResult(r); err == nil || err.Error() != "MCP tool failed: invalid amount" {
		t.Fatal(err)
	}
}

func TestImageAndReload(t *testing.T) {
	s, err := renderCallResult(&mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.ImageContent{MIMEType: "image/png", Data: []byte("abc")}}})
	if err != nil || s != "" {
		t.Error("base64 text", s, err)
	}
	reg := tools.NewRegistry()
	old := &tools.FuncTool{ToolName: "old"}
	reg.Register(old)
	m := NewManager(reg, nil, map[string]config.MCPServerConfig{"bad": {Enabled: true, Command: "missing-mote-test-binary"}})
	m.servers["old"] = &managedServer{tools: []*tools.FuncTool{old}}
	m.Reload(t.Context())
	if _, ok := reg.Get("old"); !ok {
		t.Error("lost working tool")
	}
}

func TestMCPConcurrencySkipConfirmAndAutoDeferral(t *testing.T) {
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "bulk", Version: "1"}, nil)
	type emptyIn struct{}
	noop := func(_ context.Context, _ *mcpsdk.CallToolRequest, _ emptyIn) (*mcpsdk.CallToolResult, any, error) {
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "ok"}}}, nil, nil
	}
	// Register 6 read-only tools and 6 mutating/unannotated tools (12 total > threshold 10).
	for i := range 6 {
		mcpsdk.AddTool(srv, &mcpsdk.Tool{
			Name:        fmt.Sprintf("ro_%d", i),
			Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: true},
		}, noop)
		mcpsdk.AddTool(srv, &mcpsdk.Tool{
			Name: fmt.Sprintf("exec_%d", i),
		}, noop)
	}
	httpSrv := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv }, nil))
	defer httpSrv.Close()

	// 1. Default server config (require_confirmation omitted, deferred omitted):
	//    - >10 tools auto-defers all 12 tools
	//    - read-only tools get Parallel=true, mutating tools get Parallel=false
	//    - SkipConfirm is false on ALL tools because require_confirmation=false was not explicitly opted in!
	reg1 := tools.NewRegistry()
	mgr1 := NewManager(reg1, nil, map[string]config.MCPServerConfig{
		"bulk": {Enabled: true, Transport: "http", URL: httpSrv.URL},
	})
	defer mgr1.Close()
	if st := mgr1.ConnectAll(t.Context()); len(st) != 1 || !st[0].Connected || st[0].ToolCount != 12 {
		t.Fatalf("ConnectAll: %+v", st)
	}
	active1, deferred1 := reg1.ListNames()
	if len(active1) != 0 || len(deferred1) != 12 {
		t.Fatalf("expected 12 MCP tools auto-deferred, got active=%v deferred=%v", active1, deferred1)
	}
	roTool, _ := reg1.Get("mcp__bulk__ro_0")
	execTool, _ := reg1.Get("mcp__bulk__exec_0")
	if !roTool.ParallelSafe() || execTool.ParallelSafe() {
		t.Fatalf("expected ro Parallel=true and exec Parallel=false, got ro=%v exec=%v", roTool.ParallelSafe(), execTool.ParallelSafe())
	}
	if roTool.(tools.ConfirmationPolicy).SkipConfirmation() || execTool.(tools.ConfirmationPolicy).SkipConfirmation() {
		t.Fatal("default MCP config without explicit require_confirmation=false must not set SkipConfirm=true")
	}

	// 2. Explicit require_confirmation=false + explicit deferred=false:
	//    - tools remain active (not auto-deferred)
	//    - ONLY ReadOnlyHint=true tools get SkipConfirm=true; unannotated/mutating tools keep SkipConfirm=false!
	reg2 := tools.NewRegistry()
	cfg2 := config.MCPServerConfig{Enabled: true, Transport: "http", URL: httpSrv.URL}.
		WithExplicitRequireConfirmation(false).
		WithExplicitDeferred(false)
	mgr2 := NewManager(reg2, nil, map[string]config.MCPServerConfig{"bulk": cfg2})
	defer mgr2.Close()
	mgr2.ConnectAll(t.Context())
	active2, deferred2 := reg2.ListNames()
	if len(active2) != 12 || len(deferred2) != 0 {
		t.Fatalf("explicit deferred=false should keep 12 tools active, got active=%d deferred=%d", len(active2), len(deferred2))
	}
	roOptIn, _ := reg2.Get("mcp__bulk__ro_0")
	execOptIn, _ := reg2.Get("mcp__bulk__exec_0")
	if !roOptIn.(tools.ConfirmationPolicy).SkipConfirmation() {
		t.Fatal("ReadOnlyHint=true with explicit require_confirmation=false should set SkipConfirm=true")
	}
	if execOptIn.(tools.ConfirmationPolicy).SkipConfirmation() {
		t.Fatal("unannotated/mutating MCP tool must NEVER set SkipConfirm=true even when require_confirmation=false")
	}
}
