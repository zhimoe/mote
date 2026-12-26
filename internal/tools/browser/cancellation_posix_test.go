//go:build !windows

package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/tools"
)

func TestBrowserCancellationKillsProcessGroup(t *testing.T) {
	ws := t.TempDir()
	pidFile := filepath.Join(ws, "child.pid")
	bin := writeStub(t, ws, `case " $* " in
  *" snapshot "*)
    sleep 30 &
    echo $! > `+fmt.Sprintf("%q", pidFile)+`
    wait
    ;;
esac
`)
	reg := tools.NewRegistry()
	mgr := Register(reg, config.WebToolsConfig{BrowserEnabled: true, BrowserBinary: bin}, ws, true,
		func(context.Context) string { return "s" }, nil)
	defer mgr.CloseSession("")
	tool, _ := reg.Get("browser")
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), sidKey{}, "s"), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tool.Execute(ctx, map[string]any{"action": "snapshot"})
		done <- err
	}()
	// Cancel only after the shell has started its child and published its PID.
	var pid int
	for pid <= 0 {
		select {
		case err := <-done:
			t.Fatalf("snapshot exited before child was ready: %v", err)
		case <-ctx.Done():
			t.Fatal("child startup timed out")
		case <-time.After(10 * time.Millisecond):
			data, err := os.ReadFile(pidFile)
			if err == nil {
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			}
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("snapshot error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not stop")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d survived browser cancellation", pid)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
