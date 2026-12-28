// Package runtimeenv provisions and exposes the shared Python/Node runtime
// environment used by shell commands across all Mote sessions. A single
// user-level environment avoids repeating installs per session and guarantees
// common libraries (PDF/Office/data processing) are available to scripts.
package runtimeenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PythonPackages is the shared library set installed into the managed venv.
// Keep this list focused on document and data-processing tasks; project
// specific dependencies belong in a workspace-local venv.
var PythonPackages = []string{
	"pypdf",
	"pdfplumber",
	"python-docx",
	"openpyxl",
	"python-pptx",
	"reportlab",
	"Pillow",
	"requests",
	"httpx",
	"pandas",
	"numpy",
	"matplotlib",
}

// NodePackages are installed globally into the managed npm prefix.
var NodePackages = []string{
	"docx",
	"pptxgenjs",
	"xlsx",
}

const (
	envVersion          = "1"
	failureBackoff      = 30 * time.Minute
	venvCreateTimeout   = 3 * time.Minute
	packageInstallLimit = 8 * time.Minute
)

// Manager owns the shared runtime environment rooted in the Mote data dir.
type Manager struct {
	Root    string
	started atomic.Bool
	done    chan struct{}
	mu      sync.RWMutex
	err     error
	pyReady atomic.Bool
	ndReady atomic.Bool
}

// New returns a manager rooted at $MOTE_RUNTIME_ENV_DIR or <dataDir>/runtime.
func New(dataDir string) *Manager {
	root := strings.TrimSpace(os.Getenv("MOTE_RUNTIME_ENV_DIR"))
	if root == "" && strings.TrimSpace(dataDir) != "" {
		root = filepath.Join(dataDir, "runtime")
	}
	return &Manager{Root: root, done: make(chan struct{})}
}

func (m *Manager) PythonDir() string {
	if m == nil {
		return ""
	}
	return filepath.Join(m.Root, "python")
}

func (m *Manager) pythonBinDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(m.PythonDir(), "Scripts")
	}
	return filepath.Join(m.PythonDir(), "bin")
}

// PythonExe returns the managed Python interpreter path.
func (m *Manager) PythonExe() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(m.PythonDir(), "Scripts", "python.exe")
	}
	return filepath.Join(m.PythonDir(), "bin", "python")
}

func (m *Manager) NodeDir() string {
	if m == nil {
		return ""
	}
	return filepath.Join(m.Root, "node")
}

func (m *Manager) nodeBinDir() string {
	if runtime.GOOS == "windows" {
		return m.NodeDir()
	}
	return filepath.Join(m.NodeDir(), "bin")
}

// NodeModulesDir returns the directory exposed through NODE_PATH.
func (m *Manager) NodeModulesDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(m.NodeDir(), "node_modules")
	}
	return filepath.Join(m.NodeDir(), "lib", "node_modules")
}

func (m *Manager) CacheDir() string {
	if m == nil {
		return ""
	}
	return filepath.Join(m.Root, "cache")
}

// Active reports whether the managed Python or Node environment is ready (or
// currently provisioning in the background). Once provisioning finishes, a
// completely failed environment reports false so broken paths are not exposed.
func (m *Manager) Active() bool {
	if m == nil || strings.TrimSpace(m.Root) == "" {
		return false
	}
	if m.started.Load() {
		select {
		case <-m.done:
			return m.pyReady.Load() || m.ndReady.Load()
		default:
			return true
		}
	}
	_, err := os.Stat(m.PythonExe())
	return err == nil
}

// ToolDirs returns extra bundled-tool directories from MOTE_TOOLS_DIR.
// MoteBench points this at resources/<os>-<arch>/tools (rg, fd, agent-browser).
func ToolDirs() []string {
	if dir := strings.TrimSpace(os.Getenv("MOTE_TOOLS_DIR")); dir != "" {
		return []string{dir}
	}
	return nil
}

// FindTool resolves a helper executable from MOTE_TOOLS_DIR or PATH.
func FindTool(name string) string {
	exe := name
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	for _, dir := range ToolDirs() {
		p := filepath.Join(dir, exe)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath(exe); err == nil {
		return p
	}
	return ""
}

// ReadOnlyDirs are directories the sandbox must expose read-only.
func (m *Manager) ReadOnlyDirs() []string {
	var dirs []string
	if m != nil && strings.TrimSpace(m.Root) != "" {
		dirs = append(dirs, m.Root)
	}
	dirs = append(dirs, ToolDirs()...)
	return dirs
}

// WritableDirs are runtime cache directories the sandbox may write to.
func (m *Manager) WritableDirs() []string {
	if m == nil || strings.TrimSpace(m.Root) == "" {
		return nil
	}
	return []string{m.CacheDir()}
}

// Env returns environment assignments that put the managed interpreters first
// on PATH and point common caches at the runtime cache directory.
func (m *Manager) Env() []string {
	if m == nil || strings.TrimSpace(m.Root) == "" {
		return nil
	}
	pyOK, ndOK := true, true
	if m.started.Load() {
		select {
		case <-m.done:
			pyOK = m.pyReady.Load()
			ndOK = m.ndReady.Load()
		default:
		}
	}
	var parts []string
	if pyOK {
		parts = append(parts, m.pythonBinDir())
	}
	if ndOK {
		parts = append(parts, m.nodeBinDir(), filepath.Join(m.NodeModulesDir(), ".bin"))
	}
	parts = append(parts, ToolDirs()...)
	if existing := os.Getenv("PATH"); existing != "" {
		parts = append(parts, existing)
	}
	cache := m.CacheDir()
	env := []string{
		"PATH=" + strings.Join(parts, string(os.PathListSeparator)),
		"MOTE_RUNTIME_ENV=" + m.Root,
		"PYTHONDONTWRITEBYTECODE=1",
		"MPLCONFIGDIR=" + filepath.Join(cache, "matplotlib"),
		"XDG_CACHE_HOME=" + filepath.Join(cache, "xdg"),
		"PIP_CACHE_DIR=" + filepath.Join(cache, "pip"),
		"UV_CACHE_DIR=" + filepath.Join(cache, "uv"),
		"NPM_CONFIG_CACHE=" + filepath.Join(cache, "npm"),
	}
	if pyOK {
		env = append(env,
			"MOTE_PYTHON="+m.PythonExe(),
			"VIRTUAL_ENV="+m.PythonDir(),
		)
	}
	if ndOK {
		env = append(env, "NODE_PATH="+m.NodeModulesDir())
	}
	return env
}

// Err returns the last provisioning error.
func (m *Manager) Err() error {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.err
}

// Wait blocks until provisioning finishes when it has been started, or until
// ctx is done. It is a no-op when provisioning never started.
func (m *Manager) Wait(ctx context.Context) {
	if m == nil || !m.started.Load() {
		return
	}
	select {
	case <-m.done:
	case <-ctx.Done():
	}
}

// Close waits briefly for in-flight provisioning to stop after cancellation.
func (m *Manager) Close() {
	if m == nil || !m.started.Load() {
		return
	}
	select {
	case <-m.done:
	case <-time.After(5 * time.Second):
	}
}

// StartProvisioning claims provisioning and runs it asynchronously.
func (m *Manager) StartProvisioning(ctx context.Context) {
	if m == nil || strings.TrimSpace(m.Root) == "" || strings.TrimSpace(os.Getenv("MOTE_DISABLE_RUNTIME_ENV")) != "" {
		return
	}
	if !m.started.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer close(m.done)
		m.provision(ctx)
	}()
}

// Provision runs provisioning synchronously. Only the first caller performs
// work; later callers wait for the same result.
func (m *Manager) Provision(ctx context.Context) error {
	if m == nil || strings.TrimSpace(m.Root) == "" {
		return nil
	}
	if strings.TrimSpace(os.Getenv("MOTE_DISABLE_RUNTIME_ENV")) != "" {
		return nil
	}
	if !m.started.CompareAndSwap(false, true) {
		select {
		case <-m.done:
			return m.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer close(m.done)
	m.provision(ctx)
	return m.Err()
}

func (m *Manager) setErr(err error) {
	m.mu.Lock()
	m.err = err
	m.mu.Unlock()
}

func (m *Manager) provision(ctx context.Context) {
	if err := os.MkdirAll(m.Root, 0o700); err != nil {
		m.setErr(err)
		return
	}
	if err := os.MkdirAll(m.CacheDir(), 0o700); err != nil {
		m.setErr(err)
		return
	}
	lock, err := acquireLock(ctx, filepath.Join(m.Root, ".env.lock"))
	if err != nil {
		m.setErr(err)
		return
	}
	defer lock.release()

	var errs []error
	if err := m.ensurePython(ctx); err != nil {
		errs = append(errs, fmt.Errorf("python environment: %w", err))
	} else {
		m.pyReady.Store(true)
	}
	_, nodeErr := exec.LookPath("node")
	npm, npmErr := lookNPM()
	if nodeErr == nil && npmErr == nil {
		if err := m.ensureNode(ctx, npm); err != nil {
			errs = append(errs, fmt.Errorf("node environment: %w", err))
		} else {
			m.ndReady.Store(true)
		}
	}
	m.setErr(errors.Join(errs...))
}

func digestOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func markerMatches(path, digest string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var marker struct {
		Digest string `json:"digest"`
	}
	if json.Unmarshal(data, &marker) != nil {
		return false
	}
	return marker.Digest == digest
}

func writeMarker(path, digest string) error {
	data, err := json.Marshal(map[string]string{"digest": digest, "version": envVersion})
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func failureRecent(marker string) bool {
	info, err := os.Stat(marker)
	if err != nil {
		return false
	}
	return time.Since(info.ModTime()) < failureBackoff
}

// Probe the managed interpreter in isolated mode. A workspace module or
// PYTHONPATH override must not mask a damaged shared environment.
func (m *Manager) checkPythonModules(ctx context.Context) error {
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	const script = `import sys, importlib.util
aliases = {"python-docx":"docx", "python-pptx":"pptx", "Pillow":"PIL"}
missing = [p for p in sys.argv[1:] if importlib.util.find_spec(aliases.get(p,p)) is None]
if missing: sys.exit("missing packages: " + ", ".join(missing))`
	args := append([]string{"-I", "-c", script}, PythonPackages...)
	if out, err := runCaptured(probe, m.PythonDir(), nil, m.PythonExe(), args...); err != nil {
		return fmt.Errorf("managed Python probe failed: %w: %s", err, out)
	}
	return nil
}

func (m *Manager) ensurePython(ctx context.Context) error {
	digest := digestOf(append([]string{envVersion, runtime.GOOS, runtime.GOARCH}, PythonPackages...)...)
	pyDir := m.PythonDir()
	marker := filepath.Join(pyDir, ".mote-env.json")
	failed := filepath.Join(m.Root, ".python-failed")
	if _, err := os.Stat(m.PythonExe()); err == nil && markerMatches(marker, digest) {
		return m.checkPythonModules(ctx)
	}
	if failureRecent(failed) {
		return errors.New("recent setup failure; will retry later")
	}
	runCtx, cancel := context.WithTimeout(ctx, packageInstallLimit)
	defer cancel()

	uv, _ := exec.LookPath("uv")
	var installErr error
	if uv != "" {
		installErr = m.installPythonWithUV(runCtx, uv, pyDir, digest, marker)
	} else {
		base, baseArgs := findBasePython()
		if base == "" {
			installErr = errors.New("neither uv nor python3/python is available on PATH")
		} else {
			installErr = m.installPythonWithVenv(runCtx, base, baseArgs, pyDir, digest, marker)
		}
	}
	if installErr != nil {
		if ctx.Err() == nil {
			_ = os.WriteFile(failed, []byte(installErr.Error()), 0o600)
		}
		return installErr
	}
	_ = os.Remove(failed)
	return nil
}

func (m *Manager) installPythonWithUV(ctx context.Context, uv, pyDir, digest, marker string) error {
	venvCtx, cancelVenv := context.WithTimeout(ctx, venvCreateTimeout)
	args := []string{"venv", "--clear"}
	if base, baseArgs := findBasePython(); base != "" && len(baseArgs) == 0 {
		args = append(args, "--python", base)
	}
	args = append(args, pyDir)
	if out, err := runCaptured(venvCtx, "", nil, uv, args...); err != nil {
		cancelVenv()
		return fmt.Errorf("uv venv: %w\n%s", err, out)
	}
	cancelVenv()
	installArgs := []string{"pip", "install", "--python", m.PythonExe(), "--disable-pip-version-check"}
	installArgs = append(installArgs, PythonPackages...)
	if out, err := runCaptured(ctx, "", []string{"UV_HTTP_TIMEOUT=120"}, uv, installArgs...); err != nil {
		return fmt.Errorf("uv pip install: %w\n%s", err, out)
	}
	if _, err := os.Stat(m.PythonExe()); err != nil {
		return fmt.Errorf("managed python missing after install: %w", err)
	}
	if err := m.checkPythonModules(ctx); err != nil {
		return err
	}
	return writeMarker(marker, digest)
}

func findBasePython() (string, []string) {
	names := []string{"python3", "python"}
	if runtime.GOOS == "windows" {
		names = []string{"python", "python3"}
		if p, err := exec.LookPath("py"); err == nil {
			return p, []string{"-3"}
		}
	}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", nil
}

func (m *Manager) installPythonWithVenv(ctx context.Context, base string, baseArgs []string, pyDir, digest, marker string) error {
	venvCtx, cancelVenv := context.WithTimeout(ctx, venvCreateTimeout)
	args := append(append([]string{}, baseArgs...), "-m", "venv", pyDir)
	if out, err := runCaptured(venvCtx, "", nil, base, args...); err != nil {
		cancelVenv()
		return fmt.Errorf("create venv: %w\n%s", err, out)
	}
	cancelVenv()
	if _, err := os.Stat(m.PythonExe()); err != nil {
		return fmt.Errorf("managed python missing after venv creation: %w", err)
	}
	installArgs := append([]string{"-m", "pip", "install", "--disable-pip-version-check", "--no-input"}, PythonPackages...)
	if out, err := runCaptured(ctx, "", []string{"PIP_DISABLE_PIP_VERSION_CHECK=1"}, m.PythonExe(), installArgs...); err != nil {
		return fmt.Errorf("pip install: %w\n%s", err, out)
	}
	if err := m.checkPythonModules(ctx); err != nil {
		return err
	}
	return writeMarker(marker, digest)
}

func (m *Manager) nodePackagesPresent() bool {
	for _, name := range NodePackages {
		info, err := os.Stat(filepath.Join(m.NodeModulesDir(), name, "package.json"))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func (m *Manager) ensureNode(ctx context.Context, npmPath string) error {
	digest := digestOf(append([]string{envVersion, runtime.GOOS, runtime.GOARCH}, NodePackages...)...)
	nodeDir := m.NodeDir()
	marker := filepath.Join(nodeDir, ".mote-env.json")
	failed := filepath.Join(m.Root, ".node-failed")
	if markerMatches(marker, digest) && m.nodePackagesPresent() {
		return nil
	}
	if failureRecent(failed) {
		return errors.New("recent setup failure; will retry later")
	}
	if err := os.MkdirAll(nodeDir, 0o700); err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, packageInstallLimit)
	defer cancel()
	args := []string{"install", "--global", "--prefix", nodeDir, "--no-audit", "--no-fund", "--loglevel=error"}
	args = append(args, NodePackages...)
	out, err := runCaptured(runCtx, "", []string{"NO_UPDATE_NOTIFIER=1", "NPM_CONFIG_UPDATE_NOTIFIER=false"}, npmPath, args...)
	if err != nil {
		msg := fmt.Errorf("npm install: %w\n%s", err, out)
		if ctx.Err() == nil {
			_ = os.WriteFile(failed, []byte(msg.Error()), 0o600)
		}
		return msg
	}
	if !m.nodePackagesPresent() {
		return errors.New("npm install left missing package manifests")
	}
	_ = os.Remove(failed)
	return writeMarker(marker, digest)
}

func lookNPM() (string, error) {
	if runtime.GOOS == "windows" {
		for _, name := range []string{"npm.cmd", "npm"} {
			if p, err := exec.LookPath(name); err == nil {
				return p, nil
			}
		}
		return "", exec.ErrNotFound
	}
	return exec.LookPath("npm")
}

// runCaptured runs a command and returns its combined, tail-limited output.
func runCaptured(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" && isScriptCommand(name) {
		line := quoteWindowsCommand(name, args)
		cmd = exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", line)
	} else {
		cmd = exec.CommandContext(ctx, name, args...)
	}
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(append([]string{}, os.Environ()...), env...)
	cmd.WaitDelay = time.Second
	const maxTail = 6 << 10
	buf := &tailCapture{limit: maxTail}
	cmd.Stdout = buf
	cmd.Stderr = buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

type tailCapture struct {
	limit int
	data  []byte
}

func (t *tailCapture) Write(p []byte) (int, error) {
	n := len(p)
	if t.limit <= 0 {
		return n, nil
	}
	if len(p) >= t.limit {
		t.data = append(t.data[:0], p[len(p)-t.limit:]...)
		return n, nil
	}
	t.data = append(t.data, p...)
	if len(t.data) > t.limit {
		excess := len(t.data) - t.limit
		copy(t.data, t.data[excess:])
		t.data = t.data[:t.limit]
	}
	return n, nil
}

func (t *tailCapture) String() string { return string(t.data) }

func isScriptCommand(name string) bool {
	low := strings.ToLower(name)
	return strings.HasSuffix(low, ".cmd") || strings.HasSuffix(low, ".bat")
}

func quoteWindowsCommand(name string, args []string) string {
	quote := func(s string) string {
		if s != "" && !strings.ContainsAny(s, " \t\"&|<>^()") {
			return s
		}
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	parts := []string{quote(name)}
	for _, arg := range args {
		parts = append(parts, quote(arg))
	}
	return strings.Join(parts, " ")
}
