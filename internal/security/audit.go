package security

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

const (
	auditPersistTimeout = 5 * time.Second
	maxAuditDetailBytes = 2048
)

// TruncateAuditDetail caps an audit or trace diagnostic string to a bounded
// UTF-8 byte length so oversized command stderr cannot bloat SQLite rows.
func TruncateAuditDetail(s string) string {
	return truncateAuditString(s, maxAuditDetailBytes)
}

func truncateAuditString(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s... [truncated %d bytes]", s[:cut], len(s)-cut)
}

func boundAuditDetails(details map[string]any) map[string]any {
	if len(details) == 0 {
		return details
	}
	var out map[string]any
	for k, v := range details {
		s, ok := v.(string)
		if !ok || len(s) <= maxAuditDetailBytes {
			continue
		}
		if out == nil {
			out = maps.Clone(details)
		}
		out[k] = truncateAuditString(s, maxAuditDetailBytes)
	}
	if out != nil {
		return out
	}
	return details
}

type auditSubscriber struct {
	onEvent func(protocol.AuditEvent)
	onError func(protocol.AuditEvent, error)
}

// Auditor records append-only security audit events into Store with automatic secret redaction.
type Auditor struct {
	mu          sync.RWMutex
	nextSubID   uint64
	subs        map[uint64]auditSubscriber
	failures    atomic.Uint64
	Store       store.Store
	Redactor    *Redactor
	SandboxMode string
	OnEvent     func(protocol.AuditEvent)
	OnError     func(protocol.AuditEvent, error)
}

// Subscribe registers thread-safe audit callbacks and returns an unsubscribe function.
func (a *Auditor) Subscribe(onEvent func(protocol.AuditEvent), onError func(protocol.AuditEvent, error)) func() {
	if a == nil {
		return func() {}
	}
	a.mu.Lock()
	a.nextSubID++
	id := a.nextSubID
	if a.subs == nil {
		a.subs = make(map[uint64]auditSubscriber)
	}
	a.subs[id] = auditSubscriber{onEvent: onEvent, onError: onError}
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			delete(a.subs, id)
			a.mu.Unlock()
		})
	}
}

func (a *Auditor) snapshotCallbacks() (func(protocol.AuditEvent), func(protocol.AuditEvent, error), map[uint64]auditSubscriber) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.OnEvent, a.OnError, maps.Clone(a.subs)
}

func (a *Auditor) FailureCount() uint64 { return a.failures.Load() }

// Observe reports persistence failures without changing the outcome of an already executed action.
func (a *Auditor) Observe(ctx context.Context, evt protocol.AuditEvent) {
	if err := a.Record(ctx, evt); err != nil {
		slog.Error("persist audit event failed", "session_id", evt.SessionID, "turn_id", evt.TurnID, "operation", "append_audit", "action", evt.Action, "error", err)
	}
}

func (a *Auditor) Record(ctx context.Context, evt protocol.AuditEvent) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if evt.ID == "" {
		evt.ID = uuid.New().String()
	}
	if evt.Timestamp.IsZero() {
		evt.Timestamp = time.Now().UTC()
	}
	if evt.SandboxMode == "" {
		evt.SandboxMode = a.SandboxMode
	}
	if a.Redactor != nil {
		evt.Target, _ = a.Redactor.RedactString(evt.Target)
		evt.Details = a.Redactor.RedactMap(evt.Details)
	}
	evt.Target = truncateAuditString(evt.Target, maxAuditDetailBytes)
	evt.Details = boundAuditDetails(evt.Details)
	onEvent, onError, subs := a.snapshotCallbacks()
	if a.Store != nil {
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditPersistTimeout)
		defer cancel()
		if err := a.Store.AppendAudit(persistCtx, evt); err != nil {
			msg := err.Error()
			if a.Redactor != nil {
				msg, _ = a.Redactor.RedactString(msg)
			}
			redactedErr := fmt.Errorf("append audit (session=%s turn=%s action=%s): %s", evt.SessionID, evt.TurnID, evt.Action, msg)
			a.failures.Add(1)
			if onError != nil {
				onError(evt, redactedErr)
			}
			for _, sub := range subs {
				if sub.onError != nil {
					sub.onError(evt, redactedErr)
				}
			}
			return redactedErr
		}
	}
	if onEvent != nil {
		onEvent(evt)
	}
	for _, sub := range subs {
		if sub.onEvent != nil {
			sub.onEvent(evt)
		}
	}
	return nil
}
