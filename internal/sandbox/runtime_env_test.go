package sandbox

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/config"
)

func TestMergeEnvironmentReplacesDuplicates(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/home/u", "LANG=C"}
	extra := []string{"PATH=/managed/bin:/usr/bin", "NODE_PATH=/managed/node"}
	env := MergeEnvironment(base, extra)
	joined := strings.Join(env, "\n")
	pathEntries := 0
	for _, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			pathEntries++
		}
	}
	if pathEntries != 1 {
		t.Fatalf("duplicate PATH kept: %v", env)
	}
	if !strings.Contains(joined, "PATH=/managed/bin:/usr/bin") || !strings.Contains(joined, "NODE_PATH=/managed/node") {
		t.Fatalf("overrides missing: %v", env)
	}
	if !strings.Contains(joined, "HOME=/home/u") || !strings.Contains(joined, "LANG=C") {
		t.Fatalf("base env dropped: %v", env)
	}
}

func TestRuntimeEnvironmentReachesShellCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh")
	}
	s := New(t.TempDir(), config.SandboxConfig{Mode: "off"})
	s.SetRuntimeEnv(
		[]string{"PATH=/managed/python/bin:/usr/bin:/bin", "NODE_PATH=/managed/node_modules", "MOTE_RUNTIME_ENV=/managed", "MOTE_PYTHON=/managed/python/bin/python"},
		[]string{"/managed"}, []string{"/managed/cache"}, nil,
	)
	cmd, err := s.Command(context.Background(), "sh", "-c", `printf '%s|%s|%s' "$PATH" "$NODE_PATH" "$MOTE_PYTHON"`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("command failed: %v: %s", err, out)
	}
	got := string(out)
	if !strings.HasPrefix(got, "/managed/python/bin:") || !strings.Contains(got, "|/managed/node_modules|/managed/python/bin/python") {
		t.Fatalf("runtime env not applied: %q", got)
	}
}

func TestSeatbeltProfileAllowsRuntimeCacheWrites(t *testing.T) {
	s := New("/workspace", config.SandboxConfig{Mode: "workspace-write"})
	s.writableDirs = []string{"/data/mote/runtime/cache"}
	profile := s.buildSeatbeltProfile("workspace-write")
	if !strings.Contains(profile, `(allow file-write* (subpath "/data/mote/runtime/cache"))`) {
		t.Fatalf("runtime cache not writable in seatbelt profile:\n%s", profile)
	}
}
