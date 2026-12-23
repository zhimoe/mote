//go:build darwin

package clipboard

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Read returns the PNG currently on the macOS clipboard.
func Read(ctx context.Context) (Image, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if path, err := exec.LookPath("pngpaste"); err == nil {
		if out, err := runCommand(ctx, path, "-"); err == nil {
			return validate(out)
		}
	}

	path, err := appleScriptImage(ctx)
	if err != nil {
		return Image{}, err
	}
	defer func() { _ = os.Remove(path) }()
	f, err := os.Open(path)
	if err != nil {
		return Image{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxImageBytes+1))
	closeErr := f.Close()
	if err != nil {
		return Image{}, err
	}
	if closeErr != nil {
		return Image{}, closeErr
	}
	return validate(data)
}

func appleScriptImage(ctx context.Context) (string, error) {
	f, err := os.CreateTemp("", "mote-clipboard-*.png")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	script := fmt.Sprintf(`set pngData to the clipboard as «class PNGf»
set outFile to open for access POSIX file "%s" with write permission
set eof outFile to 0
write pngData to outFile
close access outFile`, appleScriptString(path))
	if _, err := runCommand(ctx, "osascript", "-e", script); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("no PNG image found on macOS clipboard: %w", err)
	}
	return path, nil
}

func appleScriptString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `"`, `\"`)
}
