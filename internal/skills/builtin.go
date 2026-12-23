package skills

import (
	"embed"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// builtinSkillsVersion must change whenever files under builtin/ change so
// already-materialized copies are replaced.
const builtinSkillsVersion = "1"

//go:embed all:builtin
var builtinFS embed.FS

// BuiltinSkillsDir returns the directory where built-in skills are
// materialized for a data directory. Empty dataDir disables materialization
// (used by unit tests that only exercise user/workspace skills).
func BuiltinSkillsDir(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(dataDir, "builtin-skills", builtinSkillsVersion)
}

// materializeBuiltin writes embedded built-in skills to disk so skill scripts
// have real paths that the model can run, and returns that directory.
func materializeBuiltin(dataDir string) string {
	dir := BuiltinSkillsDir(dataDir)
	if dir == "" {
		return ""
	}
	marker := filepath.Join(dir, ".ready")
	if data, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(data)) == builtinSkillsVersion {
		return dir
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return ""
	}
	tmp, err := os.MkdirTemp(parent, ".builtin-")
	if err != nil {
		return ""
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmp)
		}
	}()
	err = fs.WalkDir(builtinFS, "builtin", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel := strings.TrimPrefix(path, "builtin")
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			return nil
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := builtinFS.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasPrefix(rel, "pdf/scripts/") || strings.HasPrefix(rel, "docx/scripts/") ||
			strings.HasPrefix(rel, "xlsx/scripts/") || strings.HasPrefix(rel, "pptx/scripts/") ||
			strings.HasSuffix(rel, ".sh") {
			mode = 0o755
		}
		return os.WriteFile(target, data, mode)
	})
	if err != nil {
		return ""
	}
	if err := os.WriteFile(filepath.Join(tmp, ".ready"), []byte(builtinSkillsVersion+"\n"), 0o600); err != nil {
		return ""
	}
	// Another workspace process may have materialized concurrently.
	if _, err := os.Stat(marker); err == nil {
		return dir
	}
	if err := os.Rename(tmp, dir); err != nil {
		if _, statErr := os.Stat(marker); statErr == nil {
			return dir
		}
		// Only replace an incomplete target directory (missing .ready) by moving it aside first.
		stale := dir + ".stale." + filepath.Base(tmp)
		if renameErr := os.Rename(dir, stale); renameErr == nil {
			if rmErr := os.RemoveAll(stale); rmErr != nil {
				slog.Debug("remove stale builtin skills dir", "dir", stale, "error", rmErr)
			}
			if err2 := os.Rename(tmp, dir); err2 == nil {
				cleanup = false
				return dir
			}
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			return dir
		}
		slog.Warn("materialize builtin skills failed", "dir", dir, "error", err)
		return ""
	}
	cleanup = false
	return dir
}
