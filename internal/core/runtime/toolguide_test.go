package runtime

import (
	"github.com/zhimoe/mote/internal/tools"
	"strings"
	"testing"
)

func TestGuideSearchAvailability(t *testing.T) {
	reg := tools.NewRegistry()
	reg.MustRegister(&tools.FuncTool{ToolName: "read", ToolDesc: "read", PromptSnippet: "Read a file"})
	r := Runtime{Registry: reg}
	check := func(want bool) {
		t.Helper()
		var b strings.Builder
		r.writeToolGuide(&b)
		if strings.Contains(b.String(), "tool_search") != want || !strings.Contains(b.String(), "Read a file") {
			t.Fatal(b.String())
		}
	}
	check(false)
	reg.MustRegister(&tools.FuncTool{ToolName: "tool_search", ToolDesc: "search"})
	check(true)
	reg.Defer("tool_search")
	check(false)
}
