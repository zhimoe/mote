package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zhimoe/mote/internal/config"
)

// Status describes sandbox availability on the current host.
type Status struct {
	Warning   string `json:"warning,omitempty"`
	OS        string `json:"os"`
	Backend   string `json:"backend"` // "seatbelt" | "bwrap" | "none"
	Available bool   `json:"available"`
	Mode      string `json:"mode"`
}

// Sandbox wraps child processes in an OS-level sandbox (macOS Seatbelt or Linux bwrap).
type Sandbox struct {
	Cfg               config.SandboxConfig
	Workspace         string
	detectFn          func() Status // optional override for testing
	warnOnce          sync.Once
	extraEnv          []string
	readOnlyDirs      []string
	extraReadOnlyDirs []string
	writableDirs      []string
	runtimeCacheDir   string
	waitEnv           func(context.Context)
}

// SetRuntimeEnv configures environment overrides and extra visible
// directories for the managed Python/Node runtime environment.
func (s *Sandbox) SetRuntimeEnv(extraEnv, readOnlyDirs, writableDirs []string, wait func(context.Context)) {
	if s == nil {
		return
	}
	s.extraEnv = slices.Clone(extraEnv)
	s.readOnlyDirs = append(slices.Clone(readOnlyDirs), s.extraReadOnlyDirs...)
	s.writableDirs = nil
	s.runtimeCacheDir = ""
	for _, dir := range writableDirs {
		d := strings.TrimSpace(dir)
		if d == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		s.writableDirs = append(s.writableDirs, d)
		if s.runtimeCacheDir == "" {
			s.runtimeCacheDir = d
		}
	}
	s.waitEnv = wait
}

// AddReadOnlyDirs registers additional directories (such as <DataDir>/tool-output)
// that must be mounted read-only inside Linux bwrap sandboxes.
func (s *Sandbox) AddReadOnlyDirs(dirs ...string) {
	if s == nil {
		return
	}
	for _, dir := range dirs {
		d := strings.TrimSpace(dir)
		if d == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		s.extraReadOnlyDirs = append(s.extraReadOnlyDirs, d)
		s.readOnlyDirs = append(s.readOnlyDirs, d)
	}
}

// WaitRuntimeEnv blocks until shared runtime provisioning settles (or ctx ends).
func (s *Sandbox) WaitRuntimeEnv(ctx context.Context) {
	if s != nil && s.waitEnv != nil {
		s.waitEnv(ctx)
	}
}

// WithWritableDirs returns a shallow clone of s with additional writable
// directories scoped to the returned Sandbox (for example, the browser's
// persistent Chrome profile dir), without widening the shared sandbox used by
// shell commands.
func (s *Sandbox) WithWritableDirs(dirs ...string) *Sandbox {
	if s == nil {
		return nil
	}
	clone := &Sandbox{
		Cfg:               s.Cfg,
		Workspace:         s.Workspace,
		detectFn:          s.detectFn,
		extraEnv:          slices.Clone(s.extraEnv),
		readOnlyDirs:      slices.Clone(s.readOnlyDirs),
		extraReadOnlyDirs: slices.Clone(s.extraReadOnlyDirs),
		writableDirs:      slices.Clone(s.writableDirs),
		runtimeCacheDir:   s.runtimeCacheDir,
		waitEnv:           s.waitEnv,
	}
	for _, dir := range dirs {
		d := strings.TrimSpace(dir)
		if d == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		clone.writableDirs = append(clone.writableDirs, d)
	}
	return clone
}

// MergeEnvironment applies extra assignments over a base environment, replacing
// duplicate keys (case-insensitively on Windows) instead of duplicating them.
func MergeEnvironment(base, extra []string) []string {
	keyOf := func(entry string) string {
		k, _, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			k = strings.ToUpper(k)
		}
		return k
	}
	overrides := make(map[string]bool, len(extra))
	for _, entry := range extra {
		overrides[keyOf(entry)] = true
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		if !overrides[keyOf(entry)] {
			out = append(out, entry)
		}
	}
	return append(out, extra...)
}

func New(workspace string, cfg config.SandboxConfig) *Sandbox {
	abs, _ := filepath.Abs(workspace)
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return &Sandbox{Cfg: cfg, Workspace: abs}
}

// Detect returns the host sandbox backend availability.
func (s *Sandbox) Detect() Status {
	if s.detectFn != nil {
		return s.detectFn()
	}
	st := Status{OS: runtime.GOOS, Mode: s.Cfg.Mode, Backend: "none"}
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err == nil {
			st.Backend = "seatbelt"
			st.Available = true
		}
	case "linux":
		if _, err := exec.LookPath("bwrap"); err == nil {
			if _, err := exec.LookPath("prlimit"); err != nil {
				st.Warning = "Linux sandbox requires prlimit"
				return st
			}
			st.Backend = "bwrap"
			st.Available = true
		}
	}
	if !st.Available {
		if st.OS == "windows" {
			st.Warning = "Windows OS sandbox not supported (aligned with Pi; use WSL2 for bubblewrap isolation)"
		} else {
			st.Warning = "OS sandbox unavailable on " + runtime.GOOS
		}
	} else if st.Mode == "off" || st.Mode == "" {
		st.Warning = "OS sandbox disabled"
	}
	return st
}

// Probe verifies that the installed backend can start in this environment.
// In containers bwrap can be present while user namespaces are unavailable.
func (s *Sandbox) Probe() Status {
	st := s.Detect()
	if !st.Available || st.Mode == "" || st.Mode == "off" {
		return st
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd, err := s.Command(ctx, "/bin/sh", "-c", "exit 0")
	if err == nil {
		cmd.Dir = s.Workspace
		err = cmd.Run()
	}
	if err != nil {
		st.Available = false
		st.Warning = fmt.Sprintf("%s execution probe failed: %v", st.Backend, err)
	}
	return st
}

// Command builds an *exec.Cmd wrapped in the configured OS sandbox (if enabled).
func (s *Sandbox) Command(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	if s == nil {
		s = &Sandbox{}
	}
	baseEnv := MergeEnvironment(environment(!s.Cfg.NoNetwork), s.extraEnv)
	mode := strings.TrimSpace(s.Cfg.Mode)
	var extraCacheEnv []string
	if mode == "workspace-write" {
		if st := s.Detect(); st.Available && (st.Backend == "seatbelt" || st.Backend == "bwrap") {
			extraCacheEnv = s.prepareWorkspaceWriteEnv(st.Backend, mode, baseEnv)
		}
	}
	cmd, err := s.command(ctx, name, args...)
	if err == nil {
		if len(extraCacheEnv) > 0 {
			cmd.Env = MergeEnvironment(baseEnv, extraCacheEnv)
		} else {
			cmd.Env = baseEnv
		}
	}
	return cmd, err
}

// HostEnv returns the full host environment merged with Mote's managed runtime
// environment overrides, used when unrestricted yolo full-access mode is active.
func (s *Sandbox) HostEnv() []string {
	base := os.Environ()
	if s == nil || len(s.extraEnv) == 0 {
		return base
	}
	return MergeEnvironment(base, s.extraEnv)
}

var proxyEnvKeys = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
}

func Environment() []string {
	return environment(true)
}

func environment(allowNetwork bool) []string {
	env := []string{}
	keys := []string{
		"PATH", "HOME", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR", "TMP", "TEMP",
		"SystemRoot", "SystemDrive", "COMSPEC", "PATHEXT", "USERPROFILE", "WINDIR",
		"LOCALAPPDATA", "APPDATA", "ProgramFiles", "ProgramFiles(x86)", "CommonProgramFiles", "ProgramData",
		"HOMEDRIVE", "HOMEPATH", "PSModulePath",
		"GOPATH", "GOCACHE", "GOMODCACHE", "GOROOT", "GOTMPDIR",
		"GOPROXY", "GONOPROXY", "GONOSUMDB", "GOPRIVATE", "GOSUMDB",
		"RUSTUP_HOME", "CARGO_HOME", "RUSTUP_TOOLCHAIN",
		"AGENT_BROWSER_EXECUTABLE_PATH", "AGENT_BROWSER_PROFILE", "AGENT_BROWSER_CDP",
		"AGENT_BROWSER_AUTO_CONNECT", "AGENT_BROWSER_PIN_TAB", "AGENT_BROWSER_HEADED",
		"AGENT_BROWSER_NO_VERSION_CHECK",
	}
	if allowNetwork {
		keys = append(keys, proxyEnvKeys...)
	}
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			if slices.Contains(proxyEnvKeys, k) && hasProxyCredentials(v) {
				continue
			}
			env = append(env, k+"="+v)
		}
	}
	return env
}

func hasProxyCredentials(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if u, err := url.Parse(s); err == nil && u.User != nil {
		return true
	}
	if _, after, ok := strings.Cut(s, "://"); ok {
		authority, _, _ := strings.Cut(after, "/")
		return strings.Contains(authority, "@")
	}
	return false
}

func (s *Sandbox) workspaceCacheDir() string {
	if s == nil || s.runtimeCacheDir == "" {
		return ""
	}
	key := "default"
	if s.Workspace != "" {
		sum := sha256.Sum256([]byte(s.Workspace))
		key = hex.EncodeToString(sum[:8])
	}
	return filepath.Join(s.runtimeCacheDir, "ws", key)
}

func (s *Sandbox) prepareWorkspaceWriteEnv(backend, mode string, baseEnv []string) []string {
	var overrides []string
	wsCache := s.workspaceCacheDir()
	tmpDir := ""
	switch backend {
	case "seatbelt":
		if wsCache != "" {
			cand := filepath.Join(wsCache, "tmp")
			if os.MkdirAll(cand, 0o700) == nil {
				tmpDir = cand
			}
		}
	case "bwrap":
		// bwrap mounts a fresh writable tmpfs at /tmp.
		tmpDir = "/tmp"
	}
	if tmpDir != "" {
		if !s.isWritablePath(backend, mode, envLookup(baseEnv, "TMPDIR")) {
			overrides = append(overrides, "TMPDIR="+tmpDir, "TMP="+tmpDir, "TEMP="+tmpDir)
		}
		if !s.isWritablePath(backend, mode, envLookup(baseEnv, "GOTMPDIR")) {
			overrides = append(overrides, "GOTMPDIR="+tmpDir)
		}
	}
	if wsCache != "" {
		goCacheDir := filepath.Join(wsCache, "go-build")
		if os.MkdirAll(goCacheDir, 0o700) == nil && !s.isWritablePath(backend, mode, envLookup(baseEnv, "GOCACHE")) {
			overrides = append(overrides, "GOCACHE="+goCacheDir)
		}
	}
	return overrides
}

func envLookup(env []string, key string) string {
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if runtime.GOOS == "windows" {
			if strings.EqualFold(k, key) {
				return v
			}
		} else if k == key {
			return v
		}
	}
	return ""
}

func (s *Sandbox) isWritablePath(backend, mode, candidate string) bool {
	if mode != "workspace-write" || strings.TrimSpace(candidate) == "" {
		return false
	}
	cand := resolveSymlinksBestEffort(candidate)
	if cand == "" {
		return false
	}
	var roots []string
	if s.Workspace != "" {
		roots = append(roots, s.Workspace)
	}
	roots = append(roots, s.Cfg.WriteRoots...)
	roots = append(roots, s.writableDirs...)
	if backend == "bwrap" {
		// A fresh tmpfs hides host subdirectories. Only /tmp itself and
		// explicitly rebound roots are available inside the sandbox.
		if cand == resolveSymlinksBestEffort("/tmp") {
			return true
		}
	}
	for _, r := range roots {
		root := resolveSymlinksBestEffort(r)
		if isSubpath(root, cand) {
			return true
		}
	}
	return false
}

func resolveSymlinksBestEffort(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(config.ExpandHome(p))
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			return filepath.Join(append([]string{real}, tail...)...)
		}
	}
}

func isSubpath(root, cand string) bool {
	if root == "" || cand == "" {
		return false
	}
	rel, err := filepath.Rel(root, cand)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func (s *Sandbox) command(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	mode := strings.TrimSpace(s.Cfg.Mode)
	if mode == "" || mode == "off" {
		if s.Cfg.NoNetwork {
			return nil, fmt.Errorf("network isolation requested (no_network=true) but sandbox mode is off")
		}
		return exec.CommandContext(ctx, name, args...), nil
	}

	st := s.Detect()
	if !st.Available {
		if s.Cfg.NoNetwork {
			return nil, fmt.Errorf("network isolation requested (no_network=true) but no OS sandbox backend is available on %s", st.OS)
		}
		if s.Cfg.Require && st.OS != "windows" {
			return nil, fmt.Errorf("sandbox required (mode=%s) but no OS sandbox backend available on %s", mode, st.OS)
		}
		s.warnOnce.Do(func() {
			slog.Warn("running without requested sandbox", "mode", mode, "os", st.OS)
		})
		return exec.CommandContext(ctx, name, args...), nil
	}

	switch st.Backend {
	case "seatbelt":
		if err := s.validateWritableRoots(mode, false); err != nil {
			return nil, err
		}
		profile := s.buildSeatbeltProfile(mode)
		sbArgs := append([]string{"-p", profile, name}, args...)
		return exec.CommandContext(ctx, "sandbox-exec", sbArgs...), nil
	case "bwrap":
		if err := s.validateWritableRoots(mode, true); err != nil {
			return nil, err
		}
		bwrapArgs := s.buildBwrapArgs(mode, name, args)
		return exec.CommandContext(ctx, "bwrap", bwrapArgs...), nil
	default:
		return nil, fmt.Errorf("unknown sandbox backend %q", st.Backend)
	}
}

func (s *Sandbox) validateWritableRoots(mode string, requireExist bool) error {
	var dirs []string
	if s.Workspace != "" {
		dirs = append(dirs, s.Workspace)
	}
	if mode == "workspace-write" {
		dirs = append(dirs, s.Cfg.WriteRoots...)
		dirs = append(dirs, s.writableDirs...)
	}
	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		abs, err := filepath.Abs(config.ExpandHome(dir))
		if err != nil {
			return err
		}
		if filepath.Clean(abs) == "/" {
			return fmt.Errorf("cannot mount host root in sandbox")
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			if requireExist {
				return err
			}
			continue
		}
		if filepath.Clean(real) == "/" {
			return fmt.Errorf("cannot mount host root in sandbox")
		}
	}
	return nil
}

func protectedCredentialPaths(home string) (dirs []string, files []string) {
	if home != "" {
		for _, rel := range []string{".ssh", ".aws", ".gnupg", ".kube", ".config/mote"} {
			dirs = append(dirs, filepath.Join(home, rel))
		}
		files = append(files, filepath.Join(home, ".netrc"))
	}
	if cfgDir := config.ConfigDir(); cfgDir != "" {
		if abs, err := filepath.Abs(cfgDir); err == nil {
			if real, err := filepath.EvalSymlinks(abs); err == nil {
				abs = real
			}
			if !slices.Contains(dirs, abs) {
				dirs = append(dirs, abs)
			}
		}
	}
	if dataDir := config.DefaultDataDir(); dataDir != "" {
		oauthDir := filepath.Join(dataDir, "mcp-oauth")
		if abs, err := filepath.Abs(oauthDir); err == nil {
			if real, err := filepath.EvalSymlinks(abs); err == nil {
				abs = real
			}
			if !slices.Contains(dirs, abs) {
				dirs = append(dirs, abs)
			}
		}
	}
	return dirs, files
}

func (s *Sandbox) buildSeatbeltProfile(mode string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	// Restrict writes to allowed roots only.
	b.WriteString("(deny file-write*)\n")
	b.WriteString("(allow file-write* (literal \"/dev/null\") (literal \"/dev/tty\"))\n")
	if mode == "workspace-write" {
		b.WriteString("(allow file-write* (literal \"/dev/ptmx\") (regex #\"^/dev/ttys[0-9]+$\"))\n")
		// Allow /tmp writes in workspace-write mode to match Linux bwrap's /tmp tmpfs;
		// TMPDIR/GOCACHE still redirect to per-workspace isolated runtime cache dirs.
		b.WriteString("(allow file-write* (subpath \"/tmp\") (subpath \"/private/tmp\"))\n")
		if s.Workspace != "" {
			fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", s.Workspace)
			if realWS, err := filepath.EvalSymlinks(s.Workspace); err == nil && realWS != s.Workspace {
				fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", realWS)
			}
		}
		for _, root := range s.Cfg.WriteRoots {
			r := config.ExpandHome(root)
			if abs, err := filepath.Abs(r); err == nil {
				fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", abs)
				if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
					fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", real)
				}
			}
		}
		for _, dir := range s.writableDirs {
			if dir != "" {
				fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", dir)
				if realDir, err := filepath.EvalSymlinks(dir); err == nil && realDir != dir {
					fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", realDir)
				}
			}
		}
		if wsCache := s.workspaceCacheDir(); wsCache != "" {
			wsRoot := filepath.Join(s.runtimeCacheDir, "ws")
			fmt.Fprintf(&b, "(deny file-write* (subpath %q))\n", wsRoot)
			if realRoot, err := filepath.EvalSymlinks(wsRoot); err == nil && realRoot != wsRoot {
				fmt.Fprintf(&b, "(deny file-write* (subpath %q))\n", realRoot)
			}
			fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", wsCache)
			if realCache, err := filepath.EvalSymlinks(wsCache); err == nil && realCache != wsCache {
				fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", realCache)
			}
		}
	}
	if mode == "workspace-write" && s.Workspace != "" {
		writeSeatbeltGitMetadataDenies(&b, s.Workspace)
	}
	// Seatbelt applies later matching rules first. Protect credentials even under writable roots.
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		home = ""
	}
	if home != "" {
		if real, err := filepath.EvalSymlinks(home); err == nil {
			home = real
		}
	}
	secretDirs, secretFiles := protectedCredentialPaths(home)
	for _, p := range secretDirs {
		fmt.Fprintf(&b, "(deny file-read* (subpath %q))\n", p)
		fmt.Fprintf(&b, "(deny file-write* (subpath %q))\n", p)
	}
	for _, p := range secretFiles {
		fmt.Fprintf(&b, "(deny file-read* (literal %q))\n", p)
		fmt.Fprintf(&b, "(deny file-write* (literal %q))\n", p)
	}
	if home != "" {
		fmt.Fprintf(&b, "(deny file-write* (literal %q))\n", filepath.Join(home, ".gitconfig"))
		fmt.Fprintf(&b, "(deny file-write* (subpath %q))\n", filepath.Join(home, ".config", "git"))
	}
	if s.Cfg.NoNetwork {
		b.WriteString("(deny network*)\n")
	}
	return b.String()
}

func writeSeatbeltGitMetadataDenies(b *strings.Builder, workspace string) {
	gitDir := filepath.Join(workspace, ".git")
	if info, err := os.Stat(gitDir); err == nil && !info.IsDir() {
		fmt.Fprintf(b, "(deny file-write* (literal %q))\n", gitDir)
	}
	for _, name := range []string{"config", "config.worktree"} {
		fmt.Fprintf(b, "(deny file-write* (literal %q))\n", filepath.Join(gitDir, name))
	}
	fmt.Fprintf(b, "(deny file-write* (subpath %q))\n", filepath.Join(gitDir, "hooks"))
}

func (s *Sandbox) buildBwrapArgs(mode, name string, args []string) []string {
	out := []string{
		"--unshare-pid", "--unshare-ipc", "--new-session", "--die-with-parent",
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
	}
	for _, dir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/ssl", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/ld.so.cache", "/etc/passwd", "/etc/group"} {
		out = append(out, "--ro-bind-try", dir, dir)
	}
	if s.Workspace != "" {
		flag := "--ro-bind"
		if mode == "workspace-write" {
			flag = "--bind"
		}
		out = append(out, flag, s.Workspace, s.Workspace)
	}
	for _, dir := range s.readOnlyDirs {
		if dir != "" {
			out = append(out, "--ro-bind-try", dir, dir)
		}
	}
	if mode == "workspace-write" {
		for _, dir := range s.writableDirs {
			if dir != "" {
				out = append(out, "--bind-try", dir, dir)
			}
		}
	}
	for _, root := range s.Cfg.WriteRoots {
		r := config.ExpandHome(root)
		if abs, err := filepath.Abs(r); err == nil && mode == "workspace-write" {
			out = append(out, "--bind", abs, abs)
		}
	}
	if mode == "workspace-write" && s.Workspace != "" {
		gitDir := filepath.Join(s.Workspace, ".git")
		if info, err := os.Stat(gitDir); err == nil {
			if !info.IsDir() {
				out = append(out, "--ro-bind", gitDir, gitDir)
			} else {
				for _, rel := range []string{"config", "config.worktree", "hooks"} {
					p := filepath.Join(gitDir, rel)
					if _, err := os.Stat(p); err == nil {
						out = append(out, "--ro-bind", p, p)
					} else if rel == "hooks" {
						out = append(out, "--tmpfs", p, "--remount-ro", p)
					}
				}
			}
		}
	}
	if s.Cfg.NoNetwork {
		out = append(out, "--unshare-net")
	}
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		home = ""
	}
	if home != "" {
		if real, err := filepath.EvalSymlinks(home); err == nil {
			home = real
		}
		for _, gitCfg := range []string{filepath.Join(home, ".gitconfig"), filepath.Join(home, ".config", "git")} {
			if _, err := os.Stat(gitCfg); err == nil {
				out = append(out, "--ro-bind", gitCfg, gitCfg)
			}
		}
	}
	secretDirs, secretFiles := protectedCredentialPaths(home)
	for _, path := range secretDirs {
		if _, err := os.Stat(path); err == nil {
			out = append(out, "--tmpfs", path, "--remount-ro", path)
		}
	}
	for _, path := range secretFiles {
		if _, err := os.Stat(path); err == nil {
			out = append(out, "--ro-bind", "/dev/null", path)
		}
	}
	out = append(out, "--", "prlimit", "--nofile=1024", "--fsize=536870912", "--cpu=600", "--", name)
	out = append(out, args...)
	return out
}
