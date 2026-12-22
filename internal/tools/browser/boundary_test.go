package browser

import (
	"context"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBrowserBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	ws := t.TempDir()
	bin := filepath.Join(ws, "fake")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nhead -c 400000 /dev/zero | tr '\\000' a"), 0700); err != nil {
		t.Fatal(err)
	}
	// With allowPrivate=false (the default), browser still connects to its local
	// managed Chrome / driver and opens public URLs, while strictly blocking
	// loopback, RFC1918 private, and cloud metadata navigation targets.
	guardedReg := tools.NewRegistry()
	Register(guardedReg, config.WebToolsConfig{BrowserEnabled: true, BrowserBinary: bin}, ws, false, func(context.Context) string { return "s" }, nil)
	guarded, _ := guardedReg.Get("browser")
	for _, privateURL := range []string{
		"http://127.0.0.1:8080/admin",
		"http://localhost:3000/",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.168.1.1/",
	} {
		if _, err := guarded.Execute(t.Context(), map[string]any{"action": "open", "url": privateURL}); err == nil {
			t.Errorf("expected private/loopback URL %q to be blocked when allowPrivate=false", privateURL)
		}
	}
	if _, err := guarded.Execute(t.Context(), map[string]any{"action": "open", "url": "https://example.org"}); err != nil {
		t.Fatalf("public URL open should work with allowPrivate=false: %v", err)
	}
	if _, err := guarded.Execute(t.Context(), map[string]any{"action": "screenshot", "value": "../bad.png"}); err == nil {
		t.Error("outside screenshot")
	}
	if out, err := guarded.Execute(t.Context(), map[string]any{"action": "snapshot"}); err != nil || len(out) > 300000 {
		t.Error("output limit", len(out), err)
	}
}
