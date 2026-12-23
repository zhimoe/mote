package security

import (
	"encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/gofrs/flock"

	"github.com/zhimoe/mote/internal/config"
)

func canonicalWorkspacePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real), nil
	}
	return filepath.Clean(abs), nil
}

func sameWorkspacePath(a, b string) bool {
	if ra, err := canonicalWorkspacePath(a); err == nil {
		a = ra
	} else {
		a = filepath.Clean(a)
	}
	if rb, err := canonicalWorkspacePath(b); err == nil {
		b = rb
	} else {
		b = filepath.Clean(b)
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

type trustFile struct {
	TrustedWorkspaces []string `json:"trusted_workspaces"`
}

func trustFilePath() string {
	return filepath.Join(config.ConfigDir(), "trust.json")
}

func withTrustLock(fn func() error) error {
	path := trustFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	fl := flock.New(path + ".lock")
	if err := fl.Lock(); err != nil {
		return err
	}
	defer func() {
		if err := fl.Unlock(); err != nil {
			slog.Debug("unlock trust lockfile", "error", err)
		}
	}()
	return fn()
}

// IsWorkspaceTrusted returns true if the canonical workspace path is recorded in trust.json.
func IsWorkspaceTrusted(workspace string) bool {
	abs, err := canonicalWorkspacePath(workspace)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(trustFilePath())
	if err != nil {
		return false
	}
	var tf trustFile
	if err := json.Unmarshal(data, &tf); err != nil {
		return false
	}
	return slices.ContainsFunc(tf.TrustedWorkspaces, func(p string) bool {
		return sameWorkspacePath(p, abs)
	})
}

func loadTrustFile() (trustFile, error) {
	path := trustFilePath()
	var tf trustFile
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return tf, nil
		}
		return tf, err
	}
	if err := json.Unmarshal(data, &tf); err != nil {
		return trustFile{}, err
	}
	return tf, nil
}

func saveTrustFile(tf trustFile) error {
	path := trustFilePath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(tf)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".trust-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// TrustWorkspace persists workspace as trusted in ~/.config/mote/trust.json.
func TrustWorkspace(workspace string) error {
	abs, err := canonicalWorkspacePath(workspace)
	if err != nil {
		return err
	}
	return withTrustLock(func() error {
		tf, err := loadTrustFile()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(tf.TrustedWorkspaces, func(p string) bool {
			return sameWorkspacePath(p, abs)
		}) {
			tf.TrustedWorkspaces = append(tf.TrustedWorkspaces, abs)
			slices.Sort(tf.TrustedWorkspaces)
		}
		return saveTrustFile(tf)
	})
}

// UntrustWorkspace removes workspace from the trusted list.
func UntrustWorkspace(workspace string) error {
	abs, err := canonicalWorkspacePath(workspace)
	if err != nil {
		return err
	}
	return withTrustLock(func() error {
		tf, err := loadTrustFile()
		if err != nil {
			return err
		}
		tf.TrustedWorkspaces = slices.DeleteFunc(tf.TrustedWorkspaces, func(p string) bool {
			return sameWorkspacePath(p, abs)
		})
		return saveTrustFile(tf)
	})
}
