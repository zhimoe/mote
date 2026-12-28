package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"slices"

	"github.com/zhimoe/mote/internal/protocol"
)

var ErrArtifactLimit = errors.New("session artifact limit reached")

type artifactData struct {
	meta protocol.Artifact
	data []byte
}

func (m *MemoryStore) SaveArtifact(ctx context.Context, a protocol.Artifact, data []byte, limit int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := m.sessions[a.SessionID]; !ok {
		return ErrNotFound
	}
	if len(m.artifacts[a.SessionID]) >= limit {
		return ErrArtifactLimit
	}
	for _, entry := range m.artifacts[a.SessionID] {
		if a.ID == entry.meta.ID {
			return errors.New("duplicate artifact")
		}
	}
	m.artifacts[a.SessionID] = append(m.artifacts[a.SessionID], artifactData{a, slices.Clone(data)})
	return nil
}

func (m *MemoryStore) ListArtifacts(_ context.Context, sid string) ([]protocol.Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sid]; !ok {
		return nil, ErrNotFound
	}
	out := make([]protocol.Artifact, 0, len(m.artifacts[sid]))
	for _, entry := range m.artifacts[sid] {
		out = append(out, entry.meta)
	}
	return out, nil
}

func (m *MemoryStore) GetArtifact(_ context.Context, sid, id string) (protocol.Artifact, []byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, entry := range m.artifacts[sid] {
		if entry.meta.ID == id {
			return entry.meta, slices.Clone(entry.data), nil
		}
	}
	return protocol.Artifact{}, nil, ErrNotFound
}

func (s *SQLiteStore) SaveArtifact(ctx context.Context, a protocol.Artifact, data []byte, limit int) error {
	if err := s.checkOwner(ctx, a.SessionID); err != nil {
		return err
	}
	meta, err := json.Marshal(a)
	if err != nil {
		return err
	}
	// Count and insert in one statement, including concurrent uploads.
	res, err := s.db.ExecContext(ctx, `INSERT INTO artifacts(id,session_id,metadata,content)
    SELECT ?,id,?,? FROM sessions WHERE id=? AND (?='' OR `+wsMatch("workspace")+`)
    AND (SELECT count(*) FROM artifacts WHERE session_id=?)<?`,
		a.ID, string(meta), data, a.SessionID, s.workspace, s.workspace, a.SessionID, limit)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrArtifactLimit
	}
	return err
}

func (s *SQLiteStore) ListArtifacts(ctx context.Context, sid string) (result []protocol.Artifact, err error) {
	if _, err := s.GetSession(ctx, sid); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT metadata FROM artifacts WHERE session_id=? ORDER BY rowid", sid)
	if err != nil {
		return nil, err
	}
	defer func() {
		if e := rows.Close(); err == nil {
			err = e
		}
	}()
	out := []protocol.Artifact{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var a protocol.Artifact
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) GetArtifact(ctx context.Context, sid, id string) (protocol.Artifact, []byte, error) {
	var a protocol.Artifact
	var raw, data []byte
	err := s.db.QueryRowContext(ctx, `SELECT metadata,content FROM artifacts JOIN sessions ON sessions.id=artifacts.session_id
    WHERE session_id=? AND artifacts.id=? AND (?='' OR `+wsMatch("workspace")+`)`, sid, id, s.workspace, s.workspace).Scan(&raw, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil, ErrNotFound
	}
	if err != nil {
		return a, nil, err
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, nil, err
	}
	return a, data, nil
}
