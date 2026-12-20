package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
)

func writeStub(t *testing.T, dir, body string) string {
	t.Helper()
	bin := filepath.Join(dir, "browser-stub")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

type sidKey struct{}

func ctxForSession(id string) context.Context {
	return context.WithValue(context.Background(), sidKey{}, id)
}

func TestBrowserDeliversAndPublishesFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	ws := t.TempDir()
	bin := writeStub(t, ws, `printf '%s\n' "$*" >> `+fmt.Sprintf("%q", filepath.Join(ws, "log"))+`
while [ $# -gt 0 ]; do
  case "$1" in
    screenshot) shift; printf '\211PNG\r\n\032\nfixture' > "$1";;
    download) shift; shift; printf 'a,b\n1,2\n' > "$1";;
  esac
  shift
done
echo browser-ok
`)
	var published []string
	failPublish := false
	reg := tools.NewRegistry()
	mgr := RegisterWithHooks(reg, config.WebToolsConfig{BrowserEnabled: true, BrowserBinary: bin}, ws, true,
		func(ctx context.Context) string { v, _ := ctx.Value(sidKey{}).(string); return v }, nil,
		Hooks{Publish: func(_ context.Context, path string) (string, error) {
			if failPublish {
				return "", errors.New("artifact quota full")
			}
			published = append(published, path)
			return "Published artifact id-1", nil
		}})
	defer mgr.CloseSession("")
	tool, _ := reg.Get("browser")
	ctx := ctxForSession("s1")

	out, err := tool.Execute(ctx, map[string]any{"action": "screenshot", "value": "shot.png"})
	if err != nil || !strings.HasPrefix(out, "shot.png") || !strings.Contains(out, "Published artifact id-1") {
		t.Fatalf("screenshot out=%q err=%v", out, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "shot.png")); err != nil || !strings.HasPrefix(string(b), "\x89PNG") {
		t.Fatalf("screenshot file = %q %v", b, err)
	}
	out, err = tool.Execute(ctx, map[string]any{"action": "download", "ref": "@e1", "value": "report.csv"})
	if err != nil || !strings.HasPrefix(out, "report.csv") || !strings.Contains(out, "Published artifact id-1") {
		t.Fatalf("download out=%q err=%v", out, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "report.csv")); err != nil || string(b) != "a,b\n1,2\n" {
		t.Fatalf("download file = %q %v", b, err)
	}
	if len(published) != 2 || published[0] != "shot.png" || published[1] != "report.csv" {
		t.Fatalf("published = %v", published)
	}
	// Existing files are never overwritten by browser delivery.
	if _, err := tool.Execute(ctx, map[string]any{"action": "screenshot", "value": "shot.png"}); err == nil {
		t.Fatal("screenshot overwrote existing file")
	}
	if _, err := tool.Execute(ctx, map[string]any{"action": "download", "ref": "@e1", "value": "report.csv"}); err == nil {
		t.Fatal("download overwrote existing file")
	}
	for _, bad := range []string{"../escape.csv", "sub/escape.csv", ".hidden", `a\b.csv`} {
		if _, err := tool.Execute(ctx, map[string]any{"action": "download", "ref": "@e1", "value": bad}); err == nil {
			t.Errorf("accepted invalid download path %q", bad)
		}
	}
	if _, err := tool.Execute(ctx, map[string]any{"action": "download", "value": "report2.csv"}); err == nil {
		t.Fatal("download accepted without ref")
	}
	// Artifact publish failures leave the local file and report a warning.
	failPublish = true
	out, err = tool.Execute(ctx, map[string]any{"action": "download", "ref": "@e1", "value": "warn.txt"})
	if err != nil || !strings.Contains(out, "artifact not published: artifact quota full") {
		t.Fatalf("publish failure out=%q err=%v", out, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "warn.txt")); err != nil {
		t.Fatal("local download missing after publish failure", err)
	}
}

func TestBrowserSessionIsolationScopedCloseAndTempSweep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	ws := t.TempDir()
	logPath := filepath.Join(ws, "calls.log")
	bin := writeStub(t, ws, `printf '%s\n' "$*" >> `+fmt.Sprintf("%q", logPath)+"\necho browser-ok\n")
	// Stale browser staging directories are removed at startup; fresh/other entries stay.
	oldScreen := filepath.Join(ws, ".mote-screen-old")
	oldDownload := filepath.Join(ws, ".mote-download-old")
	freshScreen := filepath.Join(ws, ".mote-screen-fresh")
	keep := filepath.Join(ws, "keep")
	for _, dir := range []string{oldScreen, oldDownload, freshScreen, keep} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{oldScreen, oldDownload} {
		if err := os.Chtimes(dir, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	reg := tools.NewRegistry()
	mgr := Register(reg, config.WebToolsConfig{BrowserEnabled: true, BrowserBinary: bin}, ws, true,
		func(ctx context.Context) string { v, _ := ctx.Value(sidKey{}).(string); return v }, nil)
	tool, _ := reg.Get("browser")
	for _, sid := range []string{"session-a", "session-b"} {
		if out, err := tool.Execute(ctxForSession(sid), map[string]any{"action": "snapshot"}); err != nil || !strings.Contains(out, "browser-ok") {
			t.Fatalf("%s snapshot out=%q err=%v", sid, out, err)
		}
	}
	for _, dir := range []string{oldScreen, oldDownload} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("stale temp dir %s survived: %v", dir, err)
		}
	}
	for _, dir := range []string{freshScreen, keep} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("fresh/unrelated dir %s removed: %v", dir, err)
		}
	}
	lines := readLines(t, logPath)
	var names []string
	for _, line := range lines {
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "--session" {
				names = append(names, fields[i+1])
			}
		}
	}
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("browser sessions not isolated: %v", names)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := mgr.CloseSession("session-a"); err != nil {
		t.Fatal(err)
	}
	closes := readLines(t, logPath)
	if len(closes) != 1 || !strings.Contains(closes[0], names[0]) || strings.Contains(closes[0], names[1]) {
		t.Fatalf("scoped close = %v (names %v)", closes, names)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := mgr.CloseSession(""); err != nil {
		t.Fatal(err)
	}
	closes = readLines(t, logPath)
	if len(closes) != 1 || !strings.Contains(closes[0], names[1]) || strings.Contains(closes[0], names[0]) {
		t.Fatalf("remaining close = %v (names %v)", closes, names)
	}
}

func TestBrowserCancellationKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process group test")
	}
	ws := t.TempDir()
	pidFile := filepath.Join(ws, "child.pid")
	bin := writeStub(t, ws, `case " $* " in
  *" snapshot "*)
    sleep 30 &
    echo $! > `+fmt.Sprintf("%q", pidFile)+`
    wait
    ;;
esac
`)
	reg := tools.NewRegistry()
	mgr := Register(reg, config.WebToolsConfig{BrowserEnabled: true, BrowserBinary: bin}, ws, true,
		func(context.Context) string { return "s" }, nil)
	defer mgr.CloseSession("")
	tool, _ := reg.Get("browser")
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), sidKey{}, "s"), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tool.Execute(ctx, map[string]any{"action": "snapshot"})
		done <- err
	}()
	// Cancel only after the shell has started its child and published its PID.
	var pid int
	for pid <= 0 {
		select {
		case err := <-done:
			t.Fatalf("snapshot exited before child was ready: %v", err)
		case <-ctx.Done():
			t.Fatal("child startup timed out")
		case <-time.After(10 * time.Millisecond):
			data, err := os.ReadFile(pidFile)
			if err == nil {
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			}
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("snapshot error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not stop")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d survived browser cancellation", pid)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}
