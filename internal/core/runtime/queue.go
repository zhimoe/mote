package runtime

import (
	"context"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

// QueueState is a consistent snapshot of a session's pending queue.
type QueueState struct {
	Revision int64                   `json:"revision"`
	Steering []protocol.QueuedPrompt `json:"steering"`
	FollowUp []protocol.QueuedPrompt `json:"followup"`
}

// QueuePatch updates editable fields of a queued item.
type QueuePatch struct {
	Text   *string
	Images *[]protocol.ImageAttachment
}

// QueueSteer enqueues a mid-turn steering instruction for sessionID.
func (r *Runtime) QueueSteer(ctx context.Context, sessionID, text string) (protocol.QueuedPrompt, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return protocol.QueuedPrompt{}, errors.New("instruction is required")
	}
	item, err := r.Engine.QueueSteerItem(ctx, sessionID, text)
	if err != nil {
		return protocol.QueuedPrompt{}, err
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}
	r.publishQueueUpdate(ctx, sessionID)
	return item, nil
}

// QueueFollowUp enqueues a prompt to execute automatically after the current turn finishes.
func (r *Runtime) QueueFollowUp(ctx context.Context, sessionID, text string, images []protocol.ImageAttachment) (protocol.QueuedPrompt, error) {
	text = strings.TrimSpace(text)
	if text == "" && len(images) == 0 {
		return protocol.QueuedPrompt{}, errors.New("prompt text or image is required")
	}
	sess, err := r.Store.GetSession(ctx, sessionID)
	if err != nil {
		return protocol.QueuedPrompt{}, err
	}
	if !sameWorkspacePath(sess.Workspace, r.Config.Workspace) {
		return protocol.QueuedPrompt{}, store.ErrNotFound
	}
	fq, ok := r.Store.(store.FollowUpQueue)
	if !ok {
		return protocol.QueuedPrompt{}, errors.New("follow-up queue unavailable")
	}
	item := protocol.QueuedPrompt{
		ID:        uuid.New().String(),
		SessionID: sessionID,
		Kind:      "followup",
		Text:      text,
		Images:    images,
		CreatedAt: time.Now().UTC(),
	}
	if err := fq.EnqueueFollowUp(ctx, item); err != nil {
		return protocol.QueuedPrompt{}, err
	}
	r.publishQueueUpdate(ctx, sessionID)
	return item, nil
}

// QueueState retries if a writer changed either queue during the snapshot.
func (r *Runtime) QueueState(ctx context.Context, sid string) (QueueState, error) {
	qs, ok := r.Store.(store.QueueRevisionStore)
	if !ok {
		return QueueState{}, errors.New("queue revisions unavailable")
	}
	for range 4 {
		before, err := qs.QueueRevision(ctx, sid)
		if err != nil {
			return QueueState{}, err
		}
		steering, follow, err := r.ListQueue(ctx, sid)
		if err != nil {
			return QueueState{}, err
		}
		after, err := qs.QueueRevision(ctx, sid)
		if err != nil {
			return QueueState{}, err
		}
		if before == after {
			return QueueState{Revision: after, Steering: steering, FollowUp: follow}, nil
		}
	}
	return QueueState{}, store.ErrQueueConflict
}

// ListQueue returns pending steering instructions and follow-up prompts for sessionID.
func (r *Runtime) ListQueue(ctx context.Context, sessionID string) (steering, followUp []protocol.QueuedPrompt, err error) {
	steering, err = r.Engine.PendingSteers(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if steering == nil {
		steering = []protocol.QueuedPrompt{}
	}
	followUp = []protocol.QueuedPrompt{}
	if fq, ok := r.Store.(store.FollowUpQueue); ok {
		items, err := fq.ListFollowUps(ctx, sessionID)
		if err != nil {
			return nil, nil, err
		}
		if items != nil {
			followUp = items
		}
	}
	return steering, followUp, nil
}

// PopFollowUp removes and returns the oldest queued follow-up prompt for sessionID.
func (r *Runtime) PopFollowUp(ctx context.Context, sessionID string) (protocol.QueuedPrompt, bool, error) {
	fq, ok := r.Store.(store.FollowUpQueue)
	if !ok {
		return protocol.QueuedPrompt{}, false, nil
	}
	item, found, err := fq.PopFollowUp(ctx, sessionID)
	if err != nil || !found {
		return item, found, err
	}
	r.publishQueueUpdate(ctx, sessionID)
	return item, true, nil
}

// UpdateQueued preserves the legacy in-process API, where zero disables the precondition.
func (r *Runtime) UpdateQueued(ctx context.Context, sid, id string, patch QueuePatch, expected int64) (protocol.QueuedPrompt, error) {
	var rev *int64
	if expected != 0 {
		rev = &expected
	}
	item, _, err := r.EditQueue(ctx, sid, id, patch, rev)
	return item, err
}

func (r *Runtime) EditQueue(ctx context.Context, sid, id string, patch QueuePatch, expected *int64) (protocol.QueuedPrompt, int64, error) {
	var item protocol.QueuedPrompt
	state, err := r.QueueState(ctx, sid)
	if err != nil {
		return item, 0, err
	}
	if expected != nil && *expected != state.Revision {
		return item, 0, store.ErrQueueConflict
	}
	for _, list := range [][]protocol.QueuedPrompt{state.Steering, state.FollowUp} {
		for _, candidate := range list {
			if candidate.ID == id {
				item = candidate
				break
			}
		}
		if item.ID != "" {
			break
		}
	}
	if item.ID == "" {
		return item, 0, store.ErrNotFound
	}
	if patch.Images != nil {
		if item.Kind == "steer" {
			return item, 0, errors.New("steer accepts a text prompt only")
		}
		item.Images = *patch.Images
	}
	if patch.Text != nil {
		item.Text = strings.TrimSpace(*patch.Text)
	}
	if item.Text == "" && len(item.Images) == 0 {
		return item, 0, errors.New("prompt text is required")
	}
	editor, ok := r.Store.(interface {
		EditQueued(context.Context, protocol.QueuedPrompt, int64) error
	})
	if !ok {
		return item, 0, errors.New("queue update unavailable")
	}
	if err := editor.EditQueued(ctx, item, state.Revision); err != nil {
		return item, 0, err
	}
	r.publishQueueUpdate(ctx, sid)
	return item, state.Revision + 1, nil
}

// RemoveQueued deletes one queued steer or follow-up item by ID.
func (r *Runtime) RemoveQueued(ctx context.Context, sessionID, id string) (bool, error) {
	if removed, err := r.Engine.RemoveSteer(ctx, sessionID, id); err != nil || removed {
		if removed {
			r.publishQueueUpdate(ctx, sessionID)
		}
		return removed, err
	}
	if fq, ok := r.Store.(store.FollowUpQueue); ok {
		removed, err := fq.RemoveFollowUp(ctx, sessionID, id)
		if removed {
			r.publishQueueUpdate(ctx, sessionID)
		}
		return removed, err
	}
	return false, nil
}

// ClearQueue clears all pending steers and follow-ups for sessionID.
func (r *Runtime) ClearQueue(ctx context.Context, sessionID string) error {
	if err := r.Engine.ClearSteers(ctx, sessionID); err != nil {
		return err
	}
	if fq, ok := r.Store.(store.FollowUpQueue); ok {
		if err := fq.ClearFollowUps(ctx, sessionID); err != nil {
			return err
		}
	}
	r.publishQueueUpdate(ctx, sessionID)
	return nil
}

// QueueUpdatePayload builds the standardized payload for EventQueueUpdate.
func (r *Runtime) QueueUpdatePayload(ctx context.Context, sessionID string) map[string]any {
	state, err := r.QueueState(ctx, sessionID)
	if err != nil {
		return map[string]any{"resync_required": true}
	}
	return map[string]any{"promoted_id": "", "revision": state.Revision, "steering": state.Steering, "followup": state.FollowUp}
}
