//go:build windows

package browser

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// configureBrowserProcess hides the console window on Windows and intentionally
// avoids attaching a JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE Job Object so the
// background agent-browser daemon and Chrome window survive after each short
// CLI invocation (open/snapshot/click) exits.
func configureBrowserProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP
}

func attachBrowserProcess(*exec.Cmd) error { return nil }
func releaseBrowserProcess(*exec.Cmd)      {}
func killBrowserProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
