package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/protocol"
	_ "modernc.org/sqlite"
)

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	workspace TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	head_event_id TEXT NOT NULL DEFAULT '',
	parent_session TEXT NOT NULL DEFAULT '',
	agent_profile TEXT NOT NULL DEFAULT '',
	permission_mode TEXT NOT NULL DEFAULT '',
	settings_json TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS goal_states(session_id TEXT PRIMARY KEY, state BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS schedules(id TEXT PRIMARY KEY,session_id TEXT NOT NULL, due INTEGER NOT NULL,interval_sec INTEGER NOT NULL,prompt TEXT NOT NULL,watch TEXT NOT NULL,stamp TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_schedules_due ON schedules(due);
CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	parent_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL DEFAULT '',
	thinking TEXT NOT NULL DEFAULT '',
	images_json TEXT NOT NULL DEFAULT '',
	tool_calls_json TEXT NOT NULL DEFAULT '',
	tool_result_json TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT '',
	metadata_json TEXT NOT NULL DEFAULT '',
	search_text TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, created_at);

CREATE TABLE IF NOT EXISTS artifacts (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    metadata TEXT NOT NULL,
    content BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_artifacts_session ON artifacts(session_id);

CREATE TABLE IF NOT EXISTS blobs (
	hash TEXT PRIMARY KEY,
	data BLOB NOT NULL
);

CREATE TABLE IF NOT EXISTS file_snapshots (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	path TEXT NOT NULL,
	before_hash TEXT NOT NULL DEFAULT '',
	before_exist INTEGER NOT NULL DEFAULT 0,
	after_hash TEXT NOT NULL DEFAULT '',
	after_exist INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_snapshots_session ON file_snapshots(session_id, created_at);

CREATE TABLE IF NOT EXISTS traces (
	turn_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	started_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_traces_session ON traces(session_id, started_at DESC);

CREATE TABLE IF NOT EXISTS turn_runs (
	turn_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('queued','running','finished','interrupted')),
	stop_reason TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	finished_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_turn_runs_session ON turn_runs(session_id, created_at DESC);

CREATE TABLE IF NOT EXISTS session_events(session_id TEXT NOT NULL,seq INTEGER NOT NULL,event BLOB NOT NULL,PRIMARY KEY(session_id,seq));
CREATE TABLE IF NOT EXISTS queued_steers(id TEXT PRIMARY KEY,session_id TEXT NOT NULL,instruction TEXT NOT NULL,created_at TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS idx_steer_session ON queued_steers(session_id);
CREATE TABLE IF NOT EXISTS queued_followups(id TEXT PRIMARY KEY,session_id TEXT NOT NULL,prompt TEXT NOT NULL,images_json TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS idx_followup_session ON queued_followups(session_id);
CREATE TABLE IF NOT EXISTS queued_metadata(id TEXT PRIMARY KEY REFERENCES queued_followups(id) ON DELETE CASCADE, schema_text TEXT NOT NULL, request_id TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS queue_revisions(session_id TEXT PRIMARY KEY, revision INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS context_replacements(session_id TEXT NOT NULL, message_id TEXT NOT NULL, reason TEXT NOT NULL, replacement TEXT NOT NULL, original_bytes INTEGER NOT NULL DEFAULT 0, spill_path TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, PRIMARY KEY(session_id, message_id));
CREATE TRIGGER IF NOT EXISTS cancel_queued_run AFTER DELETE ON queued_followups
BEGIN
 UPDATE turn_runs SET status='finished',stop_reason='cancelled',finished_at=CAST(unixepoch('subsec')*1000000000 AS INTEGER)
 WHERE session_id=OLD.session_id AND turn_id=OLD.id AND status='queued';
END;
CREATE TABLE IF NOT EXISTS interrupted_jobs(turn_id TEXT PRIMARY KEY REFERENCES turn_runs(turn_id) ON DELETE CASCADE, payload BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS turn_jobs(session_id TEXT PRIMARY KEY,turn_id TEXT UNIQUE NOT NULL,payload BLOB NOT NULL, owner TEXT NOT NULL DEFAULT '',lease INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS request_keys(session_id TEXT NOT NULL,request_key TEXT NOT NULL,digest TEXT NOT NULL,turn_id TEXT NOT NULL,PRIMARY KEY(session_id,request_key));
CREATE TABLE IF NOT EXISTS audit_events (
	id TEXT PRIMARY KEY,
	timestamp TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	turn_id TEXT NOT NULL DEFAULT '',
	category TEXT NOT NULL,
	action TEXT NOT NULL,
	outcome TEXT NOT NULL,
	risk_level TEXT NOT NULL DEFAULT '',
	actor TEXT NOT NULL DEFAULT '',
	target TEXT NOT NULL DEFAULT '',
	sandbox_mode TEXT NOT NULL DEFAULT '',
	details_json TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_audit_time ON audit_events(timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_audit_session ON audit_events(session_id, timestamp DESC);
`

// SQLiteStore persists sessions, messages, snapshots, traces, and audit events in SQLite.
type SQLiteStore struct {
	db        *sql.DB
	workspace string
}

func sameWorkspace(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func wsMatch(col string) string {
	if runtime.GOOS == "windows" {
		return "LOWER(" + col + ")=LOWER(?)"
	}
	return col + "=?"
}

// NewWorkspaceSQLite limits runtime queries to sessions belonging to one root.
func NewWorkspaceSQLite(path, root string) (*SQLiteStore, error) {
	if root == "" {
		return nil, errors.New("missing SQLite workspace")
	}
	st, err := NewSQLite(path)
	if err != nil {
		return nil, err
	}
	st.workspace = root
	return st, nil
}

func NewSQLite(dbPath string) (*SQLiteStore, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir db dir: %w", err)
		}
	}
	// PRAGMAs like busy_timeout are connection-local, including on reconnect.
	// Acquire the writer lock before a transaction reads its initial snapshot.
	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	dsn := dbPath + sep + "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite handles single-writer best with bounded pool + WAL + busy_timeout.
	db.SetMaxOpenConns(4)
	if dbPath == ":memory:" {
		db.SetMaxOpenConns(1)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if _, err := db.Exec(sqliteSchema); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate sqlite schema: %w", err), db.Close())
	}
	if err := migrateSearch(db); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate search index: %w", err), db.Close())
	}
	if err := migrateBranchSearch(db); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate branch search index: %w", err), db.Close())
	}
	if err := migrateWorkspace(db); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate workspace: %w", err), db.Close())
	}
	if err := migrateSessionSettings(db); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate session settings: %w", err), db.Close())
	}
	if err := migrateQueue(db); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate queue: %w", err), db.Close())
	}
	return &SQLiteStore{db: db}, nil
}

func migrateQueue(db *sql.DB) error {
	for _, col := range []struct{ table, name, def string }{
		{"queued_steers", "created_at", "TEXT NOT NULL DEFAULT ''"},
		{"queued_followups", "created_at", "TEXT NOT NULL DEFAULT ''"},
	} {
		var exists bool
		if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('" + col.table + "') WHERE name='" + col.name + "')").Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := db.Exec("ALTER TABLE " + col.table + " ADD COLUMN " + col.name + " " + col.def); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateSessionSettings(db *sql.DB) error {
	var exists bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('sessions') WHERE name='settings_json')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err := db.Exec("ALTER TABLE sessions ADD COLUMN settings_json TEXT NOT NULL DEFAULT ''")
	return err
}

// Capture ownership once. Deleting a session or reusing its ID must never
// move prior audit events to a different workspace.
func migrateWorkspace(db *sql.DB) (err error) {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if e := tx.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) {
			err = errors.Join(err, e)
		}
	}()
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('audit_events') WHERE name='workspace')").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec("ALTER TABLE audit_events ADD COLUMN workspace TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE audit_events SET workspace=COALESCE((SELECT workspace FROM sessions WHERE id=audit_events.session_id),'')"); err != nil {
			return err
		}
	}
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('file_snapshots') WHERE name='pending')").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec("ALTER TABLE file_snapshots ADD COLUMN before_mode INTEGER"); err != nil {
			return err
		}
		if _, err := tx.Exec("ALTER TABLE file_snapshots ADD COLUMN pending INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('sessions') WHERE name='permission_mode')").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN permission_mode TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func encodeSessionSettings(settings protocol.SessionSettings) (string, error) {
	data, err := json.Marshal(settings)
	if err != nil {
		return "", err
	}
	if string(data) == "{}" {
		return "", nil
	}
	return string(data), nil
}

func decodeSessionSettings(raw string) (protocol.SessionSettings, error) {
	if strings.TrimSpace(raw) == "" {
		return protocol.SessionSettings{}, nil
	}
	var settings protocol.SessionSettings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return protocol.SessionSettings{}, err
	}
	return settings, nil
}

func (s *SQLiteStore) CreateSession(ctx context.Context, sess protocol.Session) error {
	return s.insertSession(ctx, s.db, sess)
}
func (s *SQLiteStore) insertSession(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, sess protocol.Session) error {
	if s.workspace != "" && !sameWorkspace(sess.Workspace, s.workspace) {
		return ErrNotFound
	}
	settingsJSON, err := encodeSessionSettings(sess.Settings)
	if err != nil {
		return fmt.Errorf("encode session settings: %w", err)
	}
	res, err := db.ExecContext(ctx,
		`INSERT INTO sessions (id, title, workspace, provider, model, head_event_id, parent_session, agent_profile, permission_mode, settings_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		sess.ID, sess.Title, sess.Workspace, sess.Provider, sess.Model,
		sess.HeadEventID, sess.ParentSession, sess.AgentProfile, sess.PermissionMode, settingsJSON,
		sess.CreatedAt.UTC().Format(time.RFC3339Nano),
		sess.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrSessionExists
	}
	return err
}

func (s *SQLiteStore) checkOwner(ctx context.Context, id string) error {
	if s.workspace == "" {
		return nil
	}
	_, err := s.GetSession(ctx, id)
	return err
}

func (s *SQLiteStore) GetSession(ctx context.Context, id string) (protocol.Session, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, title, workspace, provider, model, head_event_id, parent_session, agent_profile, permission_mode, settings_json, created_at, updated_at
		 FROM sessions WHERE id = ? AND (?='' OR `+wsMatch("workspace")+`)`, id, s.workspace, s.workspace)
	return scanSession(row)
}

func scanSessionWithCount(sc interface{ Scan(...any) error }) (protocol.Session, error) {
	var sess protocol.Session
	var settingsJSON, created, updated string
	if err := sc.Scan(
		&sess.ID, &sess.Title, &sess.Workspace, &sess.Provider, &sess.Model,
		&sess.HeadEventID, &sess.ParentSession, &sess.AgentProfile, &sess.PermissionMode, &settingsJSON,
		&created, &updated, &sess.MessageCount,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.Session{}, ErrNotFound
		}
		return protocol.Session{}, err
	}
	settings, err := decodeSessionSettings(settingsJSON)
	if err != nil {
		return protocol.Session{}, err
	}
	sess.Settings = settings
	sess.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return protocol.Session{}, fmt.Errorf("parse session %s created_at: %w", sess.ID, err)
	}
	sess.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return protocol.Session{}, fmt.Errorf("parse session %s updated_at: %w", sess.ID, err)
	}
	return sess, nil
}

func (s *SQLiteStore) ListSessions(ctx context.Context, limit int) (out []protocol.Session, err error) {
	query := `SELECT id, title, workspace, provider, model, head_event_id, parent_session, agent_profile, permission_mode, settings_json, created_at, updated_at,
	                 (SELECT COUNT(*) FROM messages m WHERE m.session_id = sessions.id)
	          FROM sessions WHERE (?='' OR ` + wsMatch("workspace") + `) ORDER BY updated_at DESC`
	args := []any{s.workspace, s.workspace}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		sess, err := scanSessionWithCount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ListAllSessions lists sessions across all workspaces in the database, newest first.
func (s *SQLiteStore) ListAllSessions(ctx context.Context, limit int) (out []protocol.Session, err error) {
	query := `SELECT id, title, workspace, provider, model, head_event_id, parent_session, agent_profile, permission_mode, settings_json, created_at, updated_at,
	                 (SELECT COUNT(*) FROM messages m WHERE m.session_id = sessions.id)
	          FROM sessions ORDER BY updated_at DESC`
	var args []any
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		sess, err := scanSessionWithCount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) FirstUserMessage(ctx context.Context, sessionID string) (text string, err error) {
	if err := s.checkOwner(ctx, sessionID); err != nil {
		return "", err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT content FROM messages
		 WHERE session_id = ? AND role = ? AND kind != 'steer' AND content != ''
		 ORDER BY created_at ASC, rowid ASC`,
		sessionID, string(protocol.RoleUser),
	)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return "", err
		}
		if strings.TrimSpace(content) != "" {
			return content, nil
		}
	}
	return "", rows.Err()
}

func (s *SQLiteStore) UpdateSession(ctx context.Context, sess protocol.Session) error {
	if s.workspace != "" && !sameWorkspace(sess.Workspace, s.workspace) {
		return ErrNotFound
	}
	settingsJSON, err := encodeSessionSettings(sess.Settings)
	if err != nil {
		return fmt.Errorf("encode session settings: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET title=?, workspace=?, provider=?, model=?, head_event_id=?, parent_session=?, agent_profile=?, permission_mode=?, settings_json=?, updated_at=?
		 WHERE id=? AND `+wsMatch("workspace"),
		sess.Title, sess.Workspace, sess.Provider, sess.Model,
		sess.HeadEventID, sess.ParentSession, sess.AgentProfile, sess.PermissionMode, settingsJSON,
		sess.UpdatedAt.UTC().Format(time.RFC3339Nano), sess.ID, sess.Workspace,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Do not overwrite a head advanced by an in-flight turn.
func (s *SQLiteStore) UpdateSessionMode(ctx context.Context, workspace, id, mode string) error {
	if s.workspace != "" && !sameWorkspace(s.workspace, workspace) {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET permission_mode=?,updated_at=? WHERE id=? AND `+wsMatch("workspace"), mode, time.Now().UTC().Format(time.RFC3339Nano), id, workspace)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) UpdateSessionSettings(ctx context.Context, workspace, id, provider, model string, settings protocol.SessionSettings) error {
	if s.workspace != "" && !sameWorkspace(s.workspace, workspace) {
		return ErrNotFound
	}
	settingsJSON, err := encodeSessionSettings(settings)
	if err != nil {
		return fmt.Errorf("encode session settings: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET provider=?, model=?, settings_json=?, updated_at=? WHERE id=? AND `+wsMatch("workspace"),
		provider, model, settingsJSON, time.Now().UTC().Format(time.RFC3339Nano), id, workspace)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) DeleteSession(ctx context.Context, id string) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()
	if s.workspace != "" {
		var found int
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id=? AND "+wsMatch("workspace"), id, s.workspace).Scan(&found); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
	}
	var candidateBlobs []string
	if err := func() (retErr error) {
		blobRows, qErr := tx.QueryContext(ctx,
			`SELECT before_hash FROM file_snapshots WHERE session_id = ? AND before_hash != ''
			 UNION
			 SELECT after_hash FROM file_snapshots WHERE session_id = ? AND after_hash != ''`, id, id)
		if qErr != nil {
			return qErr
		}
		defer func() {
			retErr = errors.Join(retErr, blobRows.Close())
		}()
		for blobRows.Next() {
			var h string
			if scanErr := blobRows.Scan(&h); scanErr != nil {
				return scanErr
			}
			candidateBlobs = append(candidateBlobs, h)
		}
		return blobRows.Err()
	}(); err != nil {
		return err
	}

	for _, q := range []string{
		`DELETE FROM goal_states WHERE session_id = ?`, `DELETE FROM schedules WHERE session_id = ?`,
		`DELETE FROM messages WHERE session_id = ?`,
		`DELETE FROM file_snapshots WHERE session_id = ?`,
		`DELETE FROM traces WHERE session_id = ?`,
		`DELETE FROM artifacts WHERE session_id = ?`,
		`DELETE FROM queued_steers WHERE session_id = ?`,
		`DELETE FROM queued_followups WHERE session_id = ?`,
		`DELETE FROM queue_revisions WHERE session_id = ?`,
		`DELETE FROM context_replacements WHERE session_id = ?`,
		`DELETE FROM turn_jobs WHERE session_id = ?`, `DELETE FROM request_keys WHERE session_id = ?`, `DELETE FROM session_events WHERE session_id = ?`,
		`DELETE FROM turn_runs WHERE session_id = ?`,
		`DELETE FROM sessions WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	for _, h := range candidateBlobs {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM blobs WHERE hash = ? AND NOT EXISTS (
				SELECT 1 FROM file_snapshots WHERE before_hash = ? OR after_hash = ?
			)`, h, h, h); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) AppendMessage(ctx context.Context, msg protocol.Message) error {
	return s.snapshotTx(ctx, msg.SessionID, func(tx *sql.Tx) error { return appendMessageTx(ctx, tx, msg) })
}
func appendMessageTx(ctx context.Context, tx *sql.Tx, msg protocol.Message) error {
	var imgJSON, tcJSON, trJSON, metaJSON string
	if len(msg.Images) > 0 {
		b, err := json.Marshal(msg.Images)
		if err != nil {
			return err
		}
		imgJSON = string(b)
	}
	if len(msg.ToolCalls) > 0 {
		b, err := json.Marshal(msg.ToolCalls)
		if err != nil {
			return err
		}
		tcJSON = string(b)
	}
	if msg.ToolRes != nil {
		b, err := json.Marshal(msg.ToolRes)
		if err != nil {
			return err
		}
		trJSON = string(b)
	}
	if len(msg.Metadata) > 0 {
		b, err := json.Marshal(msg.Metadata)
		if err != nil {
			return err
		}
		metaJSON = string(b)
	}
	ts := msg.CreatedAt.UTC().Format(time.RFC3339Nano)
	_, err := tx.ExecContext(ctx,
		`INSERT INTO messages (id, parent_id, session_id, role, content, thinking, images_json, tool_calls_json, tool_result_json, kind, metadata_json, search_text, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.ParentID, msg.SessionID, string(msg.Role), msg.Content, msg.Thinking,
		imgJSON, tcJSON, trJSON, msg.Kind, metaJSON, strings.ToLower(msg.SearchText()), ts,
	)
	if err != nil {
		return err
	}
	if msg.Kind == "steer" {
		res, delErr := tx.ExecContext(ctx, "DELETE FROM queued_steers WHERE session_id=? AND id=?", msg.SessionID, msg.ID)
		if delErr != nil {
			return delErr
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n > 0 {
			if err = bumpQueueRevisionTx(ctx, tx, msg.SessionID); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE sessions SET head_event_id = ?, updated_at = ? WHERE id = ?`,
		msg.ID, ts, msg.SessionID,
	)
	if err != nil {
		return err
	}
	return nil
}

func (s *SQLiteStore) GetMessage(ctx context.Context, id string) (protocol.Message, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, parent_id, session_id, role, content, thinking, images_json, tool_calls_json, tool_result_json, kind, metadata_json, created_at
		 FROM messages WHERE id = ? AND (?='' OR session_id IN (SELECT id FROM sessions WHERE `+wsMatch("workspace")+`))`, id, s.workspace, s.workspace)
	return scanMessage(row)
}

func (s *SQLiteStore) ListMessages(ctx context.Context, sessionID string) (out []protocol.Message, err error) {
	if err := s.checkOwner(ctx, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, parent_id, session_id, role, content, thinking, images_json, tool_calls_json, tool_result_json, kind, metadata_json, created_at
		 FROM messages WHERE session_id = ? ORDER BY created_at ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListBranch(ctx context.Context, sessionID string, headID string) ([]protocol.Message, error) {
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	cur := cmp.Or(headID, sess.HeadEventID)
	if cur == "" {
		return nil, nil
	}
	all, err := s.ListMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]protocol.Message, len(all))
	for _, m := range all {
		byID[m.ID] = m
	}
	return branch(sessionID, cur, byID)
}

// SearchBranch searches only the active branch, newest message first. Terms
// of three or more runes are answered by the FTS5 trigram index; shorter
// terms fall back to instr() over the materialized lowercase search_text.
func (s *SQLiteStore) SearchBranch(ctx context.Context, sessionID, headID, query string, limit int) (out []protocol.Message, err error) {
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	cur := cmp.Or(headID, sess.HeadEventID)
	if cur == "" {
		return nil, nil
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE id = ? AND session_id = ?`, cur, sessionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s at message %s", ErrInvalidBranch, sessionID, cur)
		}
		return nil, err
	}
	var ftsTerms, shortTerms []string
	for _, term := range terms {
		if utf8.RuneCountInString(term) >= 3 {
			ftsTerms = append(ftsTerms, term)
		} else {
			shortTerms = append(shortTerms, term)
		}
	}
	sqlQuery := `WITH RECURSIVE chain(id, parent_id, path, depth) AS (
		SELECT id, parent_id, ',' || id || ',', 0 FROM messages WHERE id = ? AND session_id = ?
		UNION ALL
		SELECT m.id, m.parent_id, chain.path || m.id || ',', chain.depth + 1
		FROM messages m JOIN chain ON m.id = chain.parent_id
		WHERE m.session_id = ? AND chain.depth < 100000 AND instr(chain.path, ',' || m.id || ',') = 0
	)
	SELECT m.id, m.role, m.content, m.thinking, m.tool_calls_json, m.tool_result_json, m.created_at
	FROM chain c JOIN messages m ON m.id = c.id WHERE 1=1`
	args := []any{cur, sessionID, sessionID}
	if len(ftsTerms) > 0 {
		parts := make([]string, 0, len(ftsTerms))
		for _, term := range ftsTerms {
			parts = append(parts, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
		}
		sqlQuery += ` AND m.rowid IN (SELECT rowid FROM messages_search_fts WHERE messages_search_fts MATCH ?)`
		args = append(args, strings.Join(parts, " AND "))
	}
	for _, term := range shortTerms {
		sqlQuery += ` AND instr(m.search_text, ?) > 0`
		args = append(args, term)
	}
	sqlQuery += ` ORDER BY c.depth ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var id, role, content, thinking, tcJSON, trJSON, created string
		if err := rows.Scan(&id, &role, &content, &thinking, &tcJSON, &trJSON, &created); err != nil {
			return nil, err
		}
		msg := protocol.Message{ID: id, SessionID: sessionID, Role: protocol.Role(role), Content: content, Thinking: thinking}
		msg.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, fmt.Errorf("parse message %s created_at: %w", id, err)
		}
		if tcJSON != "" {
			if err := json.Unmarshal([]byte(tcJSON), &msg.ToolCalls); err != nil {
				return nil, fmt.Errorf("decode message %s tool_calls: %w", id, err)
			}
		}
		if trJSON != "" {
			var tr protocol.ToolResult
			if err := json.Unmarshal([]byte(trJSON), &tr); err != nil {
				return nil, fmt.Errorf("decode message %s tool_result: %w", id, err)
			}
			msg.ToolRes = &tr
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) PutBlob(ctx context.Context, data []byte) (string, error) {
	h := HashBytes(data)
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO blobs (hash, data) VALUES (?, ?)`, h, data)
	return h, err
}

func (s *SQLiteStore) GetBlob(ctx context.Context, hash string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM blobs WHERE hash = ?`, hash).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}

func (s *SQLiteStore) snapshotTx(ctx context.Context, sid string, fn func(*sql.Tx) error) (err error) {
	if err := s.checkOwner(ctx, sid); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if e := tx.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) {
			err = errors.Join(err, e)
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) SaveFileSnapshot(ctx context.Context, snaps ...protocol.FileSnapshot) error {
	return s.SaveFileSnapshotsWithBlobs(ctx, nil, snaps...)
}

func (s *SQLiteStore) SaveFileSnapshotsWithBlobs(ctx context.Context, blobs map[string][]byte, snaps ...protocol.FileSnapshot) error {
	if len(snaps) == 0 && len(blobs) == 0 {
		return nil
	}
	if len(snaps) == 0 {
		for h, data := range blobs {
			if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO blobs (hash, data) VALUES (?, ?)`, h, data); err != nil {
				return err
			}
		}
		return nil
	}
	return s.snapshotTx(ctx, snaps[0].SessionID, func(tx *sql.Tx) error {
		for h, data := range blobs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO blobs (hash, data) VALUES (?, ?)`, h, data); err != nil {
				return err
			}
		}
		for _, snap := range snaps {
			if snap.SessionID != snaps[0].SessionID {
				return errors.New("mixed-session snapshot group")
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO file_snapshots (id,session_id,message_id,path,before_hash,before_exist,after_hash,after_exist,created_at,before_mode,pending)
                VALUES (?,?,?,?,?,?,?,?,?,?,?)`, snap.ID, snap.SessionID, snap.MessageID, snap.Path, snap.BeforeHash, snap.BeforeExist, snap.AfterHash, snap.AfterExist, snap.CreatedAt.UTC().Format(time.RFC3339Nano), snap.BeforeMode, snap.Pending)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *SQLiteStore) FinishSnapshots(ctx context.Context, sid string, ids []string, applied bool) error {
	query := "UPDATE file_snapshots SET pending=0 WHERE session_id=? AND id=? AND pending=1"
	if !applied {
		query = "DELETE FROM file_snapshots WHERE session_id=? AND id=? AND pending=1"
	}
	return s.snapshotTx(ctx, sid, func(tx *sql.Tx) error {
		for _, id := range ids {
			res, err := tx.ExecContext(ctx, query, sid, id)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrNotFound
			}
		}
		return nil
	})
}

func (s *SQLiteStore) ListFileSnapshots(ctx context.Context, sessionID string) (out []protocol.FileSnapshot, err error) {
	if err := s.checkOwner(ctx, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, session_id, message_id, path, before_hash, before_exist, after_hash, after_exist, created_at, before_mode, pending
		 FROM file_snapshots WHERE session_id = ? ORDER BY rowid ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var snap protocol.FileSnapshot
		var bExist, aExist int
		var ts string
		if err := rows.Scan(&snap.ID, &snap.SessionID, &snap.MessageID, &snap.Path, &snap.BeforeHash, &bExist, &snap.AfterHash, &aExist, &ts, &snap.BeforeMode, &snap.Pending); err != nil {
			return nil, err
		}
		snap.BeforeExist = bExist != 0
		snap.AfterExist = aExist != 0
		createdAt, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			return nil, fmt.Errorf("parse snapshot %s created_at: %w", snap.ID, err)
		}
		snap.CreatedAt = createdAt
		out = append(out, snap)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) SaveTrace(ctx context.Context, trace protocol.TurnTrace) error {
	if err := s.checkOwner(ctx, trace.SessionID); err != nil {
		return err
	}
	payload, err := json.Marshal(trace)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO traces (turn_id, session_id, payload_json, started_at) VALUES (?, ?, ?, ?)`,
		trace.TurnID, trace.SessionID, string(payload), trace.StartedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

func (s *SQLiteStore) SaveTurnRun(ctx context.Context, run protocol.TurnRun) error {
	if err := s.checkOwner(ctx, run.SessionID); err != nil {
		return err
	}
	if err := run.Validate(); err != nil {
		return err
	}
	var finishedAt int64
	if !run.FinishedAt.IsZero() {
		finishedAt = run.FinishedAt.UnixNano()
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO turn_runs (turn_id, session_id, status, stop_reason, created_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(turn_id) DO UPDATE SET
		status = excluded.status, stop_reason = excluded.stop_reason, finished_at = excluded.finished_at
 WHERE turn_runs.session_id=excluded.session_id AND (turn_runs.status=excluded.status OR
 (turn_runs.status='queued' AND excluded.status IN ('running','finished')) OR
 (turn_runs.status='running' AND excluded.status IN ('finished','interrupted')))`,
		run.TurnID, run.SessionID, run.Status, run.StopReason, run.CreatedAt.UnixNano(), finishedAt)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrJobBusy
	}
	return err
}

func (s *SQLiteStore) GetTurnRun(ctx context.Context, sessionID, turnID string) (protocol.TurnRun, error) {
	if err := s.checkOwner(ctx, sessionID); err != nil {
		return protocol.TurnRun{}, err
	}
	var run protocol.TurnRun
	var createdAt, finishedAt int64
	query := `SELECT turn_id, session_id, status, stop_reason, created_at, finished_at FROM turn_runs WHERE session_id = ?`
	args := []any{sessionID}
	if turnID != "" {
		query += ` AND turn_id = ?`
		args = append(args, turnID)
	}
	query += ` ORDER BY created_at DESC LIMIT 1`
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&run.TurnID, &run.SessionID, &run.Status, &run.StopReason, &createdAt, &finishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.TurnRun{}, ErrNotFound
	}
	if err != nil {
		return protocol.TurnRun{}, err
	}
	run.CreatedAt = time.Unix(0, createdAt).UTC()
	if finishedAt != 0 {
		run.FinishedAt = time.Unix(0, finishedAt).UTC()
	}
	return run, nil
}

func (s *SQLiteStore) ListTraces(ctx context.Context, sessionID string, limit int) (out []protocol.TurnTrace, err error) {
	if err := s.checkOwner(ctx, sessionID); err != nil {
		return nil, err
	}
	query := `SELECT payload_json FROM traces WHERE session_id = ? ORDER BY started_at DESC`
	args := []any{sessionID}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var t protocol.TurnTrace
		if err := json.Unmarshal([]byte(raw), &t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) AppendAudit(ctx context.Context, evt protocol.AuditEvent) error {
	var details string
	if len(evt.Details) > 0 {
		b, err := json.Marshal(evt.Details)
		if err != nil {
			return err
		}
		details = string(b)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_events (id, timestamp, session_id, turn_id, category, action, outcome, risk_level, actor, target, sandbox_mode, details_json, workspace)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		evt.ID, evt.Timestamp.UTC().Format(time.RFC3339Nano), evt.SessionID, evt.TurnID,
		evt.Category, evt.Action, evt.Outcome, evt.RiskLevel, evt.Actor, evt.Target, evt.SandboxMode, details, s.workspace,
	)
	return err
}

func (s *SQLiteStore) ListAudit(ctx context.Context, sessionID string, limit int) (out []protocol.AuditEvent, err error) {
	query := `SELECT id, timestamp, session_id, turn_id, category, action, outcome, risk_level, actor, target, sandbox_mode, details_json
	          FROM audit_events WHERE (?='' OR ` + wsMatch("workspace") + `)`
	args := []any{s.workspace, s.workspace}
	if sessionID != "" {
		query += " AND session_id = ?"
		args = append(args, sessionID)
	}
	query += " ORDER BY timestamp DESC"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var evt protocol.AuditEvent
		var ts, details string
		if err := rows.Scan(&evt.ID, &ts, &evt.SessionID, &evt.TurnID, &evt.Category, &evt.Action, &evt.Outcome, &evt.RiskLevel, &evt.Actor, &evt.Target, &evt.SandboxMode, &details); err != nil {
			return nil, err
		}
		evt.Timestamp, err = time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			return nil, fmt.Errorf("parse audit %s timestamp: %w", evt.ID, err)
		}
		if details != "" {
			if err := json.Unmarshal([]byte(details), &evt.Details); err != nil {
				return nil, fmt.Errorf("decode audit %s details: %w", evt.ID, err)
			}
		}
		out = append(out, evt)
	}
	return out, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanSession(row scanner) (protocol.Session, error) {
	var sess protocol.Session
	var settingsJSON, created, updated string
	err := row.Scan(
		&sess.ID, &sess.Title, &sess.Workspace, &sess.Provider, &sess.Model,
		&sess.HeadEventID, &sess.ParentSession, &sess.AgentProfile, &sess.PermissionMode, &settingsJSON, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.Session{}, ErrNotFound
	}
	if err != nil {
		return protocol.Session{}, err
	}
	sess.Settings, err = decodeSessionSettings(settingsJSON)
	if err != nil {
		return protocol.Session{}, fmt.Errorf("parse session %s settings: %w", sess.ID, err)
	}
	sess.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return protocol.Session{}, fmt.Errorf("parse session %s created_at: %w", sess.ID, err)
	}
	sess.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return protocol.Session{}, fmt.Errorf("parse session %s updated_at: %w", sess.ID, err)
	}
	return sess, nil
}

func scanMessage(row scanner) (protocol.Message, error) {
	var msg protocol.Message
	var role, imgJSON, tcJSON, trJSON, metaJSON, created string
	err := row.Scan(
		&msg.ID, &msg.ParentID, &msg.SessionID, &role, &msg.Content, &msg.Thinking,
		&imgJSON, &tcJSON, &trJSON, &msg.Kind, &metaJSON, &created,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.Message{}, ErrNotFound
	}
	if err != nil {
		return protocol.Message{}, err
	}
	msg.Role = protocol.Role(role)
	msg.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return protocol.Message{}, fmt.Errorf("parse message %s created_at: %w", msg.ID, err)
	}
	if imgJSON != "" {
		if err := json.Unmarshal([]byte(imgJSON), &msg.Images); err != nil {
			return protocol.Message{}, fmt.Errorf("decode message %s images: %w", msg.ID, err)
		}
	}
	if tcJSON != "" {
		if err := json.Unmarshal([]byte(tcJSON), &msg.ToolCalls); err != nil {
			return protocol.Message{}, fmt.Errorf("decode message %s tool_calls: %w", msg.ID, err)
		}
	}
	if trJSON != "" {
		var tr protocol.ToolResult
		if err := json.Unmarshal([]byte(trJSON), &tr); err != nil {
			return protocol.Message{}, fmt.Errorf("decode message %s tool_result: %w", msg.ID, err)
		}
		msg.ToolRes = &tr
	}
	if metaJSON != "" {
		if err := json.Unmarshal([]byte(metaJSON), &msg.Metadata); err != nil {
			return protocol.Message{}, fmt.Errorf("decode message %s metadata: %w", msg.ID, err)
		}
	}
	return msg, nil
}

func migrateSearch(db *sql.DB) (err error) {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='messages_fts')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec(`
CREATE VIRTUAL TABLE messages_fts USING fts5(content, thinking, content='messages', tokenize='trigram');
CREATE TRIGGER messages_fts_insert AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, content, thinking) VALUES(new.rowid, new.content, new.thinking);
END;
CREATE TRIGGER messages_fts_delete AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, content, thinking) VALUES('delete', old.rowid, old.content, old.thinking);
END;
CREATE TRIGGER messages_fts_update AFTER UPDATE OF content, thinking ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, content, thinking) VALUES('delete', old.rowid, old.content, old.thinking);
	INSERT INTO messages_fts(rowid, content, thinking) VALUES(new.rowid, new.content, new.thinking);
END;
INSERT INTO messages_fts(messages_fts) VALUES('rebuild');`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func migrateBranchSearch(db *sql.DB) (err error) {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()
	var hasColumn bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('messages') WHERE name='search_text')`).Scan(&hasColumn); err != nil {
		return err
	}
	added := false
	if !hasColumn {
		if _, err := tx.Exec(`ALTER TABLE messages ADD COLUMN search_text TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
		added = true
	}
	if added {
		type pendingUpdate struct {
			rowid int64
			text  string
		}
		updates, err := func() (out []pendingUpdate, qErr error) {
			rows, err := tx.Query(`SELECT rowid, content, thinking, tool_calls_json, tool_result_json FROM messages`)
			if err != nil {
				return nil, err
			}
			defer func() {
				if closeErr := rows.Close(); closeErr != nil {
					qErr = errors.Join(qErr, closeErr)
				}
			}()
			for rows.Next() {
				var rowid int64
				var content, thinking, tcJSON, trJSON string
				if scanErr := rows.Scan(&rowid, &content, &thinking, &tcJSON, &trJSON); scanErr != nil {
					return nil, scanErr
				}
				out = append(out, pendingUpdate{rowid: rowid, text: searchTextFromJSON(content, thinking, tcJSON, trJSON)})
			}
			if rowErr := rows.Err(); rowErr != nil {
				return nil, rowErr
			}
			return out, nil
		}()
		if err != nil {
			return err
		}
		for _, update := range updates {
			if _, err := tx.Exec(`UPDATE messages SET search_text = ? WHERE rowid = ?`, update.text, update.rowid); err != nil {
				return err
			}
		}
	}
	var hasFTS bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='messages_search_fts')`).Scan(&hasFTS); err != nil {
		return err
	}
	if !hasFTS || added {
		if _, err := tx.Exec(`
CREATE VIRTUAL TABLE IF NOT EXISTS messages_search_fts USING fts5(search_text, content='messages', tokenize='trigram');
CREATE TRIGGER IF NOT EXISTS messages_search_fts_insert AFTER INSERT ON messages BEGIN
	INSERT INTO messages_search_fts(rowid, search_text) VALUES(new.rowid, new.search_text);
END;
CREATE TRIGGER IF NOT EXISTS messages_search_fts_delete AFTER DELETE ON messages BEGIN
	INSERT INTO messages_search_fts(messages_search_fts, rowid, search_text) VALUES('delete', old.rowid, old.search_text);
END;
CREATE TRIGGER IF NOT EXISTS messages_search_fts_update AFTER UPDATE OF search_text ON messages BEGIN
	INSERT INTO messages_search_fts(messages_search_fts, rowid, search_text) VALUES('delete', old.rowid, old.search_text);
	INSERT INTO messages_search_fts(rowid, search_text) VALUES(new.rowid, new.search_text);
END;
INSERT INTO messages_search_fts(messages_search_fts) VALUES('rebuild');`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func searchTextFromJSON(content, thinking, tcJSON, trJSON string) string {
	msg := protocol.Message{Content: content, Thinking: thinking}
	if tcJSON != "" {
		var calls []protocol.ToolCall
		if err := json.Unmarshal([]byte(tcJSON), &calls); err == nil {
			msg.ToolCalls = calls
		}
	}
	if trJSON != "" {
		var tr protocol.ToolResult
		if err := json.Unmarshal([]byte(trJSON), &tr); err == nil {
			msg.ToolRes = &tr
		}
	}
	return strings.ToLower(msg.SearchText())
}

// SearchMessages searches message content and thinking within the active workspace.
// Queries of 3+ runes use the SQLite FTS5 trigram index; shorter queries fall back to substring scan.
func (s *SQLiteStore) SearchMessages(ctx context.Context, q string, limit int) (out []protocol.SearchHit, err error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT m.session_id, m.id, m.content, m.thinking, m.created_at
	          FROM messages m JOIN sessions s ON m.session_id = s.id
	          WHERE (?='' OR ` + wsMatch("s.workspace") + `)`
	args := []any{s.workspace, s.workspace}
	if len([]rune(q)) >= 3 {
		query += ` AND m.rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)`
		args = append(args, `"`+strings.ReplaceAll(q, `"`, `""`)+`"`)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY m.created_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	seen := map[string]bool{}
	for rows.Next() {
		var sid, mid, content, thinking, created string
		if err := rows.Scan(&sid, &mid, &content, &thinking, &created); err != nil {
			return nil, err
		}
		if seen[sid] {
			continue
		}
		snippet, ok := matchSnippet(q, content, thinking)
		if !ok {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, fmt.Errorf("parse message creation time: %w", err)
		}
		seen[sid] = true
		out = append(out, protocol.SearchHit{
			SessionID: sid,
			MessageID: mid,
			Snippet:   snippet,
			CreatedAt: ts,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (s *SQLiteStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}
