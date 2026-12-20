package cloud

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SandboxDaemonConfig configures the local mock sandbox service. The daemon
// runs real `mote serve` workers on the local machine, one per sandbox key,
// and exposes them through a single stable reverse-proxy address so stateless
// control-plane replicas can reach any worker regardless of placement.
type SandboxDaemonConfig struct {
	DataDir           string
	MoteBinary        string
	Listen            string
	AdvertiseURL      string
	Token             string
	DefaultMaxUpload  int64
	DisableRuntimeEnv bool
	Logger            *slog.Logger
	ReadyTimeout      time.Duration
	MaxWorkers        int
}

type workerRuntime struct {
	key        string
	root       string
	baseLocal  string
	token      string
	configHash string
	cmd        *exec.Cmd
	done       chan struct{}
	pidFile    string
	startedAt  time.Time
	stopping   bool
}

func (r *workerRuntime) alive() bool {
	select {
	case <-r.done:
		return false
	default:
		return true
	}
}

// SandboxDaemon implements SandboxService locally for development and tests.
type SandboxDaemon struct {
	cfg      SandboxDaemonConfig
	mu       sync.RWMutex
	runtimes map[string]*workerRuntime
	keyLocks map[string]*sync.Mutex
	http     *http.Client
}

// NewSandboxDaemon validates configuration and creates the mock sandbox service.
func NewSandboxDaemon(cfg SandboxDaemonConfig) (*SandboxDaemon, error) {
	if cfg.DataDir == "" {
		return nil, errors.New("sandbox data dir is required")
	}
	if cfg.MoteBinary == "" {
		return nil, errors.New("mote binary path is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = 40 * time.Second
	}
	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = 64
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "sandboxes"), 0o700); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	cfg.DataDir = abs
	return &SandboxDaemon{
		cfg: cfg, runtimes: make(map[string]*workerRuntime), keyLocks: make(map[string]*sync.Mutex),
		http: &http.Client{Timeout: 2 * time.Second},
	}, nil
}

// Handler returns the sandbox service HTTP router.
func (d *SandboxDaemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "running": d.count()})
	})
	mux.HandleFunc("POST /v1/sandboxes/ensure", d.requireAuth(d.handleEnsure))
	mux.HandleFunc("DELETE /v1/sandboxes/{key}", d.requireAuth(d.handleDelete))
	mux.HandleFunc("GET /v1/sandboxes/{key}", d.requireAuth(d.handleGet))
	mux.HandleFunc("GET /workers/{key}/{rest...}", d.handleWorkerProxy)
	mux.HandleFunc("POST /workers/{key}/{rest...}", d.handleWorkerProxy)
	mux.HandleFunc("PUT /workers/{key}/{rest...}", d.handleWorkerProxy)
	mux.HandleFunc("PATCH /workers/{key}/{rest...}", d.handleWorkerProxy)
	mux.HandleFunc("DELETE /workers/{key}/{rest...}", d.handleWorkerProxy)
	mux.HandleFunc("HEAD /workers/{key}/{rest...}", d.handleWorkerProxy)
	return mux
}

func (d *SandboxDaemon) count() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	n := 0
	for _, rt := range d.runtimes {
		if rt.alive() {
			n++
		}
	}
	return n
}

func (d *SandboxDaemon) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.cfg.Token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if got == "" {
				got = r.Header.Get("X-Sandbox-Token")
			}
			if got != d.cfg.Token {
				writeError(w, http.StatusUnauthorized, "unauthorized", "sandbox token required")
				return
			}
		}
		next(w, r)
	}
}

var sandboxKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func validSandboxKey(key string) bool {
	return sandboxKeyPattern.MatchString(key) && !strings.Contains(key, "..")
}

func (d *SandboxDaemon) lockFor(key string) *sync.Mutex {
	d.mu.Lock()
	defer d.mu.Unlock()
	l, ok := d.keyLocks[key]
	if !ok {
		l = &sync.Mutex{}
		d.keyLocks[key] = l
	}
	return l
}

func (d *SandboxDaemon) handleEnsure(w http.ResponseWriter, r *http.Request) {
	var spec SandboxSpec
	if !decodeJSON(w, r, 64<<20, &spec) {
		return
	}
	if !validSandboxKey(spec.Key) {
		writeError(w, http.StatusBadRequest, "invalid_key", "invalid sandbox key")
		return
	}
	if spec.Config == nil {
		writeError(w, http.StatusBadRequest, "invalid_spec", "config is required")
		return
	}
	inst, err := d.Ensure(r.Context(), spec)
	if err != nil {
		d.cfg.Logger.Error("sandbox ensure failed", "key", spec.Key, "error", err)
		writeError(w, http.StatusBadGateway, "ensure_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

func (d *SandboxDaemon) handleDelete(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if !validSandboxKey(key) {
		writeError(w, http.StatusBadRequest, "invalid_key", "invalid sandbox key")
		return
	}
	if err := d.Delete(r.Context(), key); err != nil {
		writeError(w, http.StatusInternalServerError, "delete_failed", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *SandboxDaemon) handleGet(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	d.mu.RLock()
	rt := d.runtimes[key]
	d.mu.RUnlock()
	if rt == nil || !rt.alive() {
		writeError(w, http.StatusNotFound, "not_found", "sandbox is not running")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": key, "running": true, "base_url": d.workerBaseURL(key), "config_hash": rt.configHash,
		"pid": rt.cmd.Process.Pid, "started_at": rt.startedAt,
	})
}

// Ensure implements the SandboxService contract locally.
func (d *SandboxDaemon) Ensure(ctx context.Context, spec SandboxSpec) (SandboxInstance, error) {
	lock := d.lockFor(spec.Key)
	lock.Lock()
	defer lock.Unlock()

	root := filepath.Join(d.cfg.DataDir, "sandboxes", spec.Key)
	dirs := workerDirs(root)
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return SandboxInstance{}, err
		}
	}
	pidFile := filepath.Join(root, "worker.pid")

	d.mu.RLock()
	current := d.runtimes[spec.Key]
	d.mu.RUnlock()

	restarted := false
	if current != nil {
		if current.alive() {
			if current.configHash == spec.ConfigHash && d.localReady(ctx, current.baseLocal) {
				return SandboxInstance{ID: spec.Key, BaseURL: d.workerBaseURL(spec.Key), Token: current.token}, nil
			}
			current.stop(6 * time.Second)
			restarted = true
		}
		d.mu.Lock()
		if d.runtimes[spec.Key] == current {
			delete(d.runtimes, spec.Key)
		}
		d.mu.Unlock()
	} else {
		stopStaleWorker(pidFile)
	}
	if current == nil {
		// A previous daemon process may have left a child running on this workspace.
		stopStaleWorker(pidFile)
	}

	d.mu.RLock()
	active := len(d.runtimes)
	d.mu.RUnlock()
	if active >= d.cfg.MaxWorkers {
		return SandboxInstance{}, fmt.Errorf("sandbox capacity reached (%d workers)", d.cfg.MaxWorkers)
	}

	if err := prepareWorkerConfig(root, spec); err != nil {
		return SandboxInstance{}, err
	}
	rt, err := d.startWorker(ctx, spec, root, dirs, pidFile)
	if err != nil {
		return SandboxInstance{}, err
	}
	d.mu.Lock()
	d.runtimes[spec.Key] = rt
	d.mu.Unlock()
	return SandboxInstance{ID: spec.Key, BaseURL: d.workerBaseURL(spec.Key), Token: rt.token, Restarted: restarted}, nil
}

func workerDirs(root string) map[string]string {
	return map[string]string{
		"work":   filepath.Join(root, "work"),
		"data":   filepath.Join(root, "data"),
		"config": filepath.Join(root, "config"),
		"home":   filepath.Join(root, "home"),
		"tmp":    filepath.Join(root, "tmp"),
		"logs":   filepath.Join(root, "logs"),
	}
}

func prepareWorkerConfig(root string, spec SandboxSpec) error {
	dirs := workerDirs(root)
	configDir := dirs["config"]
	data, err := json.MarshalIndent(spec.Config, "", "  ")
	if err != nil {
		return fmt.Errorf("encode worker config: %w", err)
	}
	tmp := filepath.Join(configDir, ".config.json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(configDir, "config.json")); err != nil {
		return err
	}
	skillsDir := filepath.Join(configDir, "skills")
	if err := os.RemoveAll(skillsDir); err != nil {
		return err
	}
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		return err
	}
	totalFiles := 0
	for _, sk := range spec.Skills {
		if !validSandboxKey(sk.Slug) {
			return fmt.Errorf("invalid skill slug %q", sk.Slug)
		}
		for rel, body := range sk.Files {
			clean := path.Clean(strings.ReplaceAll(rel, "\\", "/"))
			if clean == "." || strings.HasPrefix(clean, "../") || clean == ".." || strings.HasPrefix(clean, "/") || len(clean) > 240 {
				return fmt.Errorf("invalid skill file path %q", rel)
			}
			totalFiles++
			if totalFiles > 400 {
				return errors.New("too many skill files")
			}
			dest := filepath.Join(skillsDir, sk.Slug, filepath.FromSlash(clean))
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(dest, body, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *SandboxDaemon) startWorker(_ context.Context, spec SandboxSpec, root string, dirs map[string]string, pidFile string) (*workerRuntime, error) {
	token := newToken()
	maxUpload := spec.MaxUploadBytes
	if maxUpload <= 0 {
		maxUpload = d.cfg.DefaultMaxUpload
	}
	if maxUpload <= 0 {
		maxUpload = 50 << 20
	}
	args := []string{
		"serve", "--host", "127.0.0.1", "--port", "0", "--print-ready", "--no-web", "--files",
		"--token", token, "--workspace", dirs["work"], "--max-upload-bytes", strconv.FormatInt(maxUpload, 10),
	}
	cmd := exec.Command(d.cfg.MoteBinary, args...)
	cmd.Dir = dirs["work"]
	configureProcessGroup(cmd)

	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=dumb",
		"NO_COLOR=1",
		"HOME=" + dirs["home"],
		"TMPDIR=" + dirs["tmp"],
		"XDG_CONFIG_HOME=" + filepath.Join(dirs["home"], ".config"),
		"XDG_DATA_HOME=" + filepath.Join(dirs["home"], ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(dirs["home"], ".cache"),
		"MOTE_CONFIG_DIR=" + dirs["config"],
		"MOTE_DATA_DIR=" + dirs["data"],
		"MOTE_SERVE_TOKEN=" + token,
	}
	if d.cfg.DisableRuntimeEnv {
		env = append(env, "MOTE_DISABLE_RUNTIME_ENV=1")
	}
	reserved := map[string]bool{
		"PATH": true, "HOME": true, "TMPDIR": true, "MOTE_CONFIG_DIR": true, "MOTE_DATA_DIR": true,
		"MOTE_SERVE_TOKEN": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_CACHE_HOME": true,
	}
	envVarPattern := regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	for k, v := range spec.Env {
		if reserved[k] || !envVarPattern.MatchString(k) || strings.ContainsRune(v, 0) {
			continue
		}
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	logFile, err := os.OpenFile(filepath.Join(dirs["logs"], "worker.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = logFile.Close()
		return nil, err
	}
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start mote worker: %w", err)
	}
	_ = os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)

	readyCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		first := true
		for scanner.Scan() {
			line := scanner.Text()
			if first {
				first = false
				readyCh <- line
				continue
			}
			_, _ = logFile.WriteString(line + "\n")
		}
		if first {
			close(readyCh)
		}
	}()

	done := make(chan struct{})
	rt := &workerRuntime{key: spec.Key, root: root, token: token, configHash: spec.ConfigHash, cmd: cmd, done: done, pidFile: pidFile, startedAt: time.Now().UTC()}
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
		close(done)
		_ = os.Remove(pidFile)
		d.mu.Lock()
		if d.runtimes[spec.Key] == rt {
			delete(d.runtimes, spec.Key)
		}
		d.mu.Unlock()
	}()

	var readyLine string
	timer := time.NewTimer(d.cfg.ReadyTimeout)
	defer timer.Stop()
	select {
	case line, ok := <-readyCh:
		if !ok {
			rt.forceKill()
			<-done
			return nil, fmt.Errorf("worker exited before becoming ready: %s", tailFile(filepath.Join(dirs["logs"], "worker.log"), 1500))
		}
		readyLine = line
	case <-timer.C:
		rt.forceKill()
		<-done
		return nil, fmt.Errorf("worker did not report ready in %s: %s", d.cfg.ReadyTimeout, tailFile(filepath.Join(dirs["logs"], "worker.log"), 1500))
	}
	var ready struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal([]byte(readyLine), &ready); err != nil || ready.Type != "ready" || ready.URL == "" {
		rt.forceKill()
		<-done
		return nil, fmt.Errorf("worker returned an invalid ready line: %s", truncateBytes(readyLine, 300))
	}
	parsed, err := url.Parse(ready.URL)
	if err != nil || (parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost") {
		rt.forceKill()
		<-done
		return nil, fmt.Errorf("worker reported unexpected address %q", ready.URL)
	}
	rt.baseLocal = strings.TrimRight(ready.URL, "/")
	if err := d.waitLocalReady(rt.baseLocal, d.cfg.ReadyTimeout); err != nil {
		rt.forceKill()
		<-done
		return nil, fmt.Errorf("worker not ready: %w: %s", err, tailFile(filepath.Join(dirs["logs"], "worker.log"), 1500))
	}
	return rt, nil
}

func (d *SandboxDaemon) waitLocalReady(base string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	var lastErr error
	for {
		resp, err := client.Get(base + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("readyz HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = errors.New("timeout")
			}
			return lastErr
		}
		time.Sleep(120 * time.Millisecond)
	}
}

func (d *SandboxDaemon) localReady(ctx context.Context, base string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/readyz", nil)
	if err != nil {
		return false
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (rt *workerRuntime) stop(timeout time.Duration) {
	if rt == nil || rt.cmd == nil || rt.cmd.Process == nil {
		return
	}
	select {
	case <-rt.done:
		return
	default:
	}
	terminateProcess(rt.cmd)
	select {
	case <-rt.done:
		return
	case <-time.After(timeout):
		killProcess(rt.cmd)
	}
	select {
	case <-rt.done:
	case <-time.After(3 * time.Second):
	}
}

func (rt *workerRuntime) forceKill() {
	if rt == nil || rt.cmd == nil || rt.cmd.Process == nil {
		return
	}
	killProcess(rt.cmd)
}

func stopStaleWorker(pidFile string) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		_ = os.Remove(pidFile)
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Signal(os.Interrupt)
		time.Sleep(250 * time.Millisecond)
		_ = proc.Kill()
	}
	_ = os.Remove(pidFile)
}

func tailFile(path string, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > int64(max) {
		_, _ = f.Seek(info.Size()-int64(max), io.SeekStart)
	}
	data, _ := io.ReadAll(io.LimitReader(f, int64(max)))
	return strings.TrimSpace(string(data))
}

func (d *SandboxDaemon) workerBaseURL(key string) string {
	return strings.TrimRight(d.cfg.AdvertiseURL, "/") + "/workers/" + url.PathEscape(key)
}

// Delete stops a worker and removes its persistent workspace directory.
func (d *SandboxDaemon) Delete(_ context.Context, key string) error {
	if !validSandboxKey(key) {
		return errors.New("invalid sandbox key")
	}
	lock := d.lockFor(key)
	lock.Lock()
	defer lock.Unlock()
	d.mu.Lock()
	rt := d.runtimes[key]
	delete(d.runtimes, key)
	d.mu.Unlock()
	if rt != nil {
		rt.stop(5 * time.Second)
	}
	root := filepath.Join(d.cfg.DataDir, "sandboxes", key)
	stopStaleWorker(filepath.Join(root, "worker.pid"))
	return os.RemoveAll(root)
}

// Shutdown stops all managed workers.
func (d *SandboxDaemon) Shutdown(ctx context.Context) error {
	d.mu.RLock()
	list := make([]*workerRuntime, 0, len(d.runtimes))
	for _, rt := range d.runtimes {
		list = append(list, rt)
	}
	d.mu.RUnlock()
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for _, rt := range list {
			wg.Add(1)
			go func(rt *workerRuntime) {
				defer wg.Done()
				rt.stop(4 * time.Second)
			}(rt)
		}
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *SandboxDaemon) handleWorkerProxy(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if !validSandboxKey(key) {
		writeError(w, http.StatusBadRequest, "invalid_key", "invalid sandbox key")
		return
	}
	d.mu.RLock()
	rt := d.runtimes[key]
	d.mu.RUnlock()
	if rt == nil || !rt.alive() {
		writeError(w, http.StatusServiceUnavailable, "sandbox_unavailable", "sandbox worker is not running")
		return
	}
	target, err := url.Parse(rt.baseLocal)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "invalid worker address")
		return
	}
	prefix := "/workers/" + url.PathEscape(key)
	rest := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	decodedRest, err := url.PathUnescape(rest)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_path", "invalid request path")
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	proxy.Director = func(req *http.Request) {
		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		req.URL.Path = decodedRest
		req.URL.RawPath = rest
		req.Host = target.Host
	}
	proxy.ErrorHandler = func(rw http.ResponseWriter, _ *http.Request, err error) {
		writeError(rw, http.StatusBadGateway, "worker_unreachable", "sandbox worker is unreachable")
	}
	proxy.ServeHTTP(w, r)
}

// ListenAddr normalizes a listen address for net.Listen and derives a default advertise URL.
func ListenAddr(listen string) string {
	if listen == "" {
		return ":8095"
	}
	return listen
}

// DefaultAdvertiseURL derives a local URL for a listen address.
func DefaultAdvertiseURL(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://127.0.0.1:8095"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}
