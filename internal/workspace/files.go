// Package workspace confines built-in file operations to a selected directory.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"uuid"
)

const MaxFileBytes = 8 << 20

type Image struct {
	Data   []byte
	Mode   os.FileMode
	Exists bool
}

type Change struct {
	Path          string
	Before, After Image
}

// Journal must persist the entire intent before invoking apply, including both
// sides of a move. A pending intent is recoverable from the two image hashes.
type Journal func(context.Context, []Change, func() error) error

// SamePath compares two workspace root paths, folding ASCII/Unicode case on Windows.
func SamePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func Relative(root, name string) (string, error) {
	if filepath.IsAbs(name) {
		rel, err := filepath.Rel(root, name)
		if err == nil && filepath.IsLocal(filepath.Clean(rel)) {
			return filepath.Clean(rel), nil
		}
		// Handle parent-directory symlink aliases (such as macOS /tmp vs /private/tmp)
		// while still rejecting any path whose existing ancestor resolves outside root.
		if evalRoot, rootErr := filepath.EvalSymlinks(root); rootErr == nil {
			resolvedName := resolveExistingAncestor(name)
			if rel2, relErr := filepath.Rel(evalRoot, resolvedName); relErr == nil && filepath.IsLocal(filepath.Clean(rel2)) {
				return filepath.Clean(rel2), nil
			}
		}
		if err != nil {
			return "", err
		}
		name = rel
	}
	name = filepath.Clean(name)
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("path outside workspace: %q", name)
	}
	return name, nil
}

func resolveExistingAncestor(abs string) string {
	cur := filepath.Clean(abs)
	var tail []string
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return filepath.Clean(real)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// Read uses the same open directory handle as the subsequent change.
func Read(root *os.Root, name string) (Image, error) {
	return ReadLimited(root, name, MaxFileBytes)
}

func ReadLimited(root *os.Root, name string, limit int) (Image, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return Image{}, nil
	}
	if err != nil {
		return Image{}, err
	}
	if !info.Mode().IsRegular() {
		return Image{}, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return Image{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return Image{}, err
	}
	if len(data) > limit {
		return Image{}, fmt.Errorf("%s exceeds %d bytes", name, limit)
	}
	return Image{Data: data, Exists: true, Mode: info.Mode().Perm()}, nil
}

// Replace uses a sibling temporary file, so a failed write never truncates the target.
func Replace(root *os.Root, name string, img Image) error {
	return ReplaceLimited(root, name, img, MaxFileBytes)
}

func ReplaceLimited(root *os.Root, name string, img Image, limit int) error {
	if !img.Exists {
		return root.Remove(name)
	}
	if len(img.Data) > limit {
		return fmt.Errorf("file exceeds %d bytes", limit)
	}
	dir := filepath.Dir(name)
	if err := root.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".mote-"+uuid.New().String())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(img.Data)
	if err == nil {
		err = f.Chmod(img.Mode.Perm())
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}
