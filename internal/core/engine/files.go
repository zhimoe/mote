package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/workspace"
)

type messageKey struct{}

// ReserveSession excludes turns and other maintenance until release is called.
func (e *Engine) ReserveSession(sid string) (func(), error) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	if _, busy := e.cancels[sid]; busy {
		return nil, fmt.Errorf("%w: %s", ErrSessionBusy, sid)
	}
	e.cancels[sid] = nil
	return func() { e.activeMu.Lock(); delete(e.cancels, sid); e.activeMu.Unlock() }, nil
}

func (e *Engine) snapshotPath(raw string) string {
	if e.cfg.Workspace != "" {
		if rel, err := workspace.Relative(e.cfg.Workspace, raw); err == nil {
			return rel
		}
	}
	return raw
}

func (e *Engine) Journal(ctx context.Context, sid string, changes []workspace.Change, apply func() error) error {
	msgID, _ := ctx.Value(messageKey{}).(string)
	if sid == "" || msgID == "" {
		return errors.New("file mutation requires an active message")
	}
	e.fileMu.Lock()
	defer e.fileMu.Unlock()
	snaps := make([]protocol.FileSnapshot, 0, len(changes))
	ids := make([]string, 0, len(changes))
	for _, change := range changes {
		snap := protocol.FileSnapshot{ID: uuid.New().String(), SessionID: sid, MessageID: msgID, Path: e.snapshotPath(change.Path), BeforeExist: change.Before.Exists, AfterExist: change.After.Exists, Pending: true, CreatedAt: time.Now().UTC()}
		if change.Before.Exists {
			hash, err := e.store.PutBlob(ctx, change.Before.Data)
			if err != nil {
				return fmt.Errorf("persist before-image: %w", err)
			}
			snap.BeforeHash = hash
			snap.BeforeMode = new(uint32(change.Before.Mode.Perm()))
		}
		if change.After.Exists {
			if len(change.After.Data) > workspace.MaxFileBytes {
				return fmt.Errorf("snapshot too large: %s", change.Path)
			}
			hash, err := e.store.PutBlob(ctx, change.After.Data)
			if err != nil {
				return fmt.Errorf("persist after-image: %w", err)
			}
			snap.AfterHash = hash
		}
		snaps = append(snaps, snap)
		ids = append(ids, snap.ID)
	}
	if err := e.store.SaveFileSnapshot(ctx, snaps...); err != nil {
		return fmt.Errorf("prepare snapshots: %w", err)
	}
	err := ctx.Err()
	if err == nil {
		err = apply()
	}
	if errors.Is(err, workspace.ErrRollback) {
		return err
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if finalize := e.store.FinishSnapshots(finishCtx, sid, ids, err == nil); finalize != nil {
		return errors.Join(err, fmt.Errorf("finalize snapshots after apply=%t: %w", err == nil, finalize))
	}
	return err
}

// Rewind verifies the full set before changing disk and rolls back on failure.
func (e *Engine) Rewind(ctx context.Context, sessionID, targetMsgID string) (int, error) {
	release, err := e.ReserveSession(sessionID)
	if err != nil {
		return 0, err
	}
	defer release()
	e.fileMu.Lock()
	defer e.fileMu.Unlock()
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	// A transport may request rewind before the first turn loads the saved policy.
	if config.IsReadOnlyMode(sess.PermissionMode) || config.IsReadOnlyMode(e.policy.SessionMode(sessionID)) {
		return 0, errors.New("plan mode is read-only; exit plan mode before rewinding")
	}
	branch, err := e.store.ListBranch(ctx, sessionID, sess.HeadEventID)
	if err != nil {
		return 0, err
	}
	targetIdx := slices.IndexFunc(branch, func(m protocol.Message) bool { return m.ID == targetMsgID })
	if targetIdx < 0 {
		return 0, fmt.Errorf("message %q not found on current branch", targetMsgID)
	}
	undoMsgIDs := make(map[string]bool)
	for _, m := range branch[targetIdx+1:] {
		undoMsgIDs[m.ID] = true
	}

	snaps, err := e.store.ListFileSnapshots(ctx, sessionID)
	if err != nil {
		return 0, err
	}

	type restoreStep struct {
		snap protocol.FileSnapshot
		data []byte
	}
	// Pre-flight check: verify every required before-image blob is present before mutating disk.
	var steps []restoreStep
	for i := len(snaps) - 1; i >= 0; i-- {
		sn := snaps[i]
		if !undoMsgIDs[sn.MessageID] {
			continue
		}
		if !sn.BeforeExist {
			steps = append(steps, restoreStep{snap: sn})
			continue
		}
		if sn.BeforeHash == "" {
			return 0, fmt.Errorf("cannot rewind %s: before-image snapshot unavailable (file exceeded limit or failed to store)", sn.Path)
		}
		data, err := e.store.GetBlob(ctx, sn.BeforeHash)
		if err != nil {
			return 0, fmt.Errorf("cannot rewind %s: missing snapshot blob %s: %w", sn.Path, sn.BeforeHash, err)
		}
		steps = append(steps, restoreStep{snap: sn, data: data})
	}

	root, err := os.OpenRoot(e.cfg.Workspace)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err := root.Close(); err != nil {
			e.recordAudit(ctx, sessionID, "", "tool", "close_workspace", "error", protocol.RiskWrite, err.Error(), nil)
		}
	}()
	restored := 0
	var batch []workspace.Change
	// Collapse repeated writes to one restore per path so retries also recognize
	// the oldest preimage after a later file or head update failed.
	oldest := map[string]restoreStep{}
	for _, step := range steps {
		key := e.snapshotPath(step.snap.Path)
		if later, ok := oldest[key]; ok && (step.snap.AfterHash != "" || !step.snap.AfterExist) && (later.snap.BeforeExist != step.snap.AfterExist || later.snap.BeforeHash != step.snap.AfterHash) {
			return 0, fmt.Errorf("rewind conflict: history diverged at %s", key)
		}
		oldest[key] = step
	}
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		last := step.snap
		key := e.snapshotPath(last.Path)
		target, ok := oldest[key]
		if !ok {
			continue
		}
		delete(oldest, key)
		rel, err := workspace.Relative(e.cfg.Workspace, key)
		if err != nil {
			return 0, err
		}
		current, err := workspace.Read(root, rel)
		if err != nil {
			return 0, err
		}
		hash := ""
		if current.Exists {
			hash = store.HashBytes(current.Data)
		}
		first := target.snap
		if current.Exists == first.BeforeExist && hash == first.BeforeHash && (first.BeforeMode == nil || uint32(current.Mode) == *first.BeforeMode) {
			restored++
			continue
		}
		if (!last.AfterExist || last.AfterHash != "") && (current.Exists != last.AfterExist || hash != last.AfterHash) {
			return 0, fmt.Errorf("rewind conflict: %s changed outside this turn", last.Path)
		}
		mode := os.FileMode(0600)
		if first.BeforeMode != nil {
			mode = os.FileMode(*first.BeforeMode)
		} else if current.Exists {
			mode = current.Mode
		}
		batch = append(batch, workspace.Change{Path: rel, Before: current, After: workspace.Image{Data: target.data, Exists: first.BeforeExist, Mode: mode}})
		restored++
	}
	sess.HeadEventID = targetMsgID
	sess.UpdatedAt = time.Now().UTC()
	if err := workspace.ApplyBatch(ctx, root, batch, func() error { return e.store.UpdateSession(ctx, sess) }); err != nil {
		return 0, err
	}
	if cache := e.FileState(sessionID); cache != nil {
		now := time.Now().UTC()
		for _, c := range batch {
			if c.After.Exists {
				modTime := now
				if info, statErr := root.Lstat(c.Path); statErr == nil {
					modTime = info.ModTime()
				}
				cache.RecordWrite(c.Path, c.After.Data, modTime)
			} else {
				cache.RecordDelete(c.Path)
			}
		}
	}
	return restored, nil
}

// PreviewRewind inspects the workspace and snapshots without modifying disk or
// session state, reporting which files would be restored/deleted and any conflicts.
func (e *Engine) PreviewRewind(ctx context.Context, sessionID, targetMsgID string) (protocol.RewindPreview, error) {
	preview := protocol.RewindPreview{
		SessionID:       sessionID,
		TargetMessageID: targetMsgID,
		Files:           []protocol.RewindFilePreview{},
		Note:            "Only recorded file changes can be restored. Untracked shell changes and external side effects cannot be reverted.",
	}
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return preview, err
	}
	if config.IsReadOnlyMode(sess.PermissionMode) || config.IsReadOnlyMode(e.policy.SessionMode(sessionID)) {
		preview.Reason = "plan mode is read-only; exit plan mode before rewinding"
		return preview, nil
	}
	branch, err := e.store.ListBranch(ctx, sessionID, sess.HeadEventID)
	if err != nil {
		return preview, err
	}
	targetIdx := slices.IndexFunc(branch, func(m protocol.Message) bool { return m.ID == targetMsgID })
	if targetIdx < 0 {
		return preview, fmt.Errorf("message %q not found on current branch", targetMsgID)
	}
	undoMsgIDs := make(map[string]bool)
	for _, m := range branch[targetIdx+1:] {
		undoMsgIDs[m.ID] = true
	}
	snaps, err := e.store.ListFileSnapshots(ctx, sessionID)
	if err != nil {
		return preview, err
	}
	var steps []protocol.FileSnapshot
	for i := len(snaps) - 1; i >= 0; i-- {
		sn := snaps[i]
		if !undoMsgIDs[sn.MessageID] {
			continue
		}
		steps = append(steps, sn)
	}

	root, err := os.OpenRoot(e.cfg.Workspace)
	if err != nil {
		return preview, err
	}
	defer func() {
		if err := root.Close(); err != nil {
			e.recordAudit(ctx, sessionID, "", "tool", "close_workspace", "error", protocol.RiskRead, err.Error(), nil)
		}
	}()

	oldest := map[string]protocol.FileSnapshot{}
	diverged := map[string]string{}
	for _, sn := range steps {
		key := e.snapshotPath(sn.Path)
		if later, ok := oldest[key]; ok && (sn.AfterHash != "" || !sn.AfterExist) && (later.BeforeExist != sn.AfterExist || later.BeforeHash != sn.AfterHash) {
			diverged[key] = "history diverged"
		}
		oldest[key] = sn
	}

	canRewind := true
	seen := map[string]bool{}
	for _, last := range steps {
		key := e.snapshotPath(last.Path)
		if seen[key] {
			continue
		}
		seen[key] = true
		first := oldest[key]
		fp := protocol.RewindFilePreview{Path: key, Action: "restore"}
		if !first.BeforeExist {
			fp.Action = "delete"
		}
		if reason, ok := diverged[key]; ok {
			fp.Conflict = true
			fp.Reason = reason
			canRewind = false
			preview.Files = append(preview.Files, fp)
			continue
		}
		if first.BeforeExist {
			if first.BeforeHash == "" {
				fp.Conflict = true
				fp.Reason = "before-image snapshot unavailable"
				canRewind = false
				preview.Files = append(preview.Files, fp)
				continue
			}
			if _, err := e.store.GetBlob(ctx, first.BeforeHash); err != nil {
				fp.Conflict = true
				fp.Reason = "missing before-image blob"
				canRewind = false
				preview.Files = append(preview.Files, fp)
				continue
			}
		}
		rel, err := workspace.Relative(e.cfg.Workspace, last.Path)
		if err != nil {
			fp.Conflict = true
			fp.Reason = err.Error()
			canRewind = false
			preview.Files = append(preview.Files, fp)
			continue
		}
		current, err := workspace.Read(root, rel)
		if err != nil {
			fp.Conflict = true
			fp.Reason = err.Error()
			canRewind = false
			preview.Files = append(preview.Files, fp)
			continue
		}
		hash := ""
		if current.Exists {
			hash = store.HashBytes(current.Data)
		}
		if current.Exists == first.BeforeExist && hash == first.BeforeHash && (first.BeforeMode == nil || uint32(current.Mode) == *first.BeforeMode) {
			fp.Action = "unchanged"
		} else if (!last.AfterExist || last.AfterHash != "") && (current.Exists != last.AfterExist || hash != last.AfterHash) {
			fp.Conflict = true
			fp.Reason = "changed outside this turn"
			canRewind = false
		}
		preview.Files = append(preview.Files, fp)
	}
	preview.CanRewind = canRewind
	if !canRewind && preview.Reason == "" {
		preview.Reason = "one or more files have rewind conflicts"
	}
	return preview, nil
}

// ApplyReviewed journals an explicit user action against the current checkpoint,
// or the active tool call when the parent agent initiated it.
func (e *Engine) ApplyReviewed(ctx context.Context, sid string, batch []workspace.Change) error {
	if _, ok := ctx.Value(messageKey{}).(string); !ok {
		release, err := e.ReserveSession(sid)
		if err != nil {
			return err
		}
		defer release()
		sess, err := e.store.GetSession(ctx, sid)
		if err != nil {
			return err
		}
		if config.IsReadOnlyMode(sess.PermissionMode) {
			return errors.New("session is read-only")
		}
		ctx = context.WithValue(ctx, messageKey{}, sess.HeadEventID)
	}
	if config.IsReadOnlyMode(e.policy.SessionMode(sid)) {
		return errors.New("session is read-only")
	}
	root, err := os.OpenRoot(e.cfg.Workspace)
	if err != nil {
		return err
	}
	defer func() {
		if err := root.Close(); err != nil {
			e.recordAudit(ctx, sid, "", "tool", "close_workspace", "error", protocol.RiskRead, err.Error(), nil)
		}
	}()
	if err := e.Journal(ctx, sid, batch, func() error { return workspace.ApplyBatch(ctx, root, batch, nil) }); err != nil {
		return err
	}
	if cache := e.FileState(sid); cache != nil {
		now := time.Now().UTC()
		for _, c := range batch {
			rel := e.snapshotPath(c.Path)
			if c.After.Exists {
				modTime := now
				if info, statErr := root.Lstat(rel); statErr == nil {
					modTime = info.ModTime()
				}
				cache.RecordWrite(rel, c.After.Data, modTime)
			} else {
				cache.RecordDelete(rel)
			}
		}
	}
	return nil
}

// ApplyInstructionDraft anchors a local edit even in a brand-new session.
// The journal entry is visible to /changes but never sent to the model.
func (e *Engine) ApplyInstructionDraft(ctx context.Context, sid string, change workspace.Change) error {
	release, err := e.ReserveSession(sid)
	if err != nil {
		return err
	}
	defer release()
	sess, err := e.store.GetSession(ctx, sid)
	if err != nil {
		return err
	}
	if !workspace.SamePath(sess.Workspace, e.cfg.Workspace) || change.Path != "AGENTS.md" || config.IsReadOnlyMode(sess.PermissionMode) || config.IsReadOnlyMode(e.policy.SessionMode(sid)) {
		return errors.New("cannot initialize instructions in this session")
	}
	msg := protocol.Message{ID: uuid.New().String(), SessionID: sid, ParentID: sess.HeadEventID, Role: protocol.RoleUser, Kind: "local_init", Content: "/init apply", CreatedAt: time.Now().UTC()}
	if err := e.store.AppendMessage(ctx, msg); err != nil {
		return err
	}
	return e.ApplyReviewed(context.WithValue(ctx, messageKey{}, msg.ID), sid, []workspace.Change{change})
}
