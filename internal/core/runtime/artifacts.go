package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

func (r *Runtime) FilesEnabled() bool { return r.filesEnabled }

var ErrInvalidFilename = errors.New("expected a plain filename")

func validUploadName(name string) bool {
	return len(name) <= 180 && strings.TrimSpace(name) != "" && !strings.HasPrefix(name, ".") &&
		!strings.ContainsAny(name, "/\\:") && strings.IndexFunc(name, unicode.IsControl) < 0 && filepath.IsLocal(name)
}

// A file request can be the first access after restart, before policy hydration.
// Hold modeMu through the write so SetSessionMode cannot interleave.
func (r *Runtime) checkInputWrite(ctx context.Context, sid string) error {
	if !r.filesEnabled || config.IsReadOnlyMode(r.Policy.SessionMode(sid)) {
		return os.ErrPermission
	}
	session, err := r.Store.GetSession(ctx, sid)
	if err != nil {
		return err
	}
	mode, err := config.ParsePermissionMode(session.PermissionMode)
	if err != nil || config.IsReadOnlyMode(mode) {
		return os.ErrPermission
	}
	return nil
}

func (r *Runtime) Upload(ctx context.Context, sid, name string, data []byte) (protocol.Artifact, error) {
	r.uploadMu.RLock()
	defer r.uploadMu.RUnlock()
	var a protocol.Artifact
	r.modeMu.RLock()
	defer r.modeMu.RUnlock()
	if err := r.checkInputWrite(ctx, sid); err != nil {
		return a, err
	}
	if !validUploadName(name) {
		return a, ErrInvalidFilename
	}
	if len(data) > r.Config.Files.MaxUploadBytes {
		return a, fmt.Errorf("upload exceeds %d bytes", r.Config.Files.MaxUploadBytes)
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return a, err
	}
	defer root.Close()
	id := uuid.New().String()
	// A fresh directory prevents uploads from replacing project files or
	// activating configuration or scripts through their original filename.
	dir := "mote-upload-" + id
	if err := root.Mkdir(dir, 0700); err != nil {
		return a, err
	}
	path := filepath.Join(dir, name)
	a = protocol.Artifact{ID: id, SessionID: sid, Name: name, Path: filepath.ToSlash(path), Kind: "input", Size: len(data), SHA256: store.HashBytes(data), CreatedAt: time.Now().UTC()}
	if err = workspace.ReplaceLimited(root, path, workspace.Image{Exists: true, Mode: 0600, Data: data}, r.Config.Files.MaxUploadBytes); err == nil {
		err = r.Store.SaveArtifact(ctx, a, data, r.Config.Files.MaxSessionArtifacts)
	}
	if err != nil {
		_ = root.Remove(path)
		_ = root.Remove(dir)
		return protocol.Artifact{}, err
	}
	return a, nil
}

func (r *Runtime) registerArtifactTool() {
	r.Registry.MustRegister(&tools.FuncTool{
		ToolName: "publish_artifact", ToolDesc: "Publish a generated workspace file for download in the current Web session. Call after creating a requested deliverable.",
		PromptSnippet: "Publish a generated workspace file as a session artifact", PromptGuidelines: []string{"Call publish_artifact for requested deliverables (reports, PDFs, spreadsheets, decks, images, archives) so they appear in Artifacts."},
		Risk: protocol.RiskWrite, ToolParams: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			a, err := r.publishWorkspaceArtifact(ctx, sessionIDFromCtx(ctx), p)
			if err != nil {
				return "", err
			}
			return protocol.MarshalJSONString(a), nil
		},
	})
}

// publishWorkspaceArtifact snapshots a workspace file as an output artifact for its session.
func (r *Runtime) publishWorkspaceArtifact(ctx context.Context, sid, p string) (protocol.Artifact, error) {
	if _, err := r.Store.GetSession(ctx, sid); err != nil {
		return protocol.Artifact{}, err
	}
	rel, err := workspace.Relative(r.Config.Workspace, p)
	if err != nil {
		return protocol.Artifact{}, err
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return protocol.Artifact{}, err
	}
	defer root.Close()
	img, err := workspace.ReadLimited(root, rel, r.Config.Files.MaxUploadBytes)
	if err != nil {
		return protocol.Artifact{}, err
	}
	if !img.Exists {
		return protocol.Artifact{}, os.ErrNotExist
	}
	a := protocol.Artifact{ID: uuid.New().String(), SessionID: sid, Name: filepath.Base(rel), Path: filepath.ToSlash(rel), Kind: "output", Size: len(img.Data), SHA256: store.HashBytes(img.Data), CreatedAt: time.Now().UTC()}
	if err := r.Store.SaveArtifact(ctx, a, img.Data, r.Config.Files.MaxSessionArtifacts); err != nil {
		return protocol.Artifact{}, err
	}
	return a, nil
}

var ErrInvalidInput = errors.New("expected a regular inputs/<filename> file and matching SHA-256")
var ErrUploadSize = errors.New("input exceeds file limit")

// RegisterInput keeps the mounted path for tools and snapshots the verified bytes
// for downloads, just like an HTTP upload. The mount remains platform-owned.
func (r *Runtime) RegisterInput(ctx context.Context, sid, path, digest string) (protocol.Artifact, error) {
	r.uploadMu.RLock()
	defer r.uploadMu.RUnlock()
	var a protocol.Artifact
	r.modeMu.RLock()
	defer r.modeMu.RUnlock()
	if err := r.checkInputWrite(ctx, sid); err != nil {
		return a, err
	}
	name, ok := strings.CutPrefix(path, "inputs/")
	if !ok || !validUploadName(name) || len(digest) != 64 {
		return a, ErrInvalidInput
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return a, err
	}
	defer root.Close()
	inputs, err := openPlainDir(root, "inputs")
	if err != nil {
		return a, ErrInvalidInput
	}
	defer inputs.Close()
	info, err := inputs.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return a, ErrInvalidInput
	}
	if info.Size() > int64(r.Config.Files.MaxUploadBytes) {
		return a, ErrUploadSize
	}
	img, err := workspace.ReadLimited(inputs, name, r.Config.Files.MaxUploadBytes)
	if err != nil || !img.Exists {
		return a, ErrInvalidInput
	}
	hash := store.HashBytes(img.Data)
	if !strings.EqualFold(hash, digest) {
		return a, ErrInvalidInput
	}
	a = protocol.Artifact{ID: uuid.New().String(), SessionID: sid, Name: name, Path: path, Kind: "input", Size: len(img.Data), SHA256: hash, CreatedAt: time.Now().UTC()}
	return a, r.Store.SaveArtifact(ctx, a, img.Data, r.Config.Files.MaxSessionArtifacts)
}

func openPlainDir(root *os.Root, name string) (*os.Root, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, os.ErrInvalid
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		dir.Close()
		return nil, os.ErrInvalid
	}
	return dir, nil
}

// DeleteAndPurge excludes concurrent upload commits between listing and deletion.
// Return a count of retained managed files so cleanup failures are visible.
func (r *Runtime) DeleteAndPurge(ctx context.Context, sid string) (int, error) {
	r.uploadMu.Lock()
	defer r.uploadMu.Unlock()
	items, err := r.Store.ListArtifacts(ctx, sid)
	if err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if err := r.DeleteSession(ctx, sid); err != nil {
		return 0, err
	}
	retained := 0
	for _, a := range items {
		dir := "mote-upload-" + a.ID
		if a.Kind != "input" || !validUploadName(a.Name) || !validUploadName(dir) || a.Path != dir+"/"+a.Name {
			continue
		}
		if err := purgeUpload(root, dir, a); err != nil && !errors.Is(err, os.ErrNotExist) {
			retained++
		}
	}
	return retained, nil
}

func purgeUpload(root *os.Root, dir string, a protocol.Artifact) error {
	d, err := openPlainDir(root, dir)
	if err != nil {
		return err
	}
	defer d.Close()
	img, err := workspace.ReadLimited(d, a.Name, a.Size)
	if err != nil {
		return err
	}
	if img.Exists {
		if store.HashBytes(img.Data) != a.SHA256 {
			return os.ErrInvalid
		}
		if err := d.Remove(a.Name); err != nil {
			return err
		}
	}
	return root.Remove(dir)
}
