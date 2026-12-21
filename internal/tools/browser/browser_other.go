//go:build !windows

package browser

import (
	"os/exec"

	"github.com/zhimoe/mote/internal/proc"
)

func configureBrowserProcess(cmd *exec.Cmd) { proc.ConfigureGroup(cmd) }
func attachBrowserProcess(cmd *exec.Cmd) error {
	return proc.AttachGroup(cmd)
}
func releaseBrowserProcess(cmd *exec.Cmd) { proc.ReleaseGroup(cmd) }
func killBrowserProcess(cmd *exec.Cmd) error {
	return proc.KillGroup(cmd)
}
