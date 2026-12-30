package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zhimoe/mote/internal/config"
)

func TestNativeBoundary(t *testing.T) {
	ws := t.TempDir()
	defaults := config.Default().Sandbox
	if defaults.Mode != "workspace-write" || !defaults.Require {
		t.Fatal("unsafe defaults")
	}
	s := New(ws, defaults)
	if runtime.GOOS == "windows" {
		if st := s.Detect(); st.Backend != "none" || st.Available {
			t.Fatalf("expected windows backend=none available=false, got %+v", st)
		}
		if _, err := s.Command(t.Context(), "cmd", "/c", "echo ok"); err != nil {
			t.Fatalf("expected windows without NoNetwork to degrade gracefully (aligned with Pi): %v", err)
		}
		s.Cfg.NoNetwork = true
		if _, err := s.Command(t.Context(), "cmd", "/c", "echo unsafe"); err == nil {
			t.Fatal("expected windows NoNetwork=true to reject")
		}
		return
	}
	if !s.Detect().Available && os.Getenv("MOTE_REQUIRE_NATIVE") == "" {
		t.Skip("backend unavailable")
	}
	if st := s.Probe(); !st.Available {
		t.Fatal(st)
	}
	alias := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(ws, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", alias)
	if err := os.Mkdir(filepath.Join(ws, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".ssh", "fixture"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	run := func(script string, ok bool) {
		t.Helper()
		cmd, err := s.Command(t.Context(), "/bin/sh", "-c", script, "sh", outside)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Dir = ws
		if data, err := cmd.CombinedOutput(); (err == nil) != ok {
			t.Errorf("%s: %v %s", script, err, data)
		}
	}
	run("echo yes > inside", true)
	run("cat .ssh/fixture", false)
	run("echo no > .ssh/fixture", false)
	run("cat .git/config", true)
	run("echo no >> .git/config", false)
	run("echo no > .git/hooks/pre-commit", false)
	run("echo ok > .git/index.lock", true)
	if runtime.GOOS == "linux" {
		s.Cfg.NoNetwork = true
		netns, err := os.Readlink("/proc/self/ns/net")
		if err != nil {
			t.Fatal(err)
		}
		run("test \"$(readlink /proc/self/ns/net)\" != '"+netns+"' && test \"$(ulimit -n)\" = 1024", true)
	}
	run("echo no > \"$1\"", false)
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatal("wrote outside workspace")
	}
	// System /tmp is writable in workspace-write mode (matching bwrap tmpfs and macOS Seatbelt).
	tmpProbe := fmt.Sprintf("/tmp/mote-seatbelt-probe-%d", os.Getpid())
	defer os.Remove(tmpProbe)
	run("echo ok > "+tmpProbe+" && rm -f "+tmpProbe, true)

	s.Cfg.Mode = "read-only"
	run("cat inside", true)
	run("echo no > inside", false)
	if runtime.GOOS == "darwin" {
		run("echo no > "+tmpProbe, false)
	}
}

func TestNativeWorkspaceWriteTmpAndGoCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no native OS sandbox on windows")
	}
	ws := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "runtime", "cache")
	outside := filepath.Join(t.TempDir(), "outside")
	t.Setenv("TMPDIR", filepath.Dir(outside))
	t.Setenv("GOCACHE", "")
	t.Setenv("GOTMPDIR", "")

	s := New(ws, config.Default().Sandbox)
	if !s.Detect().Available && os.Getenv("MOTE_REQUIRE_NATIVE") == "" {
		t.Skip("backend unavailable")
	}
	s.SetRuntimeEnv(nil, nil, []string{cacheDir}, nil)

	cmd, err := s.Command(t.Context(), "/bin/sh", "-c",
		`f="$(mktemp "$TMPDIR/mote-sb-XXXXXX")" && echo ok > "$f" && rm -f "$f" && echo ok > "$GOCACHE/probe" && rm -f "$GOCACHE/probe"`)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Dir = ws
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("expected TMPDIR and GOCACHE writable under workspace-write sandbox: %v (%s)", err, out)
	}

	// Writing to the host outside dir remains blocked.
	denyCmd, err := s.Command(t.Context(), "/bin/sh", "-c", `echo no > "$1"`, "sh", outside)
	if err != nil {
		t.Fatal(err)
	}
	denyCmd.Dir = ws
	if out, err := denyCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected write to outside host dir to fail: %s", out)
	}
}
