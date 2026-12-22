//go:build !windows

package coding

import (
	"context"
	"os/exec"
	"sync"

	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/sandbox"
)

var unixShellBin = sync.OnceValue(func() string {
	if bashPath, err := exec.LookPath("bash"); err == nil && bashPath != "" {
		return bashPath
	}
	return "sh"
})

func buildShellCommand(ctx context.Context, sb *sandbox.Sandbox, command string) (*exec.Cmd, error) {
	cmd, err := sb.Command(ctx, unixShellBin(), "-c", command)
	if err != nil {
		return nil, err
	}
	proc.ConfigureGroup(cmd)
	return cmd, nil
}
