package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

var ErrRollback = errors.New("rollback incomplete; inspect pending snapshots")

func equalImage(a, b Image) bool {
	mask := os.FileMode(0777)
	if runtime.GOOS == "windows" {
		// Windows exposes only the read-only attribute through Chmod.
		mask = 0200
	}
	return a.Exists == b.Exists && (!a.Exists || a.Mode&mask == b.Mode&mask && bytes.Equal(a.Data, b.Data))
}

// ApplyBatch checks every preimage, rechecks it immediately before replacement,
// and compensates in reverse order on failure. Readers can see intermediate files.
func ApplyBatch(ctx context.Context, root *os.Root, changes []Change, finish func() error) error {
	names := make([]string, len(changes))
	seen := map[string]bool{}
	check := func(name string, want Image) error {
		got, err := Read(root, name)
		if err != nil {
			return err
		}
		if !equalImage(got, want) {
			return fmt.Errorf("file changed during operation: %s", name)
		}
		return nil
	}
	for i, c := range changes {
		name, err := Relative(root.Name(), c.Path)
		if err != nil {
			return err
		}
		if seen[name] || name == "." || len(c.After.Data) > MaxFileBytes {
			return fmt.Errorf("invalid, duplicate or oversized change: %s", name)
		}
		for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
			info, err := root.Lstat(dir)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil && !info.IsDir() {
				return fmt.Errorf("expected directory: %s", dir)
			}
		}
		seen[name] = true
		names[i] = name
		if err := check(name, c.Before); err != nil {
			return err
		}
	}
	rollback := func(n int, cause error) error {
		for i := n - 1; i >= 0; i-- {
			c := changes[i]
			err := check(names[i], c.After)
			if err == nil {
				err = Replace(root, names[i], c.Before)
			}
			if err != nil {
				cause = errors.Join(cause, ErrRollback, err)
			}
		}
		return cause
	}
	for i, c := range changes {
		if err := ctx.Err(); err != nil {
			return rollback(i, err)
		}
		if err := check(names[i], c.Before); err != nil {
			return rollback(i, err)
		}
		if err := Replace(root, names[i], c.After); err != nil {
			return rollback(i, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return rollback(len(changes), err)
	}
	if finish != nil {
		if err := finish(); err != nil {
			return rollback(len(changes), err)
		}
	}
	return nil
}
