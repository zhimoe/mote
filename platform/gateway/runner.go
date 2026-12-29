package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// WorkerSpec is the immutable identity passed to a worker provisioner.
type WorkerSpec struct {
	WorkspaceID string
	TenantID    string
	Token       string
	Quotas      Quotas
}

// WorkerInstance describes a provisioned per-workspace mote serve worker.
type WorkerInstance struct {
	URL         string
	ContainerID string
	Volume      string
}

// Runner provisions, destroys, snapshots, and restores isolated workspace workers.
type Runner interface {
	Provision(ctx context.Context, spec WorkerSpec) (WorkerInstance, error)
	Destroy(ctx context.Context, inst WorkerInstance) error
	Snapshot(ctx context.Context, inst WorkerInstance) (string, error)
	Restore(ctx context.Context, inst WorkerInstance, snapshot string) error
}

// DockerConfig configures the Docker-backed workspace runner. Every workspace
// gets its own container, named volume, network attachment, and port binding
// restricted to loopback so the gateway is the only public entry point.
type DockerConfig struct {
	Binary      string
	Image       string
	Network     string
	HostBind    string
	CPUs        string
	Memory      string
	PidsLimit   int
	PortStart   int
	PortEnd     int
	BackupDir   string
	HelperImage string
}

// DockerRunner manages one container and volume per workspace using the Docker CLI.
type DockerRunner struct {
	cfg      DockerConfig
	mu       sync.Mutex
	nextPort int
	run      func(ctx context.Context, args ...string) ([]byte, error)
}

// NewDockerRunner validates cfg and creates a runner.
func NewDockerRunner(cfg DockerConfig) (*DockerRunner, error) {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = "docker"
	}
	if strings.TrimSpace(cfg.Image) == "" {
		return nil, errors.New("docker runner image is required")
	}
	if cfg.HostBind == "" {
		cfg.HostBind = "127.0.0.1"
	}
	if ip := net.ParseIP(cfg.HostBind); ip == nil || !ip.IsLoopback() {
		return nil, errors.New("docker runner host_bind must be a loopback IP")
	}
	if cfg.Network == "" {
		cfg.Network = "bridge"
	}
	if cfg.CPUs == "" {
		cfg.CPUs = "1"
	}
	if cfg.Memory == "" {
		cfg.Memory = "1g"
	}
	if cfg.PidsLimit <= 0 {
		cfg.PidsLimit = 256
	}
	if cfg.PortStart <= 0 {
		cfg.PortStart = 42000
	}
	if cfg.PortEnd <= cfg.PortStart || cfg.PortEnd > 65535 {
		cfg.PortEnd = cfg.PortStart + 999
		if cfg.PortEnd > 65535 {
			cfg.PortEnd = 65535
		}
	}
	if cfg.BackupDir == "" {
		cfg.BackupDir = filepath.Join(os.TempDir(), "mote-gateway-backups")
	}
	if cfg.HelperImage == "" {
		cfg.HelperImage = cfg.Image
	}
	return &DockerRunner{cfg: cfg, nextPort: cfg.PortStart}, nil
}

func (r *DockerRunner) docker(ctx context.Context, args ...string) ([]byte, error) {
	return r.dockerWithEnv(ctx, nil, args...)
}

func (r *DockerRunner) dockerWithEnv(ctx context.Context, extraEnv []string, args ...string) ([]byte, error) {
	if r.run != nil {
		return r.run(ctx, args...)
	}
	cmd := exec.CommandContext(ctx, r.cfg.Binary, args...)
	cmd.Env = append(append(os.Environ(), "DOCKER_CLI_HINTS=false"), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := strings.TrimSpace(string(out))
		if len(text) > 4096 {
			text = text[:4096]
		}
		if text == "" {
			return out, fmt.Errorf("docker %s: %w", args[0], err)
		}
		return out, fmt.Errorf("docker %s: %w: %s", args[0], err, text)
	}
	return out, nil
}

func safeWorkerName(id string) (string, error) {
	if id == "" || len(id) > 64 {
		return "", errors.New("invalid workspace id for worker naming")
	}
	for _, ch := range id {
		if !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' {
			return "", fmt.Errorf("workspace id %q contains unsupported characters", id)
		}
	}
	return "mote-ws-" + id, nil
}

func (r *DockerRunner) allocatePort() (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nextPort <= 0 || r.nextPort > r.cfg.PortEnd {
		r.nextPort = r.cfg.PortStart
	}
	for attempt := r.cfg.PortStart; attempt <= r.cfg.PortEnd; attempt++ {
		port := r.nextPort
		r.nextPort++
		if r.nextPort > r.cfg.PortEnd {
			r.nextPort = r.cfg.PortStart
		}
		conn, err := net.Listen("tcp", net.JoinHostPort(r.cfg.HostBind, fmt.Sprint(port)))
		if err == nil {
			_ = conn.Close()
			return port, nil
		}
	}
	return 0, errors.New("no free worker port in configured range")
}

func (r *DockerRunner) containerArgs(spec WorkerSpec, port int, name, volume string) ([]string, error) {
	quotas, err := spec.Quotas.WithDefaults()
	if err != nil {
		return nil, err
	}
	script := "mkdir -p /var/lib/mote/work /var/lib/mote/data /var/lib/mote/config && exec mote serve --host 0.0.0.0 --port 4096 --files --workspace /var/lib/mote/work" + fmt.Sprintf(" --max-upload-bytes %d", quotas.MaxUploadBytes)
	args := []string{
		"run", "-d",
		"--name", name,
		"--label", "mote.workspace=" + spec.WorkspaceID,
		"--label", "mote.tenant=" + spec.TenantID,
		"--restart", "unless-stopped",
		"--cpus", r.cfg.CPUs,
		"--memory", r.cfg.Memory,
		"--pids-limit", fmt.Sprint(r.cfg.PidsLimit),
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
		"--network", r.cfg.Network,
		"-p", fmt.Sprintf("%s:%d:4096", r.cfg.HostBind, port),
		"-v", volume + ":/var/lib/mote",
		"-e", "MOTE_SERVE_TOKEN",
		"-e", "MOTE_DATA_DIR=/var/lib/mote/data",
		"-e", "MOTE_CONFIG_DIR=/var/lib/mote/config",
		"--entrypoint", "/bin/sh",
		r.cfg.Image,
		"-c", script,
	}
	return args, nil
}

// Provision creates a workspace volume and starts one isolated container.
func (r *DockerRunner) Provision(ctx context.Context, spec WorkerSpec) (WorkerInstance, error) {
	name, err := safeWorkerName(spec.WorkspaceID)
	if err != nil {
		return WorkerInstance{}, err
	}
	if strings.TrimSpace(spec.Token) == "" {
		return WorkerInstance{}, errors.New("worker token is required")
	}
	port, err := r.allocatePort()
	if err != nil {
		return WorkerInstance{}, err
	}
	volume := name
	if _, err := r.docker(ctx, "volume", "create", "--label", "mote.workspace="+spec.WorkspaceID, "--label", "mote.tenant="+spec.TenantID, volume); err != nil {
		return WorkerInstance{}, err
	}
	args, err := r.containerArgs(spec, port, name, volume)
	if err != nil {
		_ = r.destroyVolume(ctx, volume)
		return WorkerInstance{}, err
	}
	out, err := r.dockerWithEnv(ctx, []string{"MOTE_SERVE_TOKEN=" + spec.Token}, args...)
	if err != nil {
		_ = r.destroyVolume(ctx, volume)
		return WorkerInstance{}, err
	}
	containerID := strings.TrimSpace(string(out))
	return WorkerInstance{
		URL:         fmt.Sprintf("http://%s", net.JoinHostPort(r.cfg.HostBind, fmt.Sprint(port))),
		ContainerID: containerID,
		Volume:      volume,
	}, nil
}

func isDockerNotFound(out []byte, err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error() + "\n" + string(out))
	return strings.Contains(low, "no such container") || strings.Contains(low, "no such volume") || strings.Contains(low, "no such object")
}

func (r *DockerRunner) destroyVolume(ctx context.Context, volume string) error {
	out, err := r.docker(ctx, "volume", "rm", volume)
	if isDockerNotFound(out, err) {
		return nil
	}
	return err
}

// Destroy removes the workspace container and its named volume idempotently.
func (r *DockerRunner) Destroy(ctx context.Context, inst WorkerInstance) error {
	var errs []error
	if inst.ContainerID != "" {
		// ContainerID may be a full id; remove by id. Volume is separate.
		if out, err := r.docker(ctx, "rm", "-f", inst.ContainerID); err != nil && !isDockerNotFound(out, err) {
			errs = append(errs, err)
		}
	}
	if inst.Volume != "" {
		if err := r.destroyVolume(ctx, inst.Volume); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *DockerRunner) snapshotPath(workspaceID string) (string, string, error) {
	if _, err := safeWorkerName(workspaceID); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(r.cfg.BackupDir, 0o700); err != nil {
		return "", "", err
	}
	name := fmt.Sprintf("%s-%d.tgz", workspaceID, time.Now().UTC().UnixNano())
	return filepath.Join(r.cfg.BackupDir, name), name, nil
}

// Snapshot archives the workspace volume to BackupDir with network disabled.
func (r *DockerRunner) Snapshot(ctx context.Context, inst WorkerInstance) (string, error) {
	if inst.Volume == "" {
		return "", errors.New("worker volume is required for snapshot")
	}
	// Extract workspace id from the volume name for the snapshot filename.
	wsID := strings.TrimPrefix(inst.Volume, "mote-ws-")
	hostPath, name, err := r.snapshotPath(wsID)
	if err != nil {
		return "", err
	}
	script := fmt.Sprintf("tar -czf /backup/%s -C /data .", name)
	_, err = r.docker(ctx, "run", "--rm",
		"--network", "none",
		"--entrypoint", "/bin/sh",
		"-v", inst.Volume+":/data:ro",
		"-v", r.cfg.BackupDir+":/backup",
		r.cfg.HelperImage,
		"-c", script,
	)
	if err != nil {
		return "", err
	}
	return hostPath, nil
}

// Restore replaces the workspace volume contents from a snapshot in BackupDir.
func (r *DockerRunner) Restore(ctx context.Context, inst WorkerInstance, snapshot string) error {
	if inst.Volume == "" {
		return errors.New("worker volume is required for restore")
	}
	absBackup, err := filepath.Abs(r.cfg.BackupDir)
	if err != nil {
		return err
	}
	absSnapshot, err := filepath.Abs(snapshot)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absBackup, absSnapshot)
	if err != nil || !safeSnapshotName(rel) {
		return errors.New("snapshot must be a .tgz file directly inside the backup directory")
	}
	if info, err := os.Stat(absSnapshot); err != nil || !info.Mode().IsRegular() {
		return errors.New("snapshot file not found")
	}
	if inst.ContainerID != "" {
		if _, err := r.docker(ctx, "stop", inst.ContainerID); err != nil {
			return fmt.Errorf("stop worker container before restore: %w", err)
		}
	}
	script := fmt.Sprintf("find /data -mindepth 1 -delete && tar -xzf /backup/%s -C /data", rel)
	_, restoreErr := r.docker(ctx, "run", "--rm",
		"--network", "none",
		"--entrypoint", "/bin/sh",
		"-v", inst.Volume+":/data",
		"-v", absBackup+":/backup:ro",
		r.cfg.HelperImage,
		"-c", script,
	)
	if inst.ContainerID != "" {
		startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		_, startErr := r.docker(startCtx, "start", inst.ContainerID)
		cancel()
		if startErr != nil {
			return errors.Join(restoreErr, fmt.Errorf("restart worker container after restore: %w", startErr))
		}
	}
	return restoreErr
}

func safeSnapshotName(name string) bool {
	if len(name) == 0 || len(name) > 160 || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".tgz") {
		return false
	}
	for _, ch := range name {
		if !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') && !(ch >= '0' && ch <= '9') && ch != '-' && ch != '_' && ch != '.' {
			return false
		}
	}
	return true
}

// WaitReady polls a worker /readyz endpoint until it returns 200 or timeout elapses.
func WaitReady(ctx context.Context, baseURL string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	url := strings.TrimRight(baseURL, "/") + "/readyz"
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("worker readiness returned HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("worker not ready: %w", lastErr)
			}
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
