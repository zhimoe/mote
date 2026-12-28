package runtimeenv

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEnvPlacesManagedInterpreterFirstOnPath(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	m := New(t.TempDir())
	env := m.Env()
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "PATH="+m.pythonBinDir()) {
		t.Fatalf("PATH does not start with managed python bin: %v", env)
	}
	if !strings.Contains(joined, "MOTE_PYTHON="+m.PythonExe()) {
		t.Fatalf("missing MOTE_PYTHON: %v", env)
	}
	if !strings.Contains(joined, "NODE_PATH="+m.NodeModulesDir()) {
		t.Fatalf("missing NODE_PATH: %v", env)
	}
	if dirs := m.ReadOnlyDirs(); len(dirs) != 1 || dirs[0] != m.Root {
		t.Fatalf("ReadOnlyDirs = %v", dirs)
	}
	if dirs := m.WritableDirs(); len(dirs) != 1 || dirs[0] != m.CacheDir() {
		t.Fatalf("WritableDirs = %v", dirs)
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(m.PythonExe(), "Scripts\\python.exe") {
		t.Fatalf("windows managed python path = %q", m.PythonExe())
	}
}

func TestProvisionSkipsWhenDisabled(t *testing.T) {
	t.Setenv("MOTE_DISABLE_RUNTIME_ENV", "1")
	dataDir := t.TempDir()
	m := New(dataDir)
	if err := m.Provision(t.Context()); err != nil {
		t.Fatalf("Provision disabled = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "runtime")); !os.IsNotExist(err) {
		t.Fatalf("disabled provisioning created runtime dir: %v", err)
	}
}

func TestProvisionReportsMissingToolchains(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on a POSIX PATH without tools")
	}
	t.Setenv("MOTE_DISABLE_RUNTIME_ENV", "")
	t.Setenv("PATH", t.TempDir())
	m := New(t.TempDir())
	err := m.Provision(t.Context())
	if err == nil || !strings.Contains(err.Error(), "python") {
		t.Fatalf("Provision error = %v, want missing python report", err)
	}
	if !m.started.Load() {
		t.Fatal("provisioning did not claim start")
	}
	select {
	case <-m.done:
	default:
		t.Fatal("done channel not closed after provisioning")
	}
	if m.Active() {
		t.Fatal("failed provisioning should not report Active() == true")
	}
	if joined := strings.Join(m.Env(), "\n"); strings.Contains(joined, "MOTE_PYTHON=") || strings.Contains(joined, "NODE_PATH=") {
		t.Fatalf("failed provisioning should not export broken MOTE_PYTHON/NODE_PATH: %s", joined)
	}
}

func TestLockSerializesAndReleases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	first, err := acquireLock(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if second, err := acquireLock(ctx, path); err == nil {
		second.release()
		t.Fatal("acquired lock twice")
	}
	first.release()
	third, err := acquireLock(t.Context(), path)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	third.release()
}

func TestToolDirsFromEnv(t *testing.T) {
	t.Setenv("MOTE_TOOLS_DIR", "/opt/mote/tools")
	t.Setenv("PATH", "/usr/bin")
	m := New(t.TempDir())
	env := strings.Join(m.Env(), "\n")
	if !strings.Contains(env, "PATH="+m.pythonBinDir()+string(os.PathListSeparator)) || !strings.Contains(env, "/opt/mote/tools") {
		t.Fatalf("tools dir not added to PATH: %v", env)
	}
	dirs := m.ReadOnlyDirs()
	found := false
	for _, dir := range dirs {
		if dir == "/opt/mote/tools" {
			found = true
		}
	}
	if !found {
		t.Fatalf("ReadOnlyDirs missing tools dir: %v", dirs)
	}
}

func TestDamagedEnvironment(t *testing.T) {
	m := New(t.TempDir())
	if m.nodePackagesPresent() {
		t.Fatal("empty prefix passed")
	}
	for _, name := range NodePackages {
		dir := filepath.Join(m.NodeModulesDir(), name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !m.nodePackagesPresent() {
		t.Fatal("complete prefix rejected")
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.MkdirAll(m.pythonBinDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.PythonExe(), []byte("#!/bin/sh\necho 'missing packages: httpx' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	digest := digestOf(append([]string{envVersion, runtime.GOOS, runtime.GOARCH}, PythonPackages...)...)
	if err := writeMarker(filepath.Join(m.PythonDir(), ".mote-env.json"), digest); err != nil {
		t.Fatal(err)
	}
	if err := m.ensurePython(t.Context()); err == nil || !strings.Contains(err.Error(), "httpx") {
		t.Fatalf("cached probe: %v", err)
	}
}
