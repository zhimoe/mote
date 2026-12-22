package coding

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/tools"
)

func TestRunCommandStructuredExitStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses POSIX sh")
	}
	ws := t.TempDir()
	reg := tools.NewRegistry()
	mgr := NewShellManager()
	t.Cleanup(mgr.CloseAll)
	RegisterShell(reg, ws, nil, mgr)

	rc, ok := reg.Get("run_command")
	if !ok {
		t.Fatalf("run_command not registered")
	}

	// 1. Success.
	out, err := rc.Execute(t.Context(), map[string]any{"command": "echo hello"})
	if err != nil {
		t.Fatalf("expected success, got err=%v", err)
	}
	if !strings.Contains(out, "hello") {
		t.Fatalf("unexpected output: %q", out)
	}

	// 2. Non-zero exit returns *CommandError with exit code and output.
	_, err = rc.Execute(t.Context(), map[string]any{"command": "echo oops && exit 7"})
	if err == nil {
		t.Fatalf("expected error on non-zero exit")
	}
	cmdErr, ok := errors.AsType[*CommandError](err)
	if !ok {
		t.Fatalf("expected *CommandError, got %T: %v", err, err)
	}
	if cmdErr.Status != "exit_error" || cmdErr.ExitCode != 7 {
		t.Fatalf("unexpected CommandError status=%q exit_code=%d", cmdErr.Status, cmdErr.ExitCode)
	}
	if !strings.Contains(cmdErr.Output, "oops") || !strings.Contains(cmdErr.Error(), "exit_code=7") {
		t.Fatalf("expected output and exit code in error: %q", cmdErr.Error())
	}

	// 3. Timeout returns *CommandError with status=timeout.
	_, err = rc.Execute(t.Context(), map[string]any{"command": "sleep 5", "timeout_sec": 1})
	if err == nil {
		t.Fatalf("expected timeout error")
	}
	cmdErr, ok = errors.AsType[*CommandError](err)
	if !ok {
		t.Fatalf("expected *CommandError on timeout, got %T: %v", err, err)
	}
	if cmdErr.Status != "timeout" {
		t.Fatalf("expected status=timeout, got %q", cmdErr.Status)
	}
}

func TestShellBoundedOutputBgTimeoutAndRetention(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses POSIX sh")
	}
	ws := t.TempDir()
	reg := tools.NewRegistry()
	mgr := NewShellManager()
	mgr.second = 100 * time.Millisecond
	mgr.maxOutputBytes = 128
	mgr.maxRetained = 3
	t.Cleanup(mgr.CloseAll)
	RegisterShell(reg, ws, nil, mgr)

	rc, _ := reg.Get("run_command")
	bo, _ := reg.Get("bash_output")

	// 1. Foreground output exceeding cap is truncated.
	out, err := rc.Execute(t.Context(), map[string]any{"command": "head -c 512 /dev/zero | tr '\\0' 'A'"})
	if err != nil {
		t.Fatalf("bounded output command failed: %v", err)
	}
	if !strings.Contains(out, "[output truncated:") {
		t.Fatalf("expected truncation marker, got %q", out)
	}

	// 2. Background job obeys timeout_sec and terminates.
	res, err := rc.Execute(t.Context(), map[string]any{"command": "sleep 10", "background": true, "timeout_sec": 1})
	if err != nil {
		t.Fatalf("start bg job: %v", err)
	}
	jobID := strings.TrimPrefix(res, "Started background job ")
	mgr.background.Wait()
	statusOut, err := bo.Execute(t.Context(), map[string]any{"job_id": jobID})
	if err != nil || !strings.Contains(statusOut, "[timed_out]") {
		t.Fatalf("expected bg job to time out, got status=%q err=%v", statusOut, err)
	}

	// 3. Completing more jobs than maxRetained evicts old finished jobs and bounds retained bytes.
	for range 6 {
		if _, err := rc.Execute(t.Context(), map[string]any{
			"command":    "head -c 512 /dev/zero | tr '\\0' 'B'",
			"background": true,
		}); err != nil {
			t.Fatalf("start bg job: %v", err)
		}
	}
	mgr.background.Wait()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if len(mgr.jobs) > mgr.maxRetained {
		t.Fatalf("retained %d jobs", len(mgr.jobs))
	}
	for _, j := range mgr.jobs {
		if !j.done || j.buf.Len() > mgr.maxOutputBytes {
			t.Fatal("invalid retained job")
		}
	}
}

func TestShellJobListingAndOwnerScope(t *testing.T) {
	mgr := NewShellManager()
	defer mgr.CloseAll()
	r := tools.NewRegistry()
	RegisterShell(r, t.TempDir(), nil, mgr)
	shell, _ := r.Get("run_command")
	owner := tools.WithScope(t.Context(), "owner", nil)
	res, err := shell.Execute(owner, map[string]any{"command": "echo hello", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimPrefix(res, "Started background job ")
	mgr.background.Wait()

	jobs := mgr.ListJobs("owner")
	if len(jobs) != 1 || jobs[0].ID != id || jobs[0].Command != "echo hello" {
		t.Fatalf("jobs = %+v", jobs)
	}
	if len(mgr.ListJobs("other")) != 0 {
		t.Fatal("owner filter leaked jobs")
	}
	out, info, err := mgr.JobOutput("owner", id)
	if err != nil || !strings.Contains(out, "hello") || info.Status == "running" {
		t.Fatalf("output = %q, info=%+v, err=%v", out, info, err)
	}
	if _, _, err := mgr.JobOutput("other", id); err == nil {
		t.Fatal("cross-owner output allowed")
	}
	if err := mgr.KillJob("other", id); err == nil {
		t.Fatal("cross-owner kill allowed")
	}
	if err := mgr.KillJob("owner", id); err != nil {
		t.Fatal(err)
	}
}

func TestRunCommandPreservesLogicalPWDAndBlocksSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses POSIX sh and symlinks")
	}
	base := t.TempDir()
	realWS := filepath.Join(base, "real-ws")
	if err := os.MkdirAll(realWS, 0755); err != nil {
		t.Fatal(err)
	}
	linkWS := filepath.Join(base, "link-ws")
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	escapeLink := filepath.Join(realWS, "escape")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}

	reg := tools.NewRegistry()
	mgr := NewShellManager()
	t.Cleanup(mgr.CloseAll)
	RegisterShell(reg, linkWS, nil, mgr)
	rc, _ := reg.Get("run_command")

	// Logical PWD should match the symlinked workspace path passed to RegisterShell.
	out, err := rc.Execute(t.Context(), map[string]any{"command": "pwd"})
	if err != nil {
		t.Fatalf("pwd failed: %v", err)
	}
	gotPWD := strings.TrimSpace(out)
	if gotPWD != linkWS {
		t.Fatalf("expected logical PWD %q, got %q", linkWS, gotPWD)
	}

	// Symlink escaping the workspace as cwd must still be blocked.
	if _, err := rc.Execute(t.Context(), map[string]any{"cwd": "escape", "command": "pwd"}); err == nil {
		t.Fatal("expected symlink escape cwd to be rejected")
	}
}
