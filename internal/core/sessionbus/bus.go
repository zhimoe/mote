package sessionbus

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

const (
	DefaultRingSize  = 512
	DefaultQueueSize = 128
	idleEvictAfter   = 15 * time.Minute
)

// TurnSummary summarizes the most recently completed turn for a session.
type TurnSummary struct {
	TurnID     string              `json:"turn_id"`
	StopReason protocol.StopReason `json:"stop_reason"`
	FinishedAt time.Time           `json:"finished_at"`
	DurationMS int64               `json:"duration_ms"`
}

// State captures the live execution state and pending interactions of a session.
type State struct {
	SessionID         string                  `json:"session_id,omitempty"`
	Busy              bool                    `json:"busy"`
	ActiveTurnID      string                  `json:"active_turn_id,omitempty"`
	LastSeq           int64                   `json:"last_seq"`
	Draft             string                  `json:"draft,omitempty"`
	Provider          string                  `json:"provider,omitempty"`
	Model             string                  `json:"model,omitempty"`
	ThinkingLevel     string                  `json:"thinking_level,omitempty"`
	Mode              string                  `json:"mode,omitempty"`
	PendingQueueCount int                     `json:"pending_queue_count,omitzero"`
	Steering          []protocol.QueuedPrompt `json:"steering,omitempty"`
	FollowUp          []protocol.QueuedPrompt `json:"followup,omitempty"`
	PendingApprovals  []protocol.Event        `json:"pending_approvals"`
	PendingAsks       []protocol.Event        `json:"pending_asks"`
	LastTurn          *TurnSummary            `json:"last_turn,omitempty"`
	LatestRun         *protocol.TurnRun       `json:"latest_run,omitempty"`
}

// Bus manages per-session event brokers shared across HTTP/SSE/WS and JSON-RPC transports.
type Bus struct {
	store    store.Store
	lifetime context.Context

	mu       sync.Mutex
	sessions map[string]*Session
}

// New creates a session event Bus backed by st (optional) and bound to lifetime.
func New(lifetime context.Context, st store.Store) *Bus {
	if lifetime == nil {
		lifetime = context.Background()
	}
	return &Bus{
		store:    st,
		lifetime: lifetime,
		sessions: make(map[string]*Session),
	}
}

// For returns the broker for sessionID, creating and seeding it from persisted
// events if necessary, and evicting stale idle brokers.
func (b *Bus) For(sessionID string) *Session {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.sessions[sessionID]
	if !ok {
		for id, old := range b.sessions {
			if time.Since(old.touched) < idleEvictAfter {
				continue
			}
			old.mu.Lock()
			if old.activeTurn == "" && len(old.subs) == 0 && len(old.pending) == 0 {
				old.closed = true
				delete(b.sessions, id)
			}
			old.mu.Unlock()
		}
		s = newSession(b.store, sessionID)
		if b.store != nil {
			if events, err := b.store.EventsAfter(b.lifetime, sessionID, 0); err == nil && len(events) > 0 {
				s.lastSeq = events[0].Seq
				s.evictedSeq = s.lastSeq
			}
		}
		b.sessions[sessionID] = s
	}
	s.touched = time.Now()
	return s
}

// Get returns the existing session broker if present without allocating one.
func (b *Bus) Get(sessionID string) *Session {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessions[sessionID]
}

// CloseSession closes and removes the broker for sessionID, failing if a turn is active.
func (b *Bus) CloseSession(sessionID string, deleteFn func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.activeTurn != "" {
			return ErrSessionBusy
		}
	}
	if deleteFn != nil {
		if err := deleteFn(); err != nil {
			return err
		}
	}
	if s != nil {
		s.closed = true
		for ch := range s.subs {
			close(ch)
		}
		clear(s.subs)
		delete(b.sessions, sessionID)
	}
	return nil
}

// Clear drops all tracked brokers and closes subscriber channels (called during server shutdown).
func (b *Bus) Clear() {
	b.mu.Lock()
	sessions := make([]*Session, 0, len(b.sessions))
	for _, s := range b.sessions {
		sessions = append(sessions, s)
	}
	clear(b.sessions)
	b.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		s.closed = true
		for ch := range s.subs {
			close(ch)
		}
		clear(s.subs)
		s.mu.Unlock()
	}
}

// ErrSessionBusy indicates a session currently has an active turn.
var ErrSessionBusy = errBusy("session busy")

type errBusy string

func (e errBusy) Error() string { return string(e) }

// Session tracks monotonic sequence numbers, persisted replay, streaming draft,
// active turn cancellation, and pending interactions for a single session.
type Session struct {
	store   store.Store
	sid     string
	touched time.Time

	mu         sync.Mutex
	closed     bool
	activeTurn string
	cancel     context.CancelFunc
	maxRing    int
	subBufSize int
	evictedSeq int64
	lastSeq    int64
	draft      strings.Builder
	ring       []protocol.Event
	subs       map[chan protocol.Event]struct{}
	pending    map[string]protocol.Event
}

// NewSession creates a standalone Session broker (useful in tests).
func NewSession(st store.Store, sid string) *Session {
	return newSession(st, sid)
}

// SetLimits overrides ring and subscriber buffer capacities (non-positive keeps current).
func (s *Session) SetLimits(maxRing, subBufSize int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxRing > 0 {
		s.maxRing = maxRing
	}
	if subBufSize > 0 {
		s.subBufSize = subBufSize
	}
}

func newSession(st store.Store, sid string) *Session {
	// Seed new streams above old cursors. Bus.For restores the persisted watermark.
	startSeq := time.Now().UnixMicro()
	return &Session{
		store:      st,
		sid:        sid,
		maxRing:    DefaultRingSize,
		subBufSize: DefaultQueueSize,
		evictedSeq: startSeq,
		lastSeq:    startSeq,
		subs:       make(map[chan protocol.Event]struct{}),
		pending:    make(map[string]protocol.Event),
	}
}

// Lock acquires the session mutex for coordinated multi-field transitions.
func (s *Session) Lock() { s.mu.Lock() }

// Unlock releases the session mutex.
func (s *Session) Unlock() { s.mu.Unlock() }

func (s *Session) ClosedLocked() bool       { return s.closed }
func (s *Session) ActiveTurnLocked() string { return s.activeTurn }
func (s *Session) SetTurnLocked(id string, cancel context.CancelFunc) {
	s.activeTurn, s.cancel = id, cancel
}
func (s *Session) ClearTurnLocked()     { s.activeTurn, s.cancel = "", nil }
func (s *Session) LastSeqLocked() int64 { return s.lastSeq }
func (s *Session) DraftLocked() string  { return s.draft.String() }
func (s *Session) EvictedSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictedSeq
}

// Cancel invokes the active turn's cancel function if one is running.
func (s *Session) Cancel() bool {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

// Publish assigns the next monotonic Seq, persists the event, updates draft, and fans out.
func (s *Session) Publish(ev protocol.Event) protocol.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.PublishLocked(ev)
}

// PublishLocked publishes ev while the caller holds s.Lock().
func (s *Session) PublishLocked(ev protocol.Event) protocol.Event {
	if ev.SessionID == "" {
		ev.SessionID = s.sid
	}
	nextSeq := s.lastSeq + 1
	ev.Seq = nextSeq
	if ev.ID == "" {
		ev.ID = uuid.New().String()
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if s.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := s.store.AppendEvent(ctx, ev); err != nil {
			// Keep monotonic in-memory sequencing and live subscriber delivery
			// intact even if SQLite persistence encounters a transient error.
			slog.Error("append event", "session_id", s.sid, "error", err)
		}
		cancel()
	}
	switch ev.Type {
	case protocol.EventTurnStart, protocol.EventToolCallStart, protocol.EventToolCallResult, protocol.EventDone:
		s.draft.Reset()
	case protocol.EventTextDelta:
		if text, ok := ev.Payload["text"].(string); ok {
			s.draft.WriteString(text)
		}
	}
	s.lastSeq = nextSeq
	limit := s.maxRing
	if limit <= 0 {
		limit = DefaultRingSize
	}
	s.ring = append(s.ring, ev)
	if len(s.ring) > limit {
		evictCount := len(s.ring) - limit
		s.evictedSeq = s.ring[evictCount-1].Seq
		s.ring = s.ring[evictCount:]
	}
	for ch := range s.subs {
		select {
		case ch <- ev:
		default:
			// Slow subscriber: disconnect explicitly so the client can reconnect with Last-Event-ID.
			delete(s.subs, ch)
			close(ch)
		}
	}
	return ev
}

// PublishPending publishes an interaction request event and records it as pending until resolved.
func (s *Session) PublishPending(id string, ev protocol.Event) protocol.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	published := s.PublishLocked(ev)
	s.pending[id] = published
	return published
}

// ResolvePending removes id from pending interactions and publishes the resolution event.
func (s *Session) ResolvePending(id string, ev protocol.Event) protocol.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, id)
	return s.PublishLocked(ev)
}

// State returns an atomic snapshot of session execution state, draft, and pending interactions.
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateLocked()
}

func (s *Session) stateLocked() State {
	st := State{
		SessionID:        s.sid,
		Busy:             s.activeTurn != "",
		ActiveTurnID:     s.activeTurn,
		LastSeq:          s.lastSeq,
		Draft:            s.draft.String(),
		PendingApprovals: []protocol.Event{},
		PendingAsks:      []protocol.Event{},
	}
	for _, ev := range s.pending {
		switch ev.Type {
		case protocol.EventApprovalRequired:
			st.PendingApprovals = append(st.PendingApprovals, ev)
		case protocol.EventAskRequired:
			st.PendingAsks = append(st.PendingAsks, ev)
		}
	}
	bySequence := func(a, b protocol.Event) int { return cmp.Compare(a.Seq, b.Seq) }
	slices.SortFunc(st.PendingApprovals, bySequence)
	slices.SortFunc(st.PendingAsks, bySequence)
	return st
}

// EventsAfter replays events strictly after fromSeq (for pull-based clients like JSON-RPC).
func (s *Session) EventsAfter(ctx context.Context, fromSeq int64) (replay []protocol.Event, lastSeq int64, resync bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	replay, resync = s.replayLocked(ctx, fromSeq)
	return replay, s.lastSeq, resync
}

func (s *Session) replayLocked(ctx context.Context, lastSeq int64) (replay []protocol.Event, resync bool) {
	if lastSeq <= 0 {
		return nil, false
	}
	if s.store != nil && lastSeq < s.evictedSeq {
		if ctx == nil {
			ctx = context.Background()
		}
		events, err := s.store.EventsAfter(ctx, s.sid, lastSeq)
		if err != nil || int64(len(events)) != s.lastSeq-lastSeq {
			return nil, true
		}
		return events, false
	}
	if lastSeq < s.evictedSeq || lastSeq > s.lastSeq {
		return nil, true
	}
	for _, ev := range s.ring {
		if ev.Seq > lastSeq {
			replay = append(replay, ev)
		}
	}
	return replay, false
}

// Subscribe attaches a live subscriber channel and returns replayed events, resync flag, and state snapshot.
func (s *Session) Subscribe(lastSeq int64) (ch chan protocol.Event, replay []protocol.Event, resync bool, state State, unsub func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	qSize := s.subBufSize
	if qSize <= 0 {
		qSize = DefaultQueueSize
	}
	ch = make(chan protocol.Event, qSize)
	replay, resync = s.replayLocked(context.Background(), lastSeq)
	if s.closed {
		close(ch)
	} else {
		s.subs[ch] = struct{}{}
	}
	return ch, replay, resync, s.stateLocked(), func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}
