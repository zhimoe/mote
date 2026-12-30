package runtime

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
)

// SubmitMode selects how a busy-session submission is handled.
type SubmitMode string

const (
	SubmitStartOrReject SubmitMode = "start_or_reject"
	SubmitStartOrSteer  SubmitMode = "start_or_steer"
	SubmitStartOrQueue  SubmitMode = "start_or_queue"
)

// SubmitInput is the transport-neutral input submission contract.
type SubmitInput struct {
	SessionID      string
	Text           string
	Images         []protocol.ImageAttachment
	Mode           SubmitMode
	ExpectedTurnID string
	IdempotencyKey string
	OutputSchema   string
	Metadata       map[string]any
}

// SubmitDecision reports what happened to a submission.
type SubmitDecision struct {
	Outcome string // "started" | "steered" | "queued" | "rejected"
	TurnID  string
	QueueID string
	Reason  string
}

// ErrSubmitRejected reports a submission rejected by policy/validation.
var ErrSubmitRejected = errors.New("submission rejected")

// ErrStaleTurn reports an operation targeting an outdated active turn.
var ErrStaleTurn = errors.New("stale turn id")

// ErrTurnCancelling reports a steer rejected because the turn is cancelling.
var ErrTurnCancelling = errors.New("turn is cancelling")

// ErrSubmitConflict reports an idempotency key reused with a different request.
var ErrSubmitConflict = errors.New("idempotency key reused with different request")

type turnSlot struct {
	turnID     string
	cancelling bool
	cancel     context.CancelFunc
}

const maxSubmitIDsPerSession = 256

type submitRecord struct {
	digest   string
	decision SubmitDecision
	err      error
	done     chan struct{}
	storedAt time.Time
}

// SetEventSink registers an optional observer for out-of-band runtime events
// (queue_update and background subagent/shell EventNotice notifications).
func (r *Runtime) SetEventSink(fn func(protocol.Event)) {
	r.submitMu.Lock()
	defer r.submitMu.Unlock()
	r.eventSink = fn
}

func (r *Runtime) emitRuntimeEvent(ev protocol.Event) {
	if r == nil {
		return
	}
	r.submitMu.Lock()
	sink := r.eventSink
	r.submitMu.Unlock()
	if sink == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	sink(ev)
}

func (r *Runtime) publishQueueUpdate(ctx context.Context, sessionID string) {
	r.submitMu.Lock()
	sink := r.eventSink
	r.submitMu.Unlock()
	if sink == nil {
		return
	}
	sink(protocol.Event{
		SessionID: sessionID,
		Timestamp: time.Now().UTC(),
		Type:      protocol.EventQueueUpdate,
		Payload:   r.QueueUpdatePayload(ctx, sessionID),
	})
}

// ActiveTurnInfo reports the runtime's active turn lease for sessionID.
// It also observes turns started directly through Engine.RunTurn.
func (r *Runtime) ActiveTurnInfo(sessionID string) (turnID string, busy, cancelling bool) {
	r.turnMu.Lock()
	if slot := r.turnSlots[sessionID]; slot != nil {
		turnID, cancelling = slot.turnID, slot.cancelling
		r.turnMu.Unlock()
		return turnID, true, cancelling
	}
	r.turnMu.Unlock()
	if r.engine != nil && r.engine.Running(sessionID) {
		return r.engine.ActiveTurnID(sessionID), true, false
	}
	return "", false, false
}

// ClaimTurn reserves the active turn slot for sessionID. Claiming the same
// turnID twice is idempotent so transports that hand off a SubmitInput start
// can claim through both layers without racing.
func (r *Runtime) ClaimTurn(sessionID, turnID string) bool {
	r.turnMu.Lock()
	defer r.turnMu.Unlock()
	if r.turnSlots == nil {
		r.turnSlots = make(map[string]*turnSlot)
	}
	if slot, exists := r.turnSlots[sessionID]; exists {
		return slot.turnID == turnID
	}
	if r.engine != nil && r.engine.Running(sessionID) {
		return false
	}
	r.turnSlots[sessionID] = &turnSlot{turnID: turnID}
	return true
}

func (r *Runtime) claimTurn(sessionID, turnID string) bool {
	return r.ClaimTurn(sessionID, turnID)
}

// AttachTurnCancel binds a cancellation function to a claimed turn. If the
// turn was already marked cancelling, the function is invoked immediately.
func (r *Runtime) AttachTurnCancel(sessionID, turnID string, cancel context.CancelFunc) {
	r.turnMu.Lock()
	slot := r.turnSlots[sessionID]
	if slot == nil || slot.turnID != turnID {
		r.turnMu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	slot.cancel = cancel
	alreadyCancelling := slot.cancelling
	r.turnMu.Unlock()
	if alreadyCancelling && cancel != nil {
		cancel()
	}
}

// FinishTurn releases a turn lease claimed by SubmitInput.
func (r *Runtime) FinishTurn(sessionID, turnID string) {
	r.turnMu.Lock()
	defer r.turnMu.Unlock()
	slot := r.turnSlots[sessionID]
	if slot != nil && (turnID == "" || slot.turnID == turnID) {
		delete(r.turnSlots, sessionID)
	}
}

// CancelTurn marks a turn as cancelling and invokes its cancellation path.
// An optional expectedTurnID guards against cancelling a newer turn.
func (r *Runtime) CancelTurn(ctx context.Context, sessionID, expectedTurnID string) (bool, error) {
	r.turnMu.Lock()
	slot := r.turnSlots[sessionID]
	var cancel context.CancelFunc
	found := false
	if slot != nil {
		if expectedTurnID != "" && expectedTurnID != slot.turnID {
			r.turnMu.Unlock()
			return false, ErrStaleTurn
		}
		slot.cancelling = true
		cancel = slot.cancel
		found = true
	} else if expectedTurnID != "" && r.engine != nil {
		if active := r.engine.ActiveTurnID(sessionID); active != "" && active != expectedTurnID {
			r.turnMu.Unlock()
			return false, ErrStaleTurn
		}
	}
	r.turnMu.Unlock()
	if cancel != nil {
		cancel()
		found = true
	}
	if r.engine != nil && r.engine.Cancel(sessionID) {
		found = true
	}
	if !found {
		return false, nil
	}
	return true, nil
}

func submitDigest(in SubmitInput) string {
	b, _ := json.Marshal(struct {
		Text   string                     `json:"text"`
		Images []protocol.ImageAttachment `json:"images"`
		Mode   SubmitMode                 `json:"mode"`
		Schema string                     `json:"schema"`
	}{strings.TrimSpace(in.Text), in.Images, in.Mode, in.OutputSchema}, json.Deterministic(true))
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// SubmitInput is the single decision point for starting, steering, queueing,
// or rejecting user input for a session.
func (r *Runtime) SubmitInput(ctx context.Context, in SubmitInput) (SubmitDecision, error) {
	reject := func(reason string, err error) (SubmitDecision, error) {
		decision := SubmitDecision{Outcome: "rejected", Reason: reason}
		if err == nil {
			err = fmt.Errorf("%w: %s", ErrSubmitRejected, reason)
		}
		return decision, err
	}
	in.SessionID = strings.TrimSpace(in.SessionID)
	if in.SessionID == "" {
		return reject("session_id is required", errors.New("session_id is required"))
	}
	text := strings.TrimSpace(in.Text)
	if text == "" && len(in.Images) == 0 {
		return reject("prompt is required", errors.New("prompt is required"))
	}
	mode := in.Mode
	if mode == "" {
		mode = SubmitStartOrReject
	}
	switch mode {
	case SubmitStartOrReject, SubmitStartOrSteer, SubmitStartOrQueue:
	default:
		return reject("invalid submit mode", fmt.Errorf("invalid submit mode %q", mode))
	}
	in.Mode = mode

	var inflightDone chan struct{}
	var digest string
	var committed bool
	if in.IdempotencyKey != "" {
		digest = submitDigest(in)
		for {
			r.submitMu.Lock()
			if r.submitIDs == nil {
				r.submitIDs = make(map[string]map[string]submitRecord)
			}
			if r.submitIDs[in.SessionID] == nil {
				r.submitIDs[in.SessionID] = make(map[string]submitRecord)
			}
			if existing, ok := r.submitIDs[in.SessionID][in.IdempotencyKey]; ok {
				waitCh := existing.done
				r.submitMu.Unlock()
				if waitCh != nil {
					select {
					case <-waitCh:
						continue
					case <-ctx.Done():
						return SubmitDecision{Outcome: "rejected", Reason: ctx.Err().Error()}, ctx.Err()
					}
				}
				if existing.digest != digest {
					return SubmitDecision{Outcome: "rejected", Reason: ErrSubmitConflict.Error()}, ErrSubmitConflict
				}
				decision := existing.decision
				decision.Reason = cmp.Or(decision.Reason, "duplicate")
				return decision, existing.err
			}
			inflightDone = make(chan struct{})
			r.submitIDs[in.SessionID][in.IdempotencyKey] = submitRecord{
				digest: digest,
				done:   inflightDone,
			}
			r.submitMu.Unlock()
			break
		}
		defer func() {
			if !committed && inflightDone != nil {
				r.submitMu.Lock()
				if m := r.submitIDs[in.SessionID]; m != nil {
					if rec, ok := m[in.IdempotencyKey]; ok && rec.done == inflightDone {
						delete(m, in.IdempotencyKey)
					}
				}
				close(inflightDone)
				r.submitMu.Unlock()
			}
		}()
	}

	commit := func(decision SubmitDecision, err error) (SubmitDecision, error) {
		if inflightDone != nil {
			r.rememberSubmitLocked(in.SessionID, in.IdempotencyKey, digest, decision, err, inflightDone)
			committed = true
		}
		return decision, err
	}

	activeID, busy, cancelling := r.ActiveTurnInfo(in.SessionID)
	if !busy {
		turnID := uuid.New().String()
		if !r.claimTurn(in.SessionID, turnID) {
			activeID, _, cancelling = r.ActiveTurnInfo(in.SessionID)
		} else {
			return commit(SubmitDecision{Outcome: "started", TurnID: turnID}, nil)
		}
	}

	switch mode {
	case SubmitStartOrReject:
		decision, err := reject("session busy", engine.ErrSessionBusy)
		decision.TurnID = activeID
		return decision, err
	case SubmitStartOrSteer:
		if in.ExpectedTurnID != "" && activeID != "" && in.ExpectedTurnID != activeID {
			decision, err := reject("stale turn id", ErrStaleTurn)
			decision.TurnID = activeID
			return decision, err
		}
		if cancelling {
			decision, err := reject("turn is cancelling", ErrTurnCancelling)
			decision.TurnID = activeID
			return decision, err
		}
		if len(in.Images) > 0 || strings.TrimSpace(in.OutputSchema) != "" {
			return reject("steer accepts a text prompt only", errors.New("steer accepts a text prompt only"))
		}
		item, err := r.QueueSteer(ctx, in.SessionID, text)
		if err != nil {
			return reject(err.Error(), err)
		}
		return commit(SubmitDecision{Outcome: "steered", TurnID: activeID, QueueID: item.ID}, nil)
	case SubmitStartOrQueue:
		item, err := r.QueueFollowUp(ctx, in.SessionID, text, in.Images)
		if err != nil {
			return reject(err.Error(), err)
		}
		return commit(SubmitDecision{Outcome: "queued", TurnID: activeID, QueueID: item.ID}, nil)
	}
	return reject("unhandled submit mode", errors.New("unhandled submit mode"))
}

func (r *Runtime) rememberSubmitLocked(sessionID, key, digest string, decision SubmitDecision, err error, done chan struct{}) {
	r.submitMu.Lock()
	defer r.submitMu.Unlock()
	if r.submitIDs == nil {
		r.submitIDs = make(map[string]map[string]submitRecord)
	}
	m := r.submitIDs[sessionID]
	if m == nil {
		m = make(map[string]submitRecord)
		r.submitIDs[sessionID] = m
	}
	m[key] = submitRecord{digest: digest, decision: decision, err: err, storedAt: time.Now()}
	if len(m) > maxSubmitIDsPerSession {
		var oldestKey string
		var oldestTime time.Time
		for k, rec := range m {
			if rec.done != nil || k == key {
				continue
			}
			if oldestKey == "" || rec.storedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = rec.storedAt
			}
		}
		if oldestKey != "" {
			delete(m, oldestKey)
		}
	}
	if done != nil {
		close(done)
	}
}

func (r *Runtime) forgetSubmitIDs(sessionID string) {
	r.submitMu.Lock()
	delete(r.submitIDs, sessionID)
	r.submitMu.Unlock()
}
