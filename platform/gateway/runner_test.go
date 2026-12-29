package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDockerRunnerProvisionIsolationDestroySnapshotRestore(t *testing.T) {
	if _, err := NewDockerRunner(DockerConfig{}); err == nil {
		t.Fatal("accepted missing image")
	}
	if _, err := NewDockerRunner(DockerConfig{Image: "mote", HostBind: "0.0.0.0"}); err == nil {
		t.Fatal("accepted non-loopback host bind")
	}
	backupDir := t.TempDir()
	runner, err := NewDockerRunner(DockerConfig{
		Image: "mote:test", Network: "mote-workers", BackupDir: backupDir,
		PortStart: 43500, PortEnd: 43520, CPUs: "2", Memory: "2g", PidsLimit: 128,
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	runner.run = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "run" {
			return []byte("container-abc\n"), nil
		}
		return nil, nil
	}
	if _, err := runner.Provision(context.Background(), WorkerSpec{WorkspaceID: "../evil", TenantID: "t", Token: "tok"}); err == nil {
		t.Fatal("accepted unsafe workspace id")
	}
	inst, err := runner.Provision(context.Background(), WorkerSpec{WorkspaceID: "ws-1", TenantID: "tenant-1", Token: "secret-worker-token"})
	if err != nil {
		t.Fatal(err)
	}
	if inst.ContainerID != "container-abc" || inst.Volume != "mote-ws-ws-1" {
		t.Fatalf("instance = %+v", inst)
	}
	u, err := url.Parse(inst.URL)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatalf("worker url = %q err=%v", inst.URL, err)
	}
	if len(calls) != 2 {
		t.Fatalf("docker calls = %d: %v", len(calls), calls)
	}
	if !slices.Contains(calls[0], "volume") || !slices.Contains(calls[0], "mote-ws-ws-1") || !slices.Contains(calls[0], "mote.tenant=tenant-1") {
		t.Fatalf("volume create call = %v", calls[0])
	}
	run := calls[1]
	joined := strings.Join(run, "\x00")
	for _, want := range []string{
		"run", "-d", "--name", "mote-ws-ws-1",
		"--label", "mote.workspace=ws-1", "--label", "mote.tenant=tenant-1",
		"--restart", "unless-stopped", "--cpus", "2", "--memory", "2g", "--pids-limit", "128",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
		"--network", "mote-workers",
		"-v", "mote-ws-ws-1:/var/lib/mote",
		"-e", "MOTE_SERVE_TOKEN",
		"-e", "MOTE_DATA_DIR=/var/lib/mote/data",
		"-e", "MOTE_CONFIG_DIR=/var/lib/mote/config",
		"--entrypoint", "/bin/sh", "mote:test",
	} {
		if !slices.Contains(run, want) {
			t.Errorf("docker run missing %q in %v", want, run)
		}
	}
	if strings.Contains(joined, "secret-worker-token") {
		t.Errorf("docker run args leaked worker token in argv: %v", run)
	}
	if !strings.Contains(joined, "-p\x00127.0.0.1:"+u.Port()+":4096") {
		t.Errorf("published port not bound to loopback: %v", run)
	}
	if !strings.Contains(joined, "mote serve --host 0.0.0.0 --port 4096 --files --workspace /var/lib/mote/work --max-upload-bytes 52428800") {
		t.Errorf("worker command missing: %v", run)
	}
	if strings.Contains(joined, "container-abc") {
		t.Fatal("container id used in provision args")
	}

	calls = nil
	if err := runner.Destroy(context.Background(), inst); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || !slices.Equal(calls[0], []string{"rm", "-f", "container-abc"}) || !slices.Equal(calls[1], []string{"volume", "rm", "mote-ws-ws-1"}) {
		t.Fatalf("destroy calls = %v", calls)
	}

	// Idempotent retry when container/volume were already removed externally.
	origRun := runner.run
	runner.run = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "rm" {
			return []byte("Error response from daemon: No such container: container-abc\n"), os.ErrNotExist
		}
		if len(args) > 1 && args[0] == "volume" && args[1] == "rm" {
			return []byte("Error response from daemon: get mote-ws-ws-1: no such volume\n"), os.ErrNotExist
		}
		return nil, nil
	}
	if err := runner.Destroy(context.Background(), inst); err != nil {
		t.Fatalf("expected Destroy to be idempotent on already-removed resources, got %v", err)
	}
	runner.run = origRun

	calls = nil
	snapshot, err := runner.Snapshot(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(snapshot) != backupDir || !strings.HasPrefix(filepath.Base(snapshot), "ws-1-") || !strings.HasSuffix(snapshot, ".tgz") {
		t.Fatalf("snapshot path = %q", snapshot)
	}
	if len(calls) != 1 {
		t.Fatalf("snapshot calls = %v", calls)
	}
	snapJoin := strings.Join(calls[0], "\x00")
	for _, want := range []string{"run", "--rm", "--network", "none", "-v", "mote-ws-ws-1:/data:ro", "-v", backupDir + ":/backup", "tar -czf /backup/" + filepath.Base(snapshot)} {
		if !strings.Contains(snapJoin, strings.ReplaceAll(want, " ", "\x00")) && !strings.Contains(snapJoin, want) {
			t.Errorf("snapshot missing %q in %v", want, calls[0])
		}
	}
	if err := os.WriteFile(snapshot, []byte("tarfixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls = nil
	if err := runner.Restore(context.Background(), inst, snapshot); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || !slices.Equal(calls[0], []string{"stop", "container-abc"}) || !slices.Equal(calls[2], []string{"start", "container-abc"}) {
		t.Fatalf("restore calls = %v", calls)
	}
	restoreJoin := strings.Join(calls[1], "\x00")
	if !strings.Contains(restoreJoin, "mote-ws-ws-1:/data") || !strings.Contains(restoreJoin, backupDir+":/backup:ro") || !strings.Contains(restoreJoin, "tar -xzf /backup/"+filepath.Base(snapshot)) {
		t.Fatalf("restore args = %v", calls[1])
	}
	outside := filepath.Join(t.TempDir(), "evil.tgz")
	_ = os.WriteFile(outside, []byte("x"), 0o600)
	weird := filepath.Join(backupDir, "bad;echo.tgz")
	_ = os.WriteFile(weird, []byte("x"), 0o600)
	for _, bad := range []string{outside, filepath.Join(backupDir, "sub", "nested.tgz"), filepath.Join(backupDir, "..", filepath.Base(backupDir), "x.tgz"), filepath.Join(backupDir, "not-tar.zip"), weird} {
		if err := runner.Restore(context.Background(), inst, bad); err == nil {
			t.Errorf("restore accepted snapshot %q", bad)
		}
	}
}

func TestWaitReadyPollsUntilSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := WaitReady(context.Background(), srv.URL, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if calls.Load() < 3 {
		t.Fatalf("ready calls = %d", calls.Load())
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer bad.Close()
	if err := WaitReady(context.Background(), bad.URL, 250*time.Millisecond); err == nil {
		t.Fatal("WaitReady succeeded against unready worker")
	}
}
