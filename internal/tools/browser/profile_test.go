package browser

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
)

func TestResolveProfileDirCrossPlatform(t *testing.T) {
	// Disabled persistence returns empty string.
	disabled := config.WebToolsConfig{BrowserPersistProfile: false, BrowserProfileDir: "/custom"}
	if got := ResolveProfileDirForOS(disabled, "/data", "darwin", nil, "/Users/alice"); got != "" {
		t.Fatalf("expected empty profile dir when persistence disabled, got %q", got)
	}

	// Default path uses dataDir on macOS.
	persisted := config.WebToolsConfig{BrowserPersistProfile: true}
	if got := ResolveProfileDirForOS(persisted, "/Users/alice/.local/share/mote", "darwin", nil, "/Users/alice"); got != filepath.Join("/Users/alice/.local/share/mote", "browser-profile") {
		t.Fatalf("darwin default profile dir = %q", got)
	}

	// Windows with empty dataDir falls back to LOCALAPPDATA\Mote\browser-profile.
	winEnv := func(k string) string {
		if k == "LOCALAPPDATA" {
			return `C:\Users\alice\AppData\Local`
		}
		return ""
	}
	if got := ResolveProfileDirForOS(persisted, "", "windows", winEnv, `C:\Users\alice`); got != `C:\Users\alice\AppData\Local\Mote\browser-profile` {
		t.Fatalf("windows default profile dir = %q", got)
	}

	// Windows with explicit dataDir places browser-profile inside dataDir.
	if got := ResolveProfileDirForOS(persisted, `D:\MoteData`, "windows", winEnv, `C:\Users\alice`); got != `D:\MoteData\browser-profile` {
		t.Fatalf("windows dataDir profile dir = %q", got)
	}

	// Custom tilde path expands on POSIX and Windows.
	customTilde := config.WebToolsConfig{BrowserPersistProfile: true, BrowserProfileDir: "~/work/chrome-prof"}
	if got := ResolveProfileDirForOS(customTilde, "/ignored", "darwin", nil, "/Users/alice"); got != filepath.Join("/Users/alice", "work", "chrome-prof") {
		t.Fatalf("tilde profile dir = %q", got)
	}
	if got := ResolveProfileDirForOS(customTilde, `D:\ignored`, "windows", winEnv, `C:\Users\alice`); !strings.Contains(got, "chrome-prof") {
		t.Fatalf("windows tilde profile dir = %q", got)
	}
}

func TestBuildArgsAndCloseBoundary(t *testing.T) {
	cfg := config.WebToolsConfig{
		BrowserHeaded:         true,
		BrowserPersistProfile: true,
		BrowserProvider:       "local",
	}
	args, err := BuildBaseArgs("mote-abc", cfg, nil, "/data/browser-profile", true)
	if err != nil {
		t.Fatalf("BuildBaseArgs: %v", err)
	}
	want := []string{"--session", "mote-abc", "--profile", "/data/browser-profile", "--restore", "--headed", "-p", "local", "--args", "--no-sandbox"}
	if !slices.Equal(args, want) {
		t.Fatalf("BuildBaseArgs = %v, want %v", args, want)
	}

	// agent-browser rejects --allowed-domains combined with --profile.
	if _, err := BuildBaseArgs("mote-abc", cfg, []string{"internal.corp"}, "/data/browser-profile", false); err == nil || !strings.Contains(err.Error(), "allowed_domains") {
		t.Fatalf("expected conflict error, got %v", err)
	}

	// Without profile, --allowed-domains works.
	argsAllowed, err := BuildBaseArgs("mote-abc", config.WebToolsConfig{}, []string{"internal.corp", "*.example.com"}, "", false)
	if err != nil {
		t.Fatalf("BuildBaseArgs allowed: %v", err)
	}
	wantAllowed := []string{"--session", "mote-abc", "--allowed-domains", "internal.corp,*.example.com"}
	if !slices.Equal(argsAllowed, wantAllowed) {
		t.Fatalf("BuildBaseArgs allowed = %v, want %v", argsAllowed, wantAllowed)
	}

	// Close args only contain flags accepted by `agent-browser close`.
	closeArgs := BuildCloseArgs("mote-abc", "local")
	if !slices.Equal(closeArgs, []string{"--session", "mote-abc", "-p", "local", "close"}) {
		t.Fatalf("BuildCloseArgs = %v", closeArgs)
	}

	// CDP attach omits --profile, --headed, and --no-sandbox, and pins tab.
	cdpArgs, err := BuildBaseArgs("mote-abc", config.WebToolsConfig{
		BrowserHeaded:         true,
		BrowserPersistProfile: true,
		BrowserCDP:            "9222",
	}, nil, "/data/browser-profile", true)
	if err != nil {
		t.Fatalf("BuildBaseArgs CDP: %v", err)
	}
	wantCDP := []string{"--session", "mote-abc", "--cdp", "9222", "--pin-tab"}
	if !slices.Equal(cdpArgs, wantCDP) {
		t.Fatalf("BuildBaseArgs CDP = %v, want %v", cdpArgs, wantCDP)
	}

	// Auto-connect attach omits --profile, --headed, and --no-sandbox, and pins tab.
	autoArgs, err := BuildBaseArgs("mote-abc", config.WebToolsConfig{
		BrowserHeaded:      true,
		BrowserAutoConnect: true,
	}, nil, "/data/browser-profile", true)
	if err != nil {
		t.Fatalf("BuildBaseArgs auto-connect: %v", err)
	}
	wantAuto := []string{"--session", "mote-abc", "--auto-connect", "--pin-tab"}
	if !slices.Equal(autoArgs, wantAuto) {
		t.Fatalf("BuildBaseArgs auto-connect = %v, want %v", autoArgs, wantAuto)
	}

	// PersistentProfileSessionName is deterministic for the same profile path.
	p1 := PersistentProfileSessionName("/tmp/mote/browser-profile")
	p2 := PersistentProfileSessionName("/tmp/mote/../mote/browser-profile")
	if p1 == "" || p1 != p2 || !strings.HasPrefix(p1, "mote-prof-") {
		t.Fatalf("PersistentProfileSessionName mismatch: %q vs %q", p1, p2)
	}
}

func TestClosePreservesPersistentProfileAndHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	ws := t.TempDir()
	dataDir := t.TempDir()
	profDir := filepath.Join(dataDir, "browser-profile")
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "DevToolsActivePort"), []byte("9222\n/devtools/browser/fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(profDir, "Cookies")
	if err := os.WriteFile(marker, []byte("sso=ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	argsLog := filepath.Join(ws, "args.log")
	bin := filepath.Join(ws, "fake-ab")
	script := "#!/bin/sh\necho \"$@\" >> " + argsLog + "\necho ok\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	var handoffMsg, confirmSummary string
	confirmAllow := false
	reg := tools.NewRegistry()
	mgr := RegisterWithHooks(reg, config.WebToolsConfig{
		BrowserEnabled:        true,
		BrowserBinary:         bin,
		BrowserHeaded:         true,
		BrowserPersistProfile: true,
	}, ws, true, func(context.Context) string { return "sess-1" }, nil, Hooks{
		DataDir: dataDir,
		Handoff: func(_ context.Context, msg string) (string, error) {
			handoffMsg = msg
			return "continued", nil
		},
		Confirm: func(_ context.Context, summary, _ string) (bool, error) {
			confirmSummary = summary
			return confirmAllow, nil
		},
	})
	tool, _ := reg.Get("browser")

	// Handoff action does not call agent-browser and passes instructions to hook.
	if out, err := tool.Execute(t.Context(), map[string]any{"action": "handoff", "value": "请扫码登录"}); err != nil || out != "continued" || handoffMsg != "请扫码登录" {
		t.Fatalf("handoff: out=%q err=%v msg=%q", out, err, handoffMsg)
	}

	// Open creates/uses persistent profile and passes --profile + --headed.
	if _, err := tool.Execute(t.Context(), map[string]any{"action": "open", "url": "https://example.com"}); err != nil {
		t.Fatalf("open: %v", err)
	}

	// High-risk confirm=true denied does not execute click.
	if out, err := tool.Execute(t.Context(), map[string]any{"action": "click", "ref": "@e5", "confirm": true, "reason": "提交审批"}); err != nil || !strings.Contains(out, "denied") || !strings.Contains(confirmSummary, "@e5") {
		t.Fatalf("confirm denied: out=%q err=%v summary=%q", out, err, confirmSummary)
	}

	// Close via tool and manager must NOT remove persistent profile contents.
	if _, err := tool.Execute(t.Context(), map[string]any{"action": "close"}); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := mgr.CloseSession(""); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "sso=ok" {
		t.Fatalf("persistent profile marker lost after close: %q %v", data, err)
	}

	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected open and close invocations, got %q", logged)
	}
	if !strings.Contains(lines[0], "--profile "+canonicalizePath(profDir)+" --restore") || !strings.Contains(lines[0], "--headed") {
		t.Fatalf("open args missing --profile/--restore or --headed: %q", lines[0])
	}
	if strings.Contains(lines[1], "--profile") || strings.Contains(lines[1], "--headed") || !strings.Contains(lines[1], "--pin-tab open") || !strings.HasSuffix(lines[2], "tab close") || !strings.HasSuffix(lines[3], " close") {
		t.Fatalf("close args should not include launch-only flags: %q", lines[1])
	}
}

func TestSecretProfileDirRejected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ws := t.TempDir()
	// LookPath requires an executable extension on Windows. The profile
	// guard must reject this request before trying to run the placeholder.
	bin := filepath.Join(ws, "fake-ab.exe")
	if err := os.WriteFile(bin, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	RegisterWithHooks(reg, config.WebToolsConfig{
		BrowserEnabled:        true,
		BrowserBinary:         bin,
		BrowserPersistProfile: true,
		BrowserProfileDir:     filepath.Join(home, ".config", "mote", "browser-profile"),
	}, ws, true, func(context.Context) string { return "s" }, nil, Hooks{})
	tool, _ := reg.Get("browser")
	if _, err := tool.Execute(t.Context(), map[string]any{"action": "open", "url": "https://example.com"}); err == nil || !strings.Contains(err.Error(), "protected credential directory") {
		t.Fatalf("expected protected directory rejection, got %v", err)
	}
}
