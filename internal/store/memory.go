package store

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

// MemoryStore is an in-memory Store implementation for tests, --no-session, and embedded short tasks.
type MemoryStore struct {
	mu        sync.RWMutex
	sessions  map[string]protocol.Session
	messages  map[string]protocol.Message
	sessMsgs  map[string][]string
	blobs     map[string][]byte
	snapshots map[string][]protocol.FileSnapshot
	traces    map[string][]protocol.TurnTrace
	events    map[string][]protocol.Event
	runs      map[string][]protocol.TurnRun
	artifacts map[string][]artifactData
	audits    []protocol.AuditEvent
	followUps map[string][]protocol.QueuedPrompt
	steers    map[string][]protocol.QueuedPrompt
	revisions map[string]int64
	goals     map[string][]byte

	replacements map[string]map[string]ContextReplacement
}

func NewMemory() *MemoryStore {
	return &MemoryStore{
		artifacts: make(map[string][]artifactData),
		sessions:  make(map[string]protocol.Session),
		messages:  make(map[string]protocol.Message),
		sessMsgs:  make(map[string][]string),
		blobs:     make(map[string][]byte),
		snapshots: make(map[string][]protocol.FileSnapshot),
		traces:    make(map[string][]protocol.TurnTrace),
		events:    make(map[string][]protocol.Event), runs: make(map[string][]protocol.TurnRun),
		followUps: make(map[string][]protocol.QueuedPrompt),
		steers:    make(map[string][]protocol.QueuedPrompt),
		revisions: make(map[string]int64),
		goals:     make(map[string][]byte),
	}
}

func (m *MemoryStore) Close() error { return nil }

func cloneSession(s protocol.Session) protocol.Session {
	s.Settings = s.Settings.Clone()
	return s
}

func (m *MemoryStore) CreateSession(_ context.Context, s protocol.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[s.ID]; ok {
		return ErrSessionExists
	}
	m.sessions[s.ID] = cloneSession(s)
	return nil
}

func (m *MemoryStore) GetSession(_ context.Context, id string) (protocol.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok {
		return protocol.Session{}, ErrNotFound
	}
	return cloneSession(s), nil
}

func (m *MemoryStore) ListSessions(_ context.Context, limit int) ([]protocol.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]protocol.Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		cs := cloneSession(s)
		cs.MessageCount = len(m.sessMsgs[s.ID])
		out = append(out, cs)
	}
	slices.SortFunc(out, func(a, b protocol.Session) int {
		return b.UpdatedAt.Compare(a.UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) ListAllSessions(ctx context.Context, limit int) ([]protocol.Session, error) {
	return m.ListSessions(ctx, limit)
}

func (m *MemoryStore) FirstUserMessage(_ context.Context, sessionID string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return "", ErrNotFound
	}
	for _, id := range m.sessMsgs[sessionID] {
		msg, ok := m.messages[id]
		if !ok || msg.Role != protocol.RoleUser || msg.Kind == "steer" || strings.TrimSpace(msg.Content) == "" {
			continue
		}
		return msg.Content, nil
	}
	return "", nil
}

func (m *MemoryStore) UpdateSession(_ context.Context, s protocol.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[s.ID]; !ok {
		return ErrNotFound
	}
	m.sessions[s.ID] = cloneSession(s)
	return nil
}

func (m *MemoryStore) UpdateSessionMode(_ context.Context, workspace, id, mode string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || !sameWorkspace(s.Workspace, workspace) {
		return ErrNotFound
	}
	s.PermissionMode = mode
	s.UpdatedAt = time.Now().UTC()
	m.sessions[id] = s
	return nil
}

func (m *MemoryStore) UpdateSessionSettings(_ context.Context, workspace, id, provider, model string, settings protocol.SessionSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || !sameWorkspace(s.Workspace, workspace) {
		return ErrNotFound
	}
	s.Provider = provider
	s.Model = model
	s.Settings = settings.Clone()
	s.UpdatedAt = time.Now().UTC()
	m.sessions[id] = s
	return nil
}

func (m *MemoryStore) DeleteSession(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	candidates := make(map[string]bool)
	for _, sn := range m.snapshots[id] {
		if sn.BeforeHash != "" {
			candidates[sn.BeforeHash] = true
		}
		if sn.AfterHash != "" {
			candidates[sn.AfterHash] = true
		}
	}
	delete(m.sessions, id)
	for _, mid := range m.sessMsgs[id] {
		delete(m.messages, mid)
	}
	delete(m.sessMsgs, id)
	delete(m.snapshots, id)
	delete(m.traces, id)
	delete(m.runs, id)
	delete(m.events, id)
	delete(m.artifacts, id)
	delete(m.followUps, id)
	delete(m.steers, id)
	delete(m.revisions, id)
	delete(m.goals, id)
	delete(m.replacements, id)
	if len(candidates) > 0 {
		referenced := map[string]bool{}
		for _, snaps := range m.snapshots {
			for _, sn := range snaps {
				if sn.BeforeHash != "" {
					referenced[sn.BeforeHash] = true
				}
				if sn.AfterHash != "" {
					referenced[sn.AfterHash] = true
				}
			}
		}
		for h := range candidates {
			if !referenced[h] {
				delete(m.blobs, h)
			}
		}
	}
	return nil
}

func (m *MemoryStore) AppendMessage(_ context.Context, msg protocol.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if msg.Kind == "steer" {
		list := m.steers[msg.SessionID]
		if idx := slices.IndexFunc(list, func(item protocol.QueuedPrompt) bool { return item.ID == msg.ID }); idx >= 0 {
			m.steers[msg.SessionID] = slices.Delete(list, idx, idx+1)
			m.revisions[msg.SessionID]++
		}
	}
	m.messages[msg.ID] = msg
	m.sessMsgs[msg.SessionID] = append(m.sessMsgs[msg.SessionID], msg.ID)
	if s, ok := m.sessions[msg.SessionID]; ok {
		s.HeadEventID = msg.ID
		s.UpdatedAt = msg.CreatedAt
		m.sessions[msg.SessionID] = s
	}
	return nil
}

func (m *MemoryStore) GetMessage(_ context.Context, id string) (protocol.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	msg, ok := m.messages[id]
	if !ok {
		return protocol.Message{}, ErrNotFound
	}
	return msg, nil
}

func (m *MemoryStore) ListMessages(_ context.Context, sessionID string) ([]protocol.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := m.sessMsgs[sessionID]
	out := make([]protocol.Message, 0, len(ids))
	for _, id := range ids {
		if msg, ok := m.messages[id]; ok {
			out = append(out, msg)
		}
	}
	return out, nil
}

func (m *MemoryStore) ListBranch(_ context.Context, sessionID string, headID string) ([]protocol.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrNotFound
	}
	cur := cmp.Or(headID, s.HeadEventID)
	if cur == "" {
		return nil, nil
	}
	return branch(sessionID, cur, m.messages)
}

func (m *MemoryStore) SearchBranch(_ context.Context, sessionID, headID, query string, limit int) ([]protocol.Message, error) {
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrNotFound
	}
	cur := cmp.Or(headID, s.HeadEventID)
	if cur == "" {
		return nil, nil
	}
	msgs, err := branch(sessionID, cur, m.messages)
	if err != nil {
		return nil, err
	}
	out := make([]protocol.Message, 0, min(limit, len(msgs)))
	for i := len(msgs) - 1; i >= 0 && len(out) < limit; i-- {
		if matchesSearchTerms(msgs[i], terms) {
			out = append(out, msgs[i])
		}
	}
	return out, nil
}

func (m *MemoryStore) SearchMessages(_ context.Context, q string, limit int) ([]protocol.SearchHit, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	msgs := make([]protocol.Message, 0, len(m.messages))
	for _, msg := range m.messages {
		msgs = append(msgs, msg)
	}
	slices.SortFunc(msgs, func(a, b protocol.Message) int {
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	seen := map[string]bool{}
	var out []protocol.SearchHit
	for _, msg := range msgs {
		if seen[msg.SessionID] {
			continue
		}
		snippet, ok := matchSnippet(q, msg.Content, msg.Thinking)
		if !ok {
			continue
		}
		seen[msg.SessionID] = true
		out = append(out, protocol.SearchHit{
			SessionID: msg.SessionID,
			MessageID: msg.ID,
			Snippet:   snippet,
			CreatedAt: msg.CreatedAt,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *MemoryStore) PutBlob(_ context.Context, data []byte) (string, error) {
	h := HashBytes(data)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.blobs[h]; !exists {
		m.blobs[h] = slices.Clone(data)
	}
	return h, nil
}

func (m *MemoryStore) GetBlob(_ context.Context, hash string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.blobs[hash]
	if !ok {
		return nil, ErrNotFound
	}
	return slices.Clone(b), nil
}

func (m *MemoryStore) SaveFileSnapshot(ctx context.Context, snaps ...protocol.FileSnapshot) error {
	return m.SaveFileSnapshotsWithBlobs(ctx, nil, snaps...)
}

func (m *MemoryStore) SaveFileSnapshotsWithBlobs(ctx context.Context, blobs map[string][]byte, snaps ...protocol.FileSnapshot) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for h, data := range blobs {
		if _, exists := m.blobs[h]; !exists {
			m.blobs[h] = slices.Clone(data)
		}
	}
	for _, snap := range snaps {
		m.snapshots[snap.SessionID] = append(m.snapshots[snap.SessionID], snap)
	}
	return nil
}

func (m *MemoryStore) SaveGoal(_ context.Context, sid string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[sid]; !ok {
		return ErrNotFound
	}
	if m.goals == nil {
		m.goals = make(map[string][]byte)
	}
	m.goals[sid] = slices.Clone(data)
	return nil
}

func (m *MemoryStore) ReadGoal(_ context.Context, sid string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sid]; !ok {
		return nil, ErrNotFound
	}
	data, ok := m.goals[sid]
	if !ok {
		return nil, ErrNotFound
	}
	return slices.Clone(data), nil
}

func (m *MemoryStore) FinishSnapshots(_ context.Context, sid string, ids []string, applied bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries := m.snapshots[sid]
	for i := range entries {
		if slices.Contains(ids, entries[i].ID) {
			entries[i].Pending = false
		}
	}
	if !applied {
		m.snapshots[sid] = slices.DeleteFunc(entries, func(s protocol.FileSnapshot) bool { return slices.Contains(ids, s.ID) })
	}
	return nil
}

func (m *MemoryStore) ListFileSnapshots(_ context.Context, sessionID string) ([]protocol.FileSnapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.snapshots[sessionID]), nil
}

func (m *MemoryStore) SaveTrace(_ context.Context, trace protocol.TurnTrace) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.traces[trace.SessionID] = append(m.traces[trace.SessionID], trace)
	return nil
}

func (m *MemoryStore) SaveTurnRun(_ context.Context, run protocol.TurnRun) error {
	if err := run.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	runs := m.runs[run.SessionID]
	if i := slices.IndexFunc(runs, func(r protocol.TurnRun) bool { return r.TurnID == run.TurnID }); i >= 0 {
		old := runs[i].Status
		if old != run.Status && !(old == protocol.TurnRunQueued && (run.Status == protocol.TurnRunRunning || run.Status == protocol.TurnRunFinished)) && !(old == protocol.TurnRunRunning && (run.Status == protocol.TurnRunFinished || run.Status == protocol.TurnRunInterrupted)) {
			return ErrJobBusy
		}
		runs[i] = run
		return nil
	}
	m.runs[run.SessionID] = append(runs, run)
	return nil
}

func (m *MemoryStore) GetTurnRun(_ context.Context, sessionID, turnID string) (protocol.TurnRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, run := range slices.Backward(m.runs[sessionID]) {
		if turnID == "" || run.TurnID == turnID {
			return run, nil
		}
	}
	return protocol.TurnRun{}, ErrNotFound
}

func (m *MemoryStore) ListTraces(_ context.Context, sessionID string, limit int) ([]protocol.TurnTrace, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := slices.Clone(m.traces[sessionID])
	slices.Reverse(list)
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (m *MemoryStore) AppendAudit(_ context.Context, evt protocol.AuditEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audits = append(m.audits, evt)
	return nil
}

func (m *MemoryStore) ListAudit(_ context.Context, sessionID string, limit int) ([]protocol.AuditEvent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []protocol.AuditEvent
	for i := len(m.audits) - 1; i >= 0; i-- {
		a := m.audits[i]
		if sessionID != "" && a.SessionID != sessionID {
			continue
		}
		out = append(out, a)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *MemoryStore) QueueRevision(_ context.Context, sid string) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.revisions[sid], nil
}

func (m *MemoryStore) QueueSteer(_ context.Context, sid, id, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[sid]; !ok {
		return ErrNotFound
	}
	item := protocol.QueuedPrompt{ID: id, SessionID: sid, Kind: "steer", Text: text, CreatedAt: time.Now().UTC()}
	m.steers[sid] = append(m.steers[sid], item)
	m.revisions[sid]++
	return nil
}

func (m *MemoryStore) PendingSteers(_ context.Context, sid string) ([]protocol.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]protocol.Message, 0, len(m.steers[sid]))
	for _, item := range m.steers[sid] {
		out = append(out, protocol.Message{ID: item.ID, SessionID: sid, Role: protocol.RoleUser, Kind: "steer", Content: item.Text, CreatedAt: item.CreatedAt})
	}
	return out, nil
}

func (m *MemoryStore) EditQueued(ctx context.Context, item protocol.QueuedPrompt, rev int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	sid := item.SessionID
	if m.revisions[sid] != rev {
		return ErrQueueConflict
	}
	list := m.followUps[sid]
	if item.Kind == "steer" {
		list = m.steers[sid]
	} else if item.Kind != "followup" {
		return ErrNotFound
	}
	idx := slices.IndexFunc(list, func(p protocol.QueuedPrompt) bool { return p.ID == item.ID })
	if idx < 0 {
		return ErrNotFound
	}
	list[idx].Text = item.Text
	list[idx].Images = slices.Clone(item.Images)
	m.revisions[sid]++
	return nil
}

func (m *MemoryStore) RemoveSteer(_ context.Context, sid, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.steers[sid]
	idx := slices.IndexFunc(list, func(p protocol.QueuedPrompt) bool { return p.ID == id })
	if idx < 0 {
		return false, nil
	}
	m.steers[sid] = slices.Delete(list, idx, idx+1)
	m.revisions[sid]++
	return true, nil
}

func (m *MemoryStore) ClearSteers(_ context.Context, sid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.steers[sid]) > 0 {
		delete(m.steers, sid)
		m.revisions[sid]++
	}
	return nil
}

func (m *MemoryStore) EnqueueFollowUp(_ context.Context, item protocol.QueuedPrompt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[item.SessionID]; !ok {
		return ErrNotFound
	}
	item.Kind = "followup"
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}
	item.Images = slices.Clone(item.Images)
	m.followUps[item.SessionID] = append(m.followUps[item.SessionID], item)
	m.revisions[item.SessionID]++
	return nil
}

func (m *MemoryStore) ListFollowUps(_ context.Context, sid string) ([]protocol.QueuedPrompt, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.followUps[sid]), nil
}

func (m *MemoryStore) PopFollowUp(_ context.Context, sid string) (protocol.QueuedPrompt, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.followUps[sid]
	if len(list) == 0 {
		return protocol.QueuedPrompt{}, false, nil
	}
	head := list[0]
	if slices.ContainsFunc(m.runs[sid], func(r protocol.TurnRun) bool {
		return r.TurnID == head.ID && r.Status == protocol.TurnRunQueued
	}) {
		return protocol.QueuedPrompt{}, false, nil
	}
	m.followUps[sid] = slices.Delete(list, 0, 1)
	m.revisions[sid]++
	return head, true, nil
}

func (m *MemoryStore) RemoveFollowUp(_ context.Context, sid, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.followUps[sid]
	idx := slices.IndexFunc(list, func(p protocol.QueuedPrompt) bool { return p.ID == id })
	if idx < 0 {
		return false, nil
	}
	m.cancelWaiting(sid, id)
	m.followUps[sid] = slices.Delete(list, idx, idx+1)
	m.revisions[sid]++
	return true, nil
}

func (m *MemoryStore) ClearFollowUps(_ context.Context, sid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.followUps[sid]) > 0 {
		m.cancelWaiting(sid, "")
		delete(m.followUps, sid)
		m.revisions[sid]++
	}
	return nil
}

func (m *MemoryStore) cancelWaiting(sid, id string) {
	for i, r := range m.runs[sid] {
		if r.Status == protocol.TurnRunQueued && (id == "" || id == r.TurnID) {
			r.Status = protocol.TurnRunFinished
			r.StopReason = "cancelled"
			r.FinishedAt = time.Now().UTC()
			m.runs[sid][i] = r
		}
	}
}

// SaveQueuedJob couples follow-up changes to the run status under one lock.
func (m *MemoryStore) SaveQueuedJob(j Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := j.Run
	if err := r.Validate(); err != nil {
		return err
	}
	if j.FromQueue && r.Status != protocol.TurnRunRunning || !j.FromQueue && r.Status != protocol.TurnRunQueued {
		return ErrJobBusy
	}
	sid := r.SessionID
	if _, ok := m.sessions[sid]; !ok {
		return ErrNotFound
	}
	if j.FromQueue {
		list := m.followUps[sid]
		if len(list) == 0 || list[0].ID != r.TurnID {
			return ErrJobBusy
		}
		m.followUps[sid] = slices.Delete(list, 0, 1)
		m.revisions[sid]++
		for i, prev := range m.runs[sid] {
			if prev.TurnID == r.TurnID {
				r.CreatedAt = prev.CreatedAt
				m.runs[sid][i] = r
				return nil
			}
		}
	} else {
		created := r.CreatedAt
		if created.IsZero() {
			created = time.Now().UTC()
		}
		m.followUps[sid] = append(m.followUps[sid], protocol.QueuedPrompt{ID: r.TurnID, SessionID: sid, Kind: "followup", Text: j.Prompt, Images: slices.Clone(j.Images), Schema: j.Schema, RequestID: j.RequestID, CreatedAt: created})
		m.revisions[sid]++
	}
	m.runs[sid] = append(m.runs[sid], r)
	return nil
}

func (m *MemoryStore) QueueDepth(context.Context) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, items := range m.followUps {
		n += len(items)
	}
	return n, nil
}
