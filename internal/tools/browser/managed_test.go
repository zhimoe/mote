package browser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
)

func TestChromeManagedWorkspaces(t *testing.T) {
	bin := os.Getenv("MOTE_TEST_BROWSER")
	if bin == "" {
		t.Skip("requires isolated agent-browser")
	}
	home, err := os.MkdirTemp("/tmp", "mote-tabs-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<input><button onclick="this.innerText='done'+document.querySelector('input').value">%s</button>`, r.URL.Path)
	}))
	defer srv.Close()
	cfg := config.Config{DataDir: home, Web: config.WebToolsConfig{BrowserMaxSessions: 4, BrowserBinary: bin, BrowserEnabled: true, BrowserPersistProfile: true}}
	start := func() (tools.Tool, *Manager) {
		reg := tools.NewRegistry()
		mgr := RegisterWithHooks(reg, cfg.Web, t.TempDir(), true, func(context.Context) string { return "same-id" }, nil, Hooks{
			DataDir: home, Confirm: func(context.Context, string, string) (bool, error) { return true, nil }, Policy: func(context.Context, map[string]any) (security.Decision, string) { return security.DecisionAllow, "" },
		})
		tool, _ := reg.Get("browser")
		return tool, mgr
	}
	a, ma := start()
	b, mb := start()
	defer ma.CloseSession("")
	defer mb.CloseSession("")
	call := func(tool tools.Tool, args map[string]any, want string) {
		t.Helper()
		out, err := tool.Execute(t.Context(), args)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("%v: %s %v", args, out, err)
		}
	}
	for _, x := range []struct {
		tool tools.Tool
		path string
	}{{a, "/A"}, {b, "/B"}} {
		call(x.tool, map[string]any{"action": "open", "url": srv.URL + x.path, "observe": "snapshot"}, x.path)
	}
	call(a, map[string]any{"action": "open", "session": "extra", "url": srv.URL + "/C", "observe": "auto", "capture": true}, "observation")
	call(a, map[string]any{"action": "flow_steps", "session": "extra"}, "approved URL")
	status, err := Control(t.Context(), cfg, "preview", "")
	if err != nil || len(status.Pages) < 3 {
		t.Fatalf("preview tabs: %v %v", status.Pages, err)
	}
	shot, err := Control(t.Context(), cfg, "preview", status.Pages[0].ID)
	if err != nil || !strings.HasPrefix(shot.JPEG, "/9j/") {
		t.Fatalf("preview screenshot: %v", err)
	}
	call(a, map[string]any{"action": "network"}, "/A")
	if _, err := a.Execute(t.Context(), map[string]any{"action": "open", "session": "tooMany", "url": srv.URL + "/D"}); err == nil || !strings.Contains(err.Error(), "session_limit") {
		t.Fatalf("session limit: %v", err)
	}
	call(a, map[string]any{"action": "tabs"}, `["","extra"]`)
	call(b, map[string]any{"action": "tabs"}, `[""]`)
	if _, err := Control(t.Context(), cfg, "clear", filepath.Join(home, "browser-profile")); err == nil || !strings.Contains(err.Error(), "任务") {
		t.Fatalf("active profile clear: %v", err)
	}
	call(a, map[string]any{"action": "act", "steps": []step{{Action: "fill", Ref: "@e1", Value: "A"}, {Action: "click", Ref: "@e2"}}, "observe": "auto"}, "doneA")
	if err := ma.CloseSession(""); err != nil {
		t.Fatal(err)
	}
	call(b, map[string]any{"action": "click", "ref": "@e2"}, "")
	call(b, map[string]any{"action": "diff"}, "done")
	call(b, map[string]any{"action": "wait", "condition": "text", "value": "done", "observe": "snapshot"}, "done")
	if err := mb.CloseSession(""); err != nil {
		t.Fatal(err)
	}
	if _, err := Control(t.Context(), cfg, "clear", filepath.Join(home, "browser-profile")); err != nil {
		t.Fatal(err)
	}
}

func TestBatchGuards(t *testing.T) {
	for _, action := range []string{"eval", "open", "download", "close", "handoff", "act"} {
		if _, err := parseSteps([]step{{Action: action, Ref: "body"}}); err == nil {
			t.Fatal(action)
		}
	}
	if _, err := parseSteps([]step{{Action: "click", Ref: "body"}, {Action: "fill", Ref: "input"}}); err == nil {
		t.Fatal("navigation before fill")
	}
	var writes int
	run := func(_ context.Context, action string, _ []string) (string, error) {
		if action != "get url" {
			writes++
		}
		return `{"url":"https://example.org"}`, nil
	}
	hooks := Hooks{Policy: func(context.Context, map[string]any) (security.Decision, string) {
		return security.DecisionDeny, "blocked"
	}}
	if _, err := hooks.batch(t.Context(), []step{{Action: "click", Ref: "@e1"}}, nil, run); err == nil || writes != 0 {
		t.Fatal("denied action executed")
	}
	hooks.Policy = func(context.Context, map[string]any) (security.Decision, string) { return security.DecisionAllow, "" }
	hooks.Confirm = func(context.Context, string, string) (bool, error) { return false, nil }
	if _, err := hooks.batch(t.Context(), []step{{Action: "click", Ref: "@e1", Confirm: true}}, nil, run); err == nil || writes != 0 {
		t.Fatal("confirmation bypassed")
	}
}

func TestBrowserDataBoundaries(t *testing.T) {
	got, err := networkSummary(`{"requests":[{"url":"https://example.org/a?token=private#key","headers":{"Cookie":"private"},"method":"POST","status":200}]}`)
	if err != nil || strings.Contains(got, "private") || !strings.Contains(got, "/a") {
		t.Fatalf("%s %v", got, err)
	}
	ws := t.TempDir()
	for _, name := range []string{"../escape", ".env", "a/b", ""} {
		if _, err := stageUpload(ws, name); err == nil {
			t.Fatal(name)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "example.csv"), []byte("demo"), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := stageUpload(ws, "example.csv")
	if err != nil || filepath.Dir(path) == ws {
		t.Fatalf("%s: %v", path, err)
	}
	if err := os.WriteFile(filepath.Join(ws, "DevToolsActivePort"), []byte("1234\n//untrusted/path"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := localEndpoint(ws); err == nil {
		t.Fatal("unsafe endpoint")
	}
}

func TestManagedLeaseAcrossProcesses(t *testing.T) {
	if dir := os.Getenv("MOTE_TEST_LOCK_DIR"); dir != "" {
		p, err := lockProfile(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		defer p.gate.Unlock()
		if ok, err := p.use.TryLock(); ok || err != nil {
			t.Fatalf("exclusive lock available with active task: %v %v", ok, err)
		}
		return
	}
	dir := t.TempDir()
	p, err := lockProfile(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := p.use.TryRLock(); !ok || err != nil {
		t.Fatal(err)
	}
	defer p.use.Unlock()
	p.gate.Unlock()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestManagedLeaseAcrossProcesses$")
	child.Env = append(os.Environ(), "MOTE_TEST_LOCK_DIR="+dir)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
