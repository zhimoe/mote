package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
)

// demoProvider simulates an LLM that decides to use `codemode` to chain multiple tools in one turn.
type demoProvider struct {
	step int
}

func (d *demoProvider) Name() string { return "demo-mock" }

func (d *demoProvider) Stream(_ context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	d.step++
	if d.step == 1 {
		tsScript := `
// Step 1: Find Go files under internal/protocol and internal/security
const raw = callTool("glob", { pattern: "internal/{protocol,security}/*.go" });
const files = raw.split("\n").filter((f: string) => f.trim().endsWith(".go"));

// Step 2: Read each file and count lines without dumping raw file contents to LLM context
let totalLines = 0;
const details: Array<{ file: string; lines: number }> = [];
for (const f of files) {
  const text = callTool("read_file", { path: f, start_line: 1, end_line: 2000 });
  const lines = text.split("\n").length;
  totalLines += lines;
  details.push({ file: f, lines: lines });
}

// Step 3: Call a custom MoeJS plugin tool (loaded from examples/plugins/git_guard.js)
const estRaw = callTool("estimate_story_points", {
  files: files.length,
  complexity: "medium"
});

print("Scanned", files.length, "files with", totalLines, "total lines");
return {
  file_count: files.length,
  total_lines: totalLines,
  estimate: JSON.parse(estRaw),
  files: details
};
`
		return llm.Response{
			ToolCalls: []protocol.ToolCall{{
				ID:   "call_codemode_1",
				Name: "codemode",
				Arguments: map[string]any{
					"code":        tsScript,
					"timeout_sec": 15,
				},
			}},
			Usage: protocol.Usage{InputTokens: 250, OutputTokens: 120},
		}, nil
	}

	// Step 2: Summarize the distilled tool result
	summary := "Codemode finished in 1 tool call! All intermediate file reads stayed inside the MoeJS sandbox."
	if onDelta != nil {
		onDelta(llm.Delta{Text: summary})
	}
	return llm.Response{
		Text:       summary,
		StopReason: "end_turn",
		Usage:      protocol.Usage{InputTokens: 320, OutputTokens: 30},
	}, nil
}

func main() {
	ctx := context.Background()
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "getwd: %v\n", err)
		os.Exit(1)
	}

	rt, err := runtime.New(ctx, runtime.Options{
		Workspace:      cwd,
		InMemoryStore:  true,
		ApprovalMode:   "yolo",
		DisableMCP:     true,
		CustomProvider: &demoProvider{},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "runtime init: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		if closeErr := rt.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "close runtime: %v\n", closeErr)
		}
	}()

	// Load the example JS plugin so Codemode can also call plugin-provided tools!
	pluginPath := filepath.Join(cwd, "examples", "plugins", "git_guard.js")
	info := rt.Plugins.LoadFile(pluginPath)
	if info.Error != "" {
		fmt.Fprintf(os.Stderr, "load plugin %s: %s\n", pluginPath, info.Error)
		os.Exit(1)
	}
	fmt.Printf("Loaded MoeJS plugin %q (tools=%v, hooks=%v, commands=%v)\n\n",
		info.Name, info.Tools, info.Hooks, info.Commands)

	trace, err := rt.RunTurn(ctx, runtime.TurnInput{
		SessionID: "codemode-demo",
		Prompt:    "Use codemode to inspect internal/protocol and internal/security and estimate effort.",
	}, func(ev protocol.Event) {
		switch ev.Type {
		case protocol.EventToolCallStart:
			fmt.Printf("▶ [tool_start] %v\n", ev.Payload["tool_name"])
		case protocol.EventToolCallResult:
			fmt.Printf("✓ [tool_result] %v (%vms):\n%s\n\n",
				ev.Payload["tool_name"], ev.Payload["duration_ms"], ev.Payload["content"])
		case protocol.EventTextDelta:
			fmt.Print(ev.Payload["text"])
		case protocol.EventDone:
			fmt.Printf("\n\n[done] steps=%v duration=%vms\n", ev.Payload["steps"], ev.Payload["duration_ms"])
		}
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "RunTurn error: %v\n", err)
		os.Exit(1)
	}

	// Show security audit records proving every inner `callTool` inside Codemode was audited!
	audits, err := rt.Store.ListAudit(ctx, trace.SessionID, 50)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ListAudit error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("\n=== Security Audit Log (%d events) ===\n", len(audits))
	for i := len(audits) - 1; i >= 0; i-- {
		a := audits[i]
		fmt.Printf("  %-10s  %-22s  outcome=%-6s  risk=%s\n", a.Category, a.Action, a.Outcome, a.RiskLevel)
	}
}
