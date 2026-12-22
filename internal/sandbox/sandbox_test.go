package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
)

func TestEnvironmentPreservesToolchainVars(t *testing.T) {
	for _, key := range []string{"GOPATH", "GOCACHE", "GOMODCACHE", "GOROOT", "GOTMPDIR", "RUSTUP_HOME", "CARGO_HOME", "RUSTUP_TOOLCHAIN", "AGENT_BROWSER_EXECUTABLE_PATH"} {
		t.Setenv(key, "keep-"+key)
	}
	env := Environment()
	got := map[string]string{}
	for _, entry := range env {
		if i := strings.IndexByte(entry, '='); i >= 0 {
			got[entry[:i]] = entry[i+1:]
		}
	}
	for _, key := range []string{"GOPATH", "GOCACHE", "GOMODCACHE", "GOROOT", "GOTMPDIR", "RUSTUP_HOME", "CARGO_HOME", "RUSTUP_TOOLCHAIN", "AGENT_BROWSER_EXECUTABLE_PATH"} {
		if got[key] != "keep-"+key {
			t.Fatalf("Environment() missing preserved %s=%q (got %q)", key, "keep-"+key, got[key])
		}
	}
}

func TestSandboxDetectAndWorkspaceWrite(t *testing.T) {
	ws := t.TempDir()
	sb := New(ws, config.SandboxConfig{
		Mode:      "workspace-write",
		NoNetwork: true,
	})
	st := sb.Detect()
	if runtime.GOOS == "darwin" && !st.Available {
		t.Fatalf("expected seatbelt available on darwin")
	}
	if !st.Available {
		if _, err := sb.Command(t.Context(), "echo", "hi"); err == nil {
			t.Fatal("expected unsupported network isolation to reject the command")
		}
		return
	}

	// Verify we can write inside workspace under sandbox.
	inside := filepath.Join(ws, "ok.txt")
	cmd, err := sb.Command(t.Context(), "sh", "-c", `echo hi > "$1"`, "sh", inside)
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sandboxed write inside workspace failed: %v (%s)", err, string(out))
	}
	if _, err := os.Stat(inside); err != nil {
		t.Fatalf("expected %s to exist: %v", inside, err)
	}
}

func TestSandboxNoNetworkEnforcement(t *testing.T) {
	ws := t.TempDir()

	// 1. mode=off + NoNetwork=true must fail with capability error.
	sbOff := New(ws, config.SandboxConfig{Mode: "off", NoNetwork: true})
	if _, err := sbOff.Command(t.Context(), "echo", "hi"); err == nil {
		t.Fatalf("expected error when mode=off and NoNetwork=true")
	}

	// 2. Backend unavailable + NoNetwork=true (even when Require=false) must fail.
	sbUnavailable := New(ws, config.SandboxConfig{Mode: "workspace-write", NoNetwork: true, Require: false})
	sbUnavailable.detectFn = func() Status {
		return Status{OS: "linux", Backend: "none", Available: false, Mode: "workspace-write"}
	}
	if _, err := sbUnavailable.Command(t.Context(), "echo", "hi"); err == nil {
		t.Fatalf("expected error when backend unavailable and NoNetwork=true")
	}

	// 3. Backend unavailable + Require=false + NoNetwork=false degrades and reports backend=none.
	sbDegrade := New(ws, config.SandboxConfig{Mode: "workspace-write", NoNetwork: false, Require: false})
	sbDegrade.detectFn = func() Status {
		return Status{OS: "linux", Backend: "none", Available: false, Mode: "workspace-write"}
	}
	if st := sbDegrade.Detect(); st.Backend != "none" || st.Available {
		t.Fatalf("expected backend=none available=false, got %+v", st)
	}
	if _, err := sbDegrade.Command(t.Context(), "echo", "hi"); err != nil {
		t.Fatalf("expected best-effort fallback without NoNetwork to succeed, got %v", err)
	}

	// 4. Backend available + NoNetwork=true returns wrapped sandbox command.
	sbAvail := New(ws, config.SandboxConfig{Mode: "workspace-write", NoNetwork: true})
	sbAvail.detectFn = func() Status {
		return Status{OS: "linux", Backend: "bwrap", Available: true, Mode: "workspace-write"}
	}
	cmd, err := sbAvail.Command(t.Context(), "echo", "hi")
	if err != nil {
		t.Fatalf("expected wrapped command, got %v", err)
	}
	if filepath.Base(cmd.Path) != "bwrap" {
		t.Fatalf("expected bwrap wrapper, got %q", cmd.Path)
	}

	// 5. Windows aligns with Pi: degrades when Require=true & NoNetwork=false, still rejects NoNetwork=true.
	sbWin := New(ws, config.SandboxConfig{Mode: "workspace-write", Require: true, NoNetwork: false})
	sbWin.detectFn = func() Status {
		return Status{OS: "windows", Backend: "none", Available: false, Mode: "workspace-write"}
	}
	if _, err := sbWin.Command(t.Context(), "echo", "hi"); err != nil {
		t.Fatalf("expected windows graceful degradation without NoNetwork, got %v", err)
	}
	sbWin.Cfg.NoNetwork = true
	if _, err := sbWin.Command(t.Context(), "echo", "hi"); err == nil {
		t.Fatalf("expected windows NoNetwork=true to fail closed")
	}

	// 6. Non-Windows (e.g. Linux) with Require=true still fails closed when backend is missing.
	sbLinuxReq := New(ws, config.SandboxConfig{Mode: "workspace-write", Require: true, NoNetwork: false})
	sbLinuxReq.detectFn = func() Status {
		return Status{OS: "linux", Backend: "none", Available: false, Mode: "workspace-write"}
	}
	if _, err := sbLinuxReq.Command(t.Context(), "echo", "hi"); err == nil {
		t.Fatalf("expected linux with Require=true and missing backend to fail closed")
	}
}

func TestSandboxProtectsGitMetadata(t *testing.T) {
	ws := t.TempDir()
	gitDir := filepath.Join(ws, ".git")
	hooksDir := filepath.Join(gitDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(gitDir, "config")
	if err := os.WriteFile(configPath, []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sb := New(ws, config.SandboxConfig{Mode: "workspace-write"})
	realGitDir := filepath.Join(sb.Workspace, ".git")
	realConfig := filepath.Join(realGitDir, "config")
	realHooks := filepath.Join(realGitDir, "hooks")
	profile := sb.buildSeatbeltProfile("workspace-write")
	for _, want := range []string{
		fmt.Sprintf("(deny file-write* (literal %q))", realConfig),
		fmt.Sprintf("(deny file-write* (literal %q))", filepath.Join(realGitDir, "config.worktree")),
		fmt.Sprintf("(deny file-write* (subpath %q))", realHooks),
	} {
		if !strings.Contains(profile, want) {
			t.Errorf("seatbelt profile missing %q:\n%s", want, profile)
		}
	}
	args := sb.buildBwrapArgs("workspace-write", "true", nil)
	joined := strings.Join(args, " ")
	for _, p := range []string{realConfig, realHooks} {
		if !strings.Contains(joined, "--ro-bind "+p+" "+p) {
			t.Errorf("bwrap args missing read-only bind for %s: %v", p, args)
		}
	}
	// Worktree pointer file (.git as a regular file) is protected too.
	wsFile := t.TempDir()
	pointer := filepath.Join(wsFile, ".git")
	if err := os.WriteFile(pointer, []byte("gitdir: ../real-git-dir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sbFile := New(wsFile, config.SandboxConfig{Mode: "workspace-write"})
	realPointer := filepath.Join(sbFile.Workspace, ".git")
	profile = sbFile.buildSeatbeltProfile("workspace-write")
	if !strings.Contains(profile, fmt.Sprintf("(deny file-write* (literal %q))", realPointer)) {
		t.Errorf("seatbelt profile missing worktree .git file deny:\n%s", profile)
	}
	args = sbFile.buildBwrapArgs("workspace-write", "true", nil)
	if !strings.Contains(strings.Join(args, " "), "--ro-bind "+realPointer+" "+realPointer) {
		t.Errorf("bwrap args missing worktree .git file ro-bind: %v", args)
	}
}

func TestLinuxIsolation(t *testing.T) {
	sb := New(t.TempDir(), config.SandboxConfig{})
	spillDir := filepath.Join(t.TempDir(), "tool-output")
	sb.AddReadOnlyDirs(spillDir)
	sb.SetRuntimeEnv([]string{"FOO=1"}, []string{"/opt/mote-runtime"}, nil, nil)
	args := sb.buildBwrapArgs("read-only", "true", nil)
	for _, flag := range []string{"--unshare-pid", "--unshare-ipc", "prlimit"} {
		found := false
		for i, a := range args {
			if a == "--ro-bind" && args[i+1] == "/" {
				t.Fatal("host root mounted")
			}
			if a == flag {
				found = true
			}
		}
		if !found {
			t.Error("missing", flag)
		}
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--ro-bind-try "+spillDir+" "+spillDir) {
		t.Fatalf("expected bwrap to mount tool-output spill dir read-only, got: %v", args)
	}
}
