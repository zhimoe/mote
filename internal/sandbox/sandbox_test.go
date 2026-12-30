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
	keys := []string{
		"GOPATH", "GOCACHE", "GOMODCACHE", "GOROOT", "GOTMPDIR",
		"GOPROXY", "GONOPROXY", "GONOSUMDB", "GOPRIVATE", "GOSUMDB",
		"RUSTUP_HOME", "CARGO_HOME", "RUSTUP_TOOLCHAIN",
		"AGENT_BROWSER_EXECUTABLE_PATH",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	}
	for _, key := range keys {
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		t.Setenv(key, "keep-"+key)
	}
	env := Environment()
	got := map[string]string{}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			got[k] = v
		}
	}
	for _, key := range keys {
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if got[key] != "keep-"+key {
			t.Fatalf("Environment() missing preserved %s=%q (got %q)", key, "keep-"+key, got[key])
		}
	}
}

func TestCommandProxyEnvRespectsNoNetwork(t *testing.T) {
	for _, key := range proxyEnvKeys {
		t.Setenv(key, "http://127.0.0.1:7890")
	}
	t.Setenv("GOPROXY", "https://proxy.golang.org,direct")

	ws := t.TempDir()
	sbNet := New(ws, config.SandboxConfig{Mode: "workspace-write", NoNetwork: false})
	sbNet.detectFn = func() Status {
		return Status{OS: "linux", Backend: "bwrap", Available: true, Mode: "workspace-write"}
	}
	cmdNet, err := sbNet.Command(t.Context(), "true")
	if err != nil {
		t.Fatalf("Command(NoNetwork=false): %v", err)
	}
	for _, key := range proxyEnvKeys {
		if got := envLookup(cmdNet.Env, key); got != "http://127.0.0.1:7890" {
			t.Fatalf("NoNetwork=false missing %s, got %q", key, got)
		}
	}
	if got := envLookup(cmdNet.Env, "GOPROXY"); got != "https://proxy.golang.org,direct" {
		t.Fatalf("NoNetwork=false missing GOPROXY, got %q", got)
	}

	sbOffline := New(ws, config.SandboxConfig{Mode: "workspace-write", NoNetwork: true})
	sbOffline.detectFn = sbNet.detectFn
	cmdOffline, err := sbOffline.Command(t.Context(), "true")
	if err != nil {
		t.Fatalf("Command(NoNetwork=true): %v", err)
	}
	for _, key := range proxyEnvKeys {
		if got := envLookup(cmdOffline.Env, key); got != "" {
			t.Fatalf("NoNetwork=true leaked proxy var %s=%q", key, got)
		}
	}
}

func TestWorkspaceWriteRedirectsUnwritableTmpAndGoCache(t *testing.T) {
	ws := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "runtime", "cache")
	outsideTmp := t.TempDir()
	outsideGoCache := filepath.Join(t.TempDir(), "go-build-host")
	t.Setenv("TMPDIR", outsideTmp)
	t.Setenv("GOTMPDIR", "")
	t.Setenv("GOCACHE", outsideGoCache)

	// 1. macOS Seatbelt workspace-write redirects unwritable TMPDIR/GOTMPDIR/GOCACHE to runtime cache.
	sb := New(ws, config.SandboxConfig{Mode: "workspace-write"})
	sb.detectFn = func() Status {
		return Status{OS: "darwin", Backend: "seatbelt", Available: true, Mode: "workspace-write"}
	}
	sb.SetRuntimeEnv(nil, nil, []string{cacheDir}, nil)
	// Cloning with extra writable dirs must preserve runtimeCacheDir.
	sb = sb.WithWritableDirs(filepath.Join(t.TempDir(), "extra"))

	cmd, err := sb.Command(t.Context(), "true")
	if err != nil {
		t.Fatalf("seatbelt Command: %v", err)
	}
	wantWsCache := sb.workspaceCacheDir()
	wantTmp := filepath.Join(wantWsCache, "tmp")
	wantGoCache := filepath.Join(wantWsCache, "go-build")
	for _, key := range []string{"TMPDIR", "TMP", "TEMP", "GOTMPDIR"} {
		if got := envLookup(cmd.Env, key); got != wantTmp {
			t.Fatalf("seatbelt %s = %q, want %q", key, got, wantTmp)
		}
	}
	if got := envLookup(cmd.Env, "GOCACHE"); got != wantGoCache {
		t.Fatalf("seatbelt GOCACHE = %q, want %q", got, wantGoCache)
	}
	for _, dir := range []string{wantTmp, wantGoCache} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("expected runtime cache subdir %s to exist: %v", dir, err)
		}
	}

	// 1b. Two different workspaces get isolated TMPDIR/GOCACHE subdirs and Seatbelt isolates them.
	ws2 := t.TempDir()
	sb2 := New(ws2, config.SandboxConfig{Mode: "workspace-write"})
	sb2.detectFn = sb.detectFn
	sb2.SetRuntimeEnv(nil, nil, []string{cacheDir}, nil)
	cmd2, err := sb2.Command(t.Context(), "true")
	if err != nil {
		t.Fatalf("seatbelt Command ws2: %v", err)
	}
	if envLookup(cmd2.Env, "GOCACHE") == wantGoCache || envLookup(cmd2.Env, "TMPDIR") == wantTmp {
		t.Fatalf("distinct workspaces must not share GOCACHE/TMPDIR: ws1=%q ws2=%q", wantGoCache, envLookup(cmd2.Env, "GOCACHE"))
	}
	profile1 := sb.buildSeatbeltProfile("workspace-write")
	if !strings.Contains(profile1, fmt.Sprintf("(deny file-write* (subpath %q))", filepath.Join(cacheDir, "ws"))) {
		t.Fatalf("seatbelt profile missing ws cache root deny:\n%s", profile1)
	}

	// 2. Host TMPDIR/GOCACHE already inside workspace is preserved.
	wsTmp := filepath.Join(ws, ".tmp")
	wsGoCache := filepath.Join(ws, ".gocache")
	t.Setenv("TMPDIR", wsTmp)
	t.Setenv("GOTMPDIR", wsTmp)
	t.Setenv("GOCACHE", wsGoCache)
	cmdKeep, err := sb.Command(t.Context(), "true")
	if err != nil {
		t.Fatalf("seatbelt Command (workspace paths): %v", err)
	}
	if got := envLookup(cmdKeep.Env, "TMPDIR"); got != wsTmp {
		t.Fatalf("workspace TMPDIR overwritten: got %q, want %q", got, wsTmp)
	}
	if got := envLookup(cmdKeep.Env, "GOCACHE"); got != wsGoCache {
		t.Fatalf("workspace GOCACHE overwritten: got %q, want %q", got, wsGoCache)
	}

	// 3. read-only and off modes do not redirect TMPDIR/GOCACHE into runtimeCacheDir.
	t.Setenv("TMPDIR", outsideTmp)
	t.Setenv("GOTMPDIR", "")
	t.Setenv("GOCACHE", outsideGoCache)
	for _, mode := range []string{"read-only", "off"} {
		sbMode := New(ws, config.SandboxConfig{Mode: mode})
		sbMode.detectFn = func() Status {
			return Status{OS: "darwin", Backend: "seatbelt", Available: true, Mode: mode}
		}
		sbMode.SetRuntimeEnv(nil, nil, []string{cacheDir}, nil)
		c, err := sbMode.Command(t.Context(), "true")
		if err != nil {
			t.Fatalf("Command(mode=%s): %v", mode, err)
		}
		if got := envLookup(c.Env, "TMPDIR"); got != outsideTmp {
			t.Fatalf("mode=%s altered TMPDIR: got %q, want %q", mode, got, outsideTmp)
		}
		if got := envLookup(c.Env, "GOCACHE"); got != outsideGoCache {
			t.Fatalf("mode=%s altered GOCACHE: got %q, want %q", mode, got, outsideGoCache)
		}
	}

	// 4. Linux bwrap redirects unwritable TMPDIR/GOTMPDIR to /tmp and GOCACHE to runtime cache.
	sbBwrap := New(ws, config.SandboxConfig{Mode: "workspace-write"})
	sbBwrap.detectFn = func() Status {
		return Status{OS: "linux", Backend: "bwrap", Available: true, Mode: "workspace-write"}
	}
	sbBwrap.SetRuntimeEnv(nil, nil, []string{cacheDir}, nil)
	cmdBwrap, err := sbBwrap.Command(t.Context(), "true")
	if err != nil {
		t.Fatalf("bwrap Command: %v", err)
	}
	if got := envLookup(cmdBwrap.Env, "TMPDIR"); got != "/tmp" {
		t.Fatalf("bwrap TMPDIR = %q, want /tmp", got)
	}
	if got := envLookup(cmdBwrap.Env, "GOTMPDIR"); got != "/tmp" {
		t.Fatalf("bwrap GOTMPDIR = %q, want /tmp", got)
	}
	if got := envLookup(cmdBwrap.Env, "GOCACHE"); got != wantGoCache {
		t.Fatalf("bwrap GOCACHE = %q, want %q", got, wantGoCache)
	}

	// 5. Linux bwrap read-only succeeds even if runtimeCacheDir does not exist on disk.
	missingCache := filepath.Join(t.TempDir(), "does-not-exist", "cache")
	sbBwrapRO := New(ws, config.SandboxConfig{Mode: "read-only"})
	sbBwrapRO.detectFn = func() Status {
		return Status{OS: "linux", Backend: "bwrap", Available: true, Mode: "read-only"}
	}
	sbBwrapRO.SetRuntimeEnv(nil, nil, []string{missingCache}, nil)
	if _, err := sbBwrapRO.Command(t.Context(), "true"); err != nil {
		t.Fatalf("bwrap read-only should not fail on missing runtimeCacheDir: %v", err)
	}

	// 6. Proxy env vars with embedded credentials are stripped from child env.
	t.Setenv("HTTP_PROXY", "http://alice:supersecret@proxy.internal:8080")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	cmdProxy, err := sb.Command(t.Context(), "true")
	if err != nil {
		t.Fatalf("Command with proxy env: %v", err)
	}
	if got := envLookup(cmdProxy.Env, "HTTP_PROXY"); got != "" {
		t.Fatalf("expected credentialed HTTP_PROXY to be stripped, got %q", got)
	}
	if got := envLookup(cmdProxy.Env, "HTTPS_PROXY"); got != "http://127.0.0.1:7890" {
		t.Fatalf("expected non-credentialed HTTPS_PROXY preserved, got %q", got)
	}
}

func TestSeatbeltProfileAllowsPTYInWorkspaceWriteOnly(t *testing.T) {
	sb := New(t.TempDir(), config.SandboxConfig{Mode: "workspace-write"})
	ww := sb.buildSeatbeltProfile("workspace-write")
	if !strings.Contains(ww, `(allow file-write* (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$"))`) {
		t.Fatalf("workspace-write seatbelt profile missing PTY allow rule:\n%s", ww)
	}
	if !strings.Contains(ww, `(allow file-write* (subpath "/tmp") (subpath "/private/tmp"))`) {
		t.Fatalf("workspace-write seatbelt profile missing /tmp allow rule:\n%s", ww)
	}
	ro := sb.buildSeatbeltProfile("read-only")
	if strings.Contains(ro, "/dev/ptmx") {
		t.Fatalf("read-only seatbelt profile should not allow /dev/ptmx:\n%s", ro)
	}
	if strings.Contains(ro, `(subpath "/tmp")`) {
		t.Fatalf("read-only seatbelt profile should not allow /tmp writes:\n%s", ro)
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
