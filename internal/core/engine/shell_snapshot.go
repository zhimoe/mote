package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

// Never interpret a partial scan as deletions. Only record files the session
// can read and overwrite without elevating permissions.
func (e *Engine) shellImages(ctx context.Context, sid, mode string) (result map[string]workspace.Image, retErr error) {
	ws := e.cfg.Workspace
	root, err := os.OpenRoot(ws)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	images := map[string]workspace.Image{}
	remaining := 64 << 20
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			switch strings.ToLower(d.Name()) {
			case ".git", ".mote", "node_modules", ".venv", "target", "dist", "build", "vendor", "__pycache__":
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel := filepath.FromSlash(path)
		if security.IsSensitiveWorkspacePath(ws, rel) {
			return nil
		}
		args := map[string]any{"path": rel}
		if dec, _ := e.policy.EvaluateMode(mode, sid, "read_file", protocol.RiskRead, args, false); dec != security.DecisionAllow {
			return nil
		}
		if dec, _ := e.policy.EvaluateMode(mode, sid, "write_file", protocol.RiskWrite, args, false); dec != security.DecisionAllow {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > workspace.MaxFileBytes || info.Size() > int64(remaining) || len(images) >= 10000 {
			return errors.New("workspace exceeds shell snapshot budget")
		}
		img, err := workspace.Read(root, rel)
		if err != nil {
			return err
		}
		if !img.Exists {
			return fmt.Errorf("workspace changed during scan: %s", rel)
		}
		images[rel] = img
		remaining -= len(img.Data)
		return nil
	})
	return images, err
}

func (e *Engine) recordShell(ctx context.Context, sid, mode string, before map[string]workspace.Image) (int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	after, err := e.shellImages(ctx, sid, mode)
	if err != nil {
		return 0, err
	}
	names := maps.Clone(before)
	maps.Copy(names, after)
	var changes []workspace.Change
	for _, path := range slices.Sorted(maps.Keys(names)) {
		a, b := before[path], after[path]
		if a.Exists == b.Exists && a.Mode == b.Mode && bytes.Equal(a.Data, b.Data) {
			continue
		}
		changes = append(changes, workspace.Change{Path: path, Before: a, After: b})
		tools.FileStateCacheFrom(ctx).RecordDelete(path)
	}
	if len(changes) == 0 {
		return 0, nil
	}
	return len(changes), e.Journal(ctx, sid, changes, func() error { return nil })
}
