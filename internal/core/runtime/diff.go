package runtime

import (
	"bytes"
	"context"
	goruntime "runtime"
	"strings"

	"github.com/zhimoe/mote/internal/diff"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

const defaultMaxDiffPreviewBytes = 256 << 10

func sameWorkspacePath(a, b string) bool {
	if goruntime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// SessionChanges returns finalized file snapshots for a session in the current workspace.
func (r *Runtime) SessionChanges(ctx context.Context, sessionID, messageID string) ([]protocol.FileSnapshot, error) {
	sess, err := r.Store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return nil, store.ErrNotFound
	}
	snaps, err := r.Store.ListFileSnapshots(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]protocol.FileSnapshot, 0, len(snaps))
	for _, sn := range snaps {
		if sn.Pending {
			continue
		}
		if messageID != "" && sn.MessageID != messageID {
			continue
		}
		out = append(out, sn)
	}
	return out, nil
}

// SessionDiff builds session-scoped unified diffs from persisted before/after blobs without requiring Git.
func (r *Runtime) SessionDiff(ctx context.Context, sessionID, messageID string, maxPreviewBytes int) (protocol.SessionDiff, error) {
	if maxPreviewBytes <= 0 {
		maxPreviewBytes = defaultMaxDiffPreviewBytes
	}
	snaps, err := r.SessionChanges(ctx, sessionID, messageID)
	if err != nil {
		return protocol.SessionDiff{}, err
	}
	out := protocol.SessionDiff{
		SessionID: sessionID,
		Files:     make([]protocol.FileDiff, 0, len(snaps)),
	}
	for _, sn := range snaps {
		fd := protocol.FileDiff{
			SnapshotID: sn.ID,
			MessageID:  sn.MessageID,
			Path:       sn.Path,
			Status:     "modified",
		}
		switch {
		case !sn.BeforeExist && sn.AfterExist:
			fd.Status = "added"
		case sn.BeforeExist && !sn.AfterExist:
			fd.Status = "deleted"
		}
		var beforeData, afterData []byte
		if sn.BeforeExist && sn.BeforeHash != "" {
			data, err := r.Store.GetBlob(ctx, sn.BeforeHash)
			if err != nil {
				fd.Truncated = true
				out.Files = append(out.Files, fd)
				continue
			}
			beforeData = data
		}
		if sn.AfterExist && sn.AfterHash != "" {
			data, err := r.Store.GetBlob(ctx, sn.AfterHash)
			if err != nil {
				fd.Truncated = true
				out.Files = append(out.Files, fd)
				continue
			}
			afterData = data
		}
		if len(beforeData) > maxPreviewBytes || len(afterData) > maxPreviewBytes {
			fd.Truncated = true
			out.Files = append(out.Files, fd)
			continue
		}
		if bytes.IndexByte(beforeData, 0) >= 0 || bytes.IndexByte(afterData, 0) >= 0 {
			fd.Binary = true
			out.Files = append(out.Files, fd)
			continue
		}
		patch := diff.Unified(sn.Path, string(beforeData), string(afterData))
		fd.Patch = patch
		for line := range strings.SplitSeq(patch, "\n") {
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ") {
				fd.Additions++
			} else if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "--- ") {
				fd.Deletions++
			}
		}
		out.Files = append(out.Files, fd)
	}
	return out, nil
}

// PreviewRewind runs a read-only preflight check for rewinding sessionID to targetMsgID.
func (r *Runtime) PreviewRewind(ctx context.Context, sessionID, targetMsgID string) (protocol.RewindPreview, error) {
	sess, err := r.Store.GetSession(ctx, sessionID)
	if err != nil {
		return protocol.RewindPreview{}, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return protocol.RewindPreview{}, store.ErrNotFound
	}
	return r.engine.PreviewRewind(ctx, sessionID, targetMsgID)
}
