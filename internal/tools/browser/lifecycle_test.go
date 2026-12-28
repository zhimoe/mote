package browser

import (
	"context"
	"errors"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/tools"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestChrome(t *testing.T) {
	bin := os.Getenv("MOTE_TEST_BROWSER")
	if bin == "" {
		t.Skip("set MOTE_TEST_BROWSER to an isolated agent-browser binary")
	}
	home, err := os.MkdirTemp("/tmp", "mote-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	dir := home
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", home)
	sb := sandbox.New(dir, config.SandboxConfig{Mode: "workspace-write", Require: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/page", 302)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<p>mote-fixture</p>"))
	}))
	defer srv.Close()
	reg := tools.NewRegistry()
	mgr := Register(reg, config.WebToolsConfig{BrowserEnabled: true, BrowserBinary: bin}, dir, true, func(context.Context) string { return "test" }, sb)
	tool, _ := reg.Get("browser")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	call := func(action string) string {
		out, err := tool.Execute(ctx, map[string]any{"action": action, "url": srv.URL, "value": "test.png"})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		return out
	}
	defer func() {
		if err := mgr.CloseSession(""); err != nil {
			t.Error(err)
		}
	}()
	call("open")
	if !strings.Contains(call("get_text"), "mote-fixture") {
		t.Error("redirect lost")
	}
	call("screenshot")
	if b, err := os.ReadFile(filepath.Join(dir, "test.png")); err != nil || !strings.HasPrefix(string(b), "\x89PNG") {
		t.Fatal("invalid screenshot", err)
	}
}

func TestChromePersistentProfileRoundTrip(t *testing.T) {
	bin := os.Getenv("MOTE_TEST_BROWSER")
	if bin == "" {
		t.Skip("set MOTE_TEST_BROWSER to an isolated agent-browser binary")
	}
	root, err := os.MkdirTemp("/tmp", "mote-prof-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	home := filepath.Join(root, "home")
	ws := filepath.Join(root, "ws")
	dataDir := filepath.Join(root, "data")
	for _, d := range []string{home, ws, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", root)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{
				Name:     "mote_sso",
				Value:    "employee-token-12345",
				Path:     "/",
				MaxAge:   86400,
				HttpOnly: true,
			})
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<script>localStorage.setItem("mote_user", "alice");</script><p>logged-in</p>`))
		default:
			w.Header().Set("Content-Type", "text/html")
			cval := "missing"
			if c, err := r.Cookie("mote_sso"); err == nil {
				cval = c.Value
			}
			_, _ = w.Write([]byte(`<p id="cookie">` + cval + `</p><p id="ls"></p><script>document.getElementById("ls").textContent = localStorage.getItem("mote_user") || "missing";</script>`))
		}
	}))
	defer srv.Close()

	sb := sandbox.New(ws, config.SandboxConfig{Mode: "workspace-write", Require: true})
	cfg := config.WebToolsConfig{
		BrowserEnabled:        true,
		BrowserBinary:         bin,
		BrowserPersistProfile: true,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	// Run 1: login, set persistent cookie + localStorage, close Chrome cleanly.
	reg1 := tools.NewRegistry()
	mgr1 := RegisterWithHooks(reg1, cfg, ws, true, func(context.Context) string { return "run-1" }, sb, Hooks{DataDir: dataDir})
	tool1, _ := reg1.Get("browser")
	if _, err := tool1.Execute(ctx, map[string]any{"action": "open", "url": srv.URL + "/login"}); err != nil {
		t.Fatalf("run1 open: %v", err)
	}
	if _, err := tool1.Execute(ctx, map[string]any{"action": "wait", "value": "500"}); err != nil {
		t.Fatalf("run1 wait: %v", err)
	}
	if err := mgr1.CloseSession(""); err != nil {
		t.Fatalf("run1 close: %v", err)
	}

	// Wait until the closed Chrome session creates its profile directory instead of sleeping blindly.
	profDir := filepath.Join(dataDir, "browser-profile")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(profDir); statErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Run 2: brand new registry/manager/session name reusing the same browser-profile dir.
	reg2 := tools.NewRegistry()
	mgr2 := RegisterWithHooks(reg2, cfg, ws, true, func(context.Context) string { return "run-2" }, sb, Hooks{DataDir: dataDir})
	defer func() { _ = mgr2.CloseSession("") }()
	tool2, _ := reg2.Get("browser")
	if _, err := tool2.Execute(ctx, map[string]any{"action": "open", "url": srv.URL + "/check"}); err != nil {
		t.Fatalf("run2 open: %v", err)
	}
	txt, err := tool2.Execute(ctx, map[string]any{"action": "get_text"})
	if err != nil {
		t.Fatalf("run2 get_text: %v", err)
	}
	if !strings.Contains(txt, "employee-token-12345") || !strings.Contains(txt, "alice") {
		t.Fatalf("expected persisted cookie & localStorage after close/reopen, got: %q", txt)
	}
	if _, err := os.Stat(profDir); err != nil {
		t.Fatalf("expected profile dir to remain on disk: %v", err)
	}
}

func TestProcessErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX helper")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "helper")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncase $4 in close) echo closed >> log;; snapshot) exec sleep 10;; *) exit 3;; esac\n"), 0700); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	mgr := Register(reg, config.WebToolsConfig{BrowserEnabled: true, BrowserBinary: bin}, dir, true, func(context.Context) string { return "test" }, nil)
	tool, _ := reg.Get("browser")
	if _, err := tool.Execute(t.Context(), map[string]any{"action": "back"}); err == nil {
		t.Fatal("lost exit error")
	}
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		if errors.Is(want, context.Canceled) {
			cancel()
		}
		_, err := tool.Execute(ctx, map[string]any{"action": "snapshot"})
		cancel()
		if !errors.Is(err, want) {
			t.Errorf("expected %v, got %v", want, err)
		}
	}
	if err := mgr.CloseSession("test"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "log")); err != nil || string(b) != "closed\n" {
		t.Fatal("close missing", err)
	}
}
