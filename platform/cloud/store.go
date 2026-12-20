package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

var (
	// ErrNotFound is returned when a record does not exist or is not owned by the caller.
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned on unique constraint conflicts.
	ErrConflict = errors.New("conflict")
	// ErrLimit is returned when a hard count limit is reached.
	ErrLimit = errors.New("limit exceeded")
)

// Store is the MySQL metadata store shared by every control-plane replica.
type Store struct {
	db *sql.DB
}

type migration struct {
	version    int
	statements []string
}

var migrations = []migration{
	{
		version: 1,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS users (
				id VARCHAR(36) PRIMARY KEY,
				email VARCHAR(255) NOT NULL,
				name VARCHAR(120) NOT NULL DEFAULT '',
				password_hash VARCHAR(255) NOT NULL,
				created_at DATETIME(3) NOT NULL,
				updated_at DATETIME(3) NOT NULL,
				UNIQUE KEY uk_users_email (email)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS auth_tokens (
				token_hash CHAR(64) PRIMARY KEY,
				user_id VARCHAR(36) NOT NULL,
				expires_at DATETIME(3) NOT NULL,
				created_at DATETIME(3) NOT NULL,
				KEY idx_auth_tokens_user (user_id),
				KEY idx_auth_tokens_expires (expires_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS sessions (
				id VARCHAR(36) PRIMARY KEY,
				user_id VARCHAR(36) NOT NULL,
				title VARCHAR(200) NOT NULL DEFAULT '新对话',
				preview VARCHAR(500) NOT NULL DEFAULT '',
				selected_skill_ids TEXT NULL,
				selected_mcp_ids TEXT NULL,
				model VARCHAR(120) NOT NULL DEFAULT '',
				sandbox_id VARCHAR(191) NOT NULL DEFAULT '',
				sandbox_url VARCHAR(768) NOT NULL DEFAULT '',
				sandbox_token VARCHAR(255) NOT NULL DEFAULT '',
				config_hash CHAR(64) NOT NULL DEFAULT '',
				status VARCHAR(24) NOT NULL DEFAULT 'idle',
				active_turn_id VARCHAR(64) NOT NULL DEFAULT '',
				created_at DATETIME(3) NOT NULL,
				updated_at DATETIME(3) NOT NULL,
				last_message_at DATETIME(3) NULL,
				KEY idx_sessions_user_updated (user_id, updated_at),
				KEY idx_sessions_user_last (user_id, last_message_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS messages (
				id VARCHAR(96) PRIMARY KEY,
				session_id VARCHAR(36) NOT NULL,
				seq INT NOT NULL,
				role VARCHAR(16) NOT NULL,
				content LONGTEXT NULL,
				thinking LONGTEXT NULL,
				kind VARCHAR(32) NOT NULL DEFAULT '',
				data LONGTEXT NULL,
				created_at DATETIME(3) NOT NULL,
				KEY idx_messages_session_seq (session_id, seq)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS files (
				id VARCHAR(36) PRIMARY KEY,
				session_id VARCHAR(36) NOT NULL,
				user_id VARCHAR(36) NOT NULL,
				name VARCHAR(255) NOT NULL,
				kind VARCHAR(16) NOT NULL,
				content_type VARCHAR(160) NOT NULL DEFAULT 'application/octet-stream',
				size BIGINT NOT NULL,
				sha256 CHAR(64) NOT NULL,
				object_key VARCHAR(512) NOT NULL,
				status VARCHAR(24) NOT NULL DEFAULT 'uploaded',
				worker_artifact_id VARCHAR(96) NULL,
				worker_path VARCHAR(512) NOT NULL DEFAULT '',
				created_at DATETIME(3) NOT NULL,
				updated_at DATETIME(3) NOT NULL,
				KEY idx_files_session_created (session_id, created_at),
				UNIQUE KEY uk_files_session_worker (session_id, worker_artifact_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS skills (
				id VARCHAR(36) PRIMARY KEY,
				user_id VARCHAR(36) NOT NULL,
				slug VARCHAR(64) NOT NULL,
				name VARCHAR(120) NOT NULL,
				description VARCHAR(1000) NOT NULL DEFAULT '',
				enabled TINYINT(1) NOT NULL DEFAULT 1,
				version INT NOT NULL DEFAULT 1,
				file_count INT NOT NULL DEFAULT 0,
				size_bytes BIGINT NOT NULL DEFAULT 0,
				object_key VARCHAR(512) NOT NULL,
				created_at DATETIME(3) NOT NULL,
				updated_at DATETIME(3) NOT NULL,
				UNIQUE KEY uk_skills_user_slug (user_id, slug)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS mcp_servers (
				id VARCHAR(36) PRIMARY KEY,
				user_id VARCHAR(36) NOT NULL,
				slug VARCHAR(64) NOT NULL,
				name VARCHAR(120) NOT NULL,
				transport VARCHAR(16) NOT NULL DEFAULT 'http',
				url VARCHAR(1024) NOT NULL DEFAULT '',
				command VARCHAR(255) NOT NULL DEFAULT '',
				args_json TEXT NULL,
				secrets_enc TEXT NOT NULL,
				enabled TINYINT(1) NOT NULL DEFAULT 1,
				require_confirmation TINYINT(1) NOT NULL DEFAULT 0,
				timeout_sec INT NOT NULL DEFAULT 20,
				last_status VARCHAR(24) NOT NULL DEFAULT '',
				last_error VARCHAR(500) NOT NULL DEFAULT '',
				last_tool_count INT NOT NULL DEFAULT 0,
				last_tested_at DATETIME(3) NULL,
				created_at DATETIME(3) NOT NULL,
				updated_at DATETIME(3) NOT NULL,
				UNIQUE KEY uk_mcp_user_slug (user_id, slug)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		},
	},
}

// OpenStore connects to MySQL, normalizes driver options, and applies migrations
// under a MySQL advisory lock so concurrent replica starts are safe.
func OpenStore(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse MYSQL_DSN: %w", err)
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.MultiStatements = false
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 30 * time.Second
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(12)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(2 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect mysql: %w", err)
	}
	st := &Store{db: db}
	if err := st.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

// Close closes the database pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying handle for integration tests.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK('mote_cloud_schema_migration', 60)`).Scan(&got); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	if !got.Valid || got.Int64 != 1 {
		return errors.New("could not acquire migration lock")
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(releaseCtx, `SELECT RELEASE_LOCK('mote_cloud_schema_migration')`)
	}()
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INT PRIMARY KEY,
		applied_at DATETIME(3) NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	for _, m := range migrations {
		var exists int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version=?`, m.version).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		for _, stmt := range m.statements {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migration %d: %w", m.version, err)
			}
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?,?)`, m.version, time.Now().UTC()); err != nil {
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
	}
	return nil
}

func isDuplicate(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1062
	}
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "duplicate entry")
}

func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if e := tx.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) {
			if err == nil {
				err = e
			}
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- users and auth ----

// CreateUser inserts a new account; duplicate email returns ErrConflict.
func (s *Store) CreateUser(ctx context.Context, email, name, passwordHash string) (User, error) {
	now := time.Now().UTC()
	u := User{ID: newID(), Email: strings.ToLower(strings.TrimSpace(email)), Name: strings.TrimSpace(name), CreatedAt: now}
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
		u.ID, u.Email, u.Name, passwordHash, now, now)
	if isDuplicate(err) {
		return User{}, ErrConflict
	}
	return u, err
}

// UserAuth returns the user and password hash for an email.
func (s *Store) UserAuth(ctx context.Context, email string) (User, string, error) {
	var u User
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT id,email,name,password_hash,created_at FROM users WHERE email=?`, strings.ToLower(strings.TrimSpace(email))).
		Scan(&u.ID, &u.Email, &u.Name, &hash, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", ErrNotFound
	}
	return u, hash, err
}

// GetUser loads one user.
func (s *Store) GetUser(ctx context.Context, id string) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, `SELECT id,email,name,created_at FROM users WHERE id=?`, id).Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// SaveAuthToken stores a hashed opaque session token.
func (s *Store) SaveAuthToken(ctx context.Context, tokenHash, userID string, expires time.Time) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `INSERT INTO auth_tokens(token_hash,user_id,expires_at,created_at) VALUES(?,?,?,?)`, tokenHash, userID, expires, now)
	return err
}

// TokenUser resolves an unexpired token hash.
func (s *Store) TokenUser(ctx context.Context, tokenHash string, now time.Time) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, `SELECT u.id,u.email,u.name,u.created_at FROM auth_tokens t JOIN users u ON u.id=t.user_id WHERE t.token_hash=? AND t.expires_at>?`, tokenHash, now).
		Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// DeleteAuthToken revokes one token.
func (s *Store) DeleteAuthToken(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM auth_tokens WHERE token_hash=?`, tokenHash)
	return err
}

// ---- sessions ----

const sessionColumns = `id,user_id,title,preview,selected_skill_ids,selected_mcp_ids,model,sandbox_id,sandbox_url,sandbox_token,config_hash,status,active_turn_id,created_at,updated_at,last_message_at`

func scanSession(scanner interface{ Scan(...any) error }) (Session, error) {
	var s Session
	var skills, mcps sql.NullString
	var last sql.NullTime
	if err := scanner.Scan(&s.ID, &s.UserID, &s.Title, &s.Preview, &skills, &mcps, &s.Model, &s.SandboxID, &s.SandboxURL, &s.SandboxToken, &s.ConfigHash, &s.Status, &s.ActiveTurnID, &s.CreatedAt, &s.UpdatedAt, &last); err != nil {
		return Session{}, err
	}
	s.SelectedSkillIDs = decodeStringSlice(skills)
	s.SelectedMCPIDs = decodeStringSlice(mcps)
	if last.Valid {
		t := last.Time
		s.LastMessageAt = &t
	}
	return s, nil
}

func decodeStringSlice(v sql.NullString) []string {
	out := []string{}
	if v.Valid && strings.TrimSpace(v.String) != "" {
		_ = json.Unmarshal([]byte(v.String), &out)
		if out == nil {
			out = []string{}
		}
	}
	return out
}

func encodeStringSlice(v []string) string {
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// CreateSession inserts a new conversation owned by userID.
func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions(id,user_id,title,preview,selected_skill_ids,selected_mcp_ids,model,sandbox_id,sandbox_url,sandbox_token,config_hash,status,active_turn_id,created_at,updated_at,last_message_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		sess.ID, sess.UserID, sess.Title, sess.Preview, encodeStringSlice(sess.SelectedSkillIDs), encodeStringSlice(sess.SelectedMCPIDs),
		sess.Model, sess.SandboxID, sess.SandboxURL, sess.SandboxToken, sess.ConfigHash, sess.Status, sess.ActiveTurnID,
		sess.CreatedAt, sess.UpdatedAt, sess.LastMessageAt)
	return err
}

// GetSession loads a session without an ownership check (callers must verify ownership).
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	sess, err := scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return sess, err
}

// GetUserSession loads a session only when owned by userID.
func (s *Store) GetUserSession(ctx context.Context, userID, id string) (Session, error) {
	sess, err := scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id=? AND user_id=?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return sess, err
}

// ListSessions lists a user's sessions, newest first, optionally filtered by text.
func (s *Store) ListSessions(ctx context.Context, userID, query string, limit int) ([]Session, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	query = strings.TrimSpace(query)
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE user_id=?
		AND (?='' OR title LIKE ? OR preview LIKE ?)
		ORDER BY COALESCE(last_message_at, updated_at) DESC, updated_at DESC LIMIT ?`,
		userID, query, "%"+escapeLike(query)+"%", "%"+escapeLike(query)+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// UpdateSessionTitle changes a user's session title.
func (s *Store) UpdateSessionTitle(ctx context.Context, userID, id, title string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET title=?, updated_at=? WHERE id=? AND user_id=?`, title, now, id, userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateSessionSelection replaces the skill and MCP selection for a session.
func (s *Store) UpdateSessionSelection(ctx context.Context, userID, id string, skills, mcps []string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET selected_skill_ids=?, selected_mcp_ids=?, updated_at=? WHERE id=? AND user_id=?`,
		encodeStringSlice(skills), encodeStringSlice(mcps), now, id, userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateSessionSandbox stores the resolved sandbox binding and config hash.
func (s *Store) UpdateSessionSandbox(ctx context.Context, id, sandboxID, sandboxURL, sandboxToken, configHash string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET sandbox_id=?, sandbox_url=?, sandbox_token=?, config_hash=?, updated_at=? WHERE id=?`,
		sandboxID, sandboxURL, sandboxToken, configHash, now, id)
	return err
}

// UpdateSessionPreview updates the cached preview and recency after a turn sync.
func (s *Store) UpdateSessionPreview(ctx context.Context, id, preview string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET preview=?, updated_at=? WHERE id=?`, preview, now, id)
	return err
}

// UpdateSessionRunState records the active turn without touching user ordering.
func (s *Store) UpdateSessionRunState(ctx context.Context, id, status, activeTurnID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET status=?, active_turn_id=? WHERE id=?`, status, activeTurnID, id)
	return err
}

// UpdateSessionAfterPrompt records title, preview, run state, and ordering for a new turn.
func (s *Store) UpdateSessionAfterPrompt(ctx context.Context, userID, id, title, preview, activeTurnID string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET title=?, preview=?, status='running', active_turn_id=?, updated_at=?, last_message_at=? WHERE id=? AND user_id=?`,
		title, preview, activeTurnID, now, now, id, userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSessionRecords removes a session and all metadata rows in one transaction.
func (s *Store) DeleteSessionRecords(ctx context.Context, userID, id string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT user_id FROM sessions WHERE id=? FOR UPDATE`, id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != userID) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		for _, stmt := range []string{`DELETE FROM messages WHERE session_id=?`, `DELETE FROM files WHERE session_id=?`, `DELETE FROM sessions WHERE id=?`} {
			if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- messages ----

type messageData struct {
	ToolCalls  []ToolCall     `json:"tool_calls,omitempty"`
	ToolResult *ToolResult    `json:"tool_result,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// ReplaceMessages atomically replaces the canonical message mirror for a session.
func (s *Store) ReplaceMessages(ctx context.Context, sessionID string, msgs []StoredMessage) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id=?`, sessionID); err != nil {
			return err
		}
		if len(msgs) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages(id,session_id,seq,role,content,thinking,kind,data,created_at) VALUES(?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i, m := range msgs {
			if m.ID == "" {
				m.ID = newID()
			}
			created := m.CreatedAt
			if created.IsZero() {
				created = time.Now().UTC()
			}
			data, _ := json.Marshal(messageData{ToolCalls: m.ToolCalls, ToolResult: m.ToolResult, Metadata: m.Metadata})
			if _, err := stmt.ExecContext(ctx, m.ID, sessionID, i, m.Role, m.Content, m.Thinking, m.Kind, string(data), created.UTC()); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListMessages returns the canonical message mirror ordered by sequence.
func (s *Store) ListMessages(ctx context.Context, sessionID string) ([]StoredMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,role,content,thinking,kind,data,created_at FROM messages WHERE session_id=? ORDER BY seq,id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StoredMessage{}
	for rows.Next() {
		var m StoredMessage
		var content, thinking, data sql.NullString
		if err := rows.Scan(&m.ID, &m.Role, &content, &thinking, &m.Kind, &data, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.Content, m.Thinking = content.String, thinking.String
		if data.Valid && data.String != "" {
			var d messageData
			if json.Unmarshal([]byte(data.String), &d) == nil {
				m.ToolCalls, m.ToolResult, m.Metadata = d.ToolCalls, d.ToolResult, d.Metadata
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---- files ----

const fileColumns = `id,session_id,user_id,name,kind,content_type,size,sha256,object_key,status,worker_artifact_id,worker_path,created_at,updated_at`

func scanFile(scanner interface{ Scan(...any) error }) (FileRecord, error) {
	var f FileRecord
	var workerID sql.NullString
	if err := scanner.Scan(&f.ID, &f.SessionID, &f.UserID, &f.Name, &f.Kind, &f.ContentType, &f.Size, &f.SHA256, &f.ObjectKey, &f.Status, &workerID, &f.WorkerPath, &f.CreatedAt, &f.UpdatedAt); err != nil {
		return FileRecord{}, err
	}
	f.WorkerArtifactID = workerID.String
	return f, nil
}

// CreateFile inserts a file record.
func (s *Store) CreateFile(ctx context.Context, f FileRecord) error {
	var workerID any
	if f.WorkerArtifactID != "" {
		workerID = f.WorkerArtifactID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO files(id,session_id,user_id,name,kind,content_type,size,sha256,object_key,status,worker_artifact_id,worker_path,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, f.ID, f.SessionID, f.UserID, f.Name, f.Kind, f.ContentType, f.Size, f.SHA256, f.ObjectKey, f.Status, workerID, f.WorkerPath, f.CreatedAt, f.UpdatedAt)
	if isDuplicate(err) {
		return ErrConflict
	}
	return err
}

// GetFile loads one file by ID.
func (s *Store) GetFile(ctx context.Context, id string) (FileRecord, error) {
	f, err := scanFile(s.db.QueryRowContext(ctx, `SELECT `+fileColumns+` FROM files WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return FileRecord{}, ErrNotFound
	}
	return f, err
}

// ListFilesBySession lists a session's files in creation order.
func (s *Store) ListFilesBySession(ctx context.Context, sessionID string) ([]FileRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+fileColumns+` FROM files WHERE session_id=? ORDER BY created_at, id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FileRecord{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CountFilesBySession counts files in a session.
func (s *Store) CountFilesBySession(ctx context.Context, sessionID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE session_id=?`, sessionID).Scan(&n)
	return n, err
}

// FindFileByWorkerArtifact locates a file by its worker artifact id.
func (s *Store) FindFileByWorkerArtifact(ctx context.Context, sessionID, workerID string) (FileRecord, error) {
	f, err := scanFile(s.db.QueryRowContext(ctx, `SELECT `+fileColumns+` FROM files WHERE session_id=? AND worker_artifact_id=?`, sessionID, workerID))
	if errors.Is(err, sql.ErrNoRows) {
		return FileRecord{}, ErrNotFound
	}
	return f, err
}

// MarkFileAttached records that an input upload was copied into the worker workspace.
func (s *Store) MarkFileAttached(ctx context.Context, id, workerArtifactID, workerPath string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE files SET worker_artifact_id=?, worker_path=?, status='attached', updated_at=? WHERE id=? AND status='uploaded'`,
		workerArtifactID, workerPath, now, id)
	return err
}

// DeleteFileRecord removes a file metadata row.
func (s *Store) DeleteFileRecord(ctx context.Context, sessionID, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM files WHERE id=? AND session_id=?`, id, sessionID)
	return err
}

// ---- skills ----

const skillColumns = `id,user_id,slug,name,description,enabled,version,file_count,size_bytes,object_key,created_at,updated_at`

func scanSkill(scanner interface{ Scan(...any) error }) (Skill, error) {
	var sk Skill
	if err := scanner.Scan(&sk.ID, &sk.UserID, &sk.Slug, &sk.Name, &sk.Description, &sk.Enabled, &sk.Version, &sk.FileCount, &sk.SizeBytes, &sk.ObjectKey, &sk.CreatedAt, &sk.UpdatedAt); err != nil {
		return Skill{}, err
	}
	return sk, nil
}

// UpsertSkill inserts a skill or replaces an existing skill with the same user/slug.
func (s *Store) UpsertSkill(ctx context.Context, candidate Skill) (Skill, error) {
	var result Skill
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		var existing Skill
		var enabled bool
		err := tx.QueryRowContext(ctx, `SELECT `+skillColumns+` FROM skills WHERE user_id=? AND slug=? FOR UPDATE`, candidate.UserID, candidate.Slug).
			Scan(&existing.ID, &existing.UserID, &existing.Slug, &existing.Name, &existing.Description, &enabled, &existing.Version, &existing.FileCount, &existing.SizeBytes, &existing.ObjectKey, &existing.CreatedAt, &existing.UpdatedAt)
		switch {
		case err == nil:
			existing.Name = candidate.Name
			existing.Description = candidate.Description
			existing.Enabled = candidate.Enabled
			existing.Version++
			existing.FileCount = candidate.FileCount
			existing.SizeBytes = candidate.SizeBytes
			if candidate.ObjectKey != "" {
				existing.ObjectKey = candidate.ObjectKey
			}
			existing.UpdatedAt = now
			if _, err := tx.ExecContext(ctx, `UPDATE skills SET name=?,description=?,enabled=?,version=?,file_count=?,size_bytes=?,object_key=?,updated_at=? WHERE id=? AND user_id=?`,
				existing.Name, existing.Description, existing.Enabled, existing.Version, existing.FileCount, existing.SizeBytes, existing.ObjectKey, existing.UpdatedAt, existing.ID, existing.UserID); err != nil {
				return err
			}
			result = existing
			return nil
		case errors.Is(err, sql.ErrNoRows):
			candidate.ID = newID()
			if candidate.ObjectKey == "" {
				return errors.New("skill object key is required")
			}
			candidate.Version = 1
			candidate.CreatedAt, candidate.UpdatedAt = now, now
			_, err := tx.ExecContext(ctx, `INSERT INTO skills(id,user_id,slug,name,description,enabled,version,file_count,size_bytes,object_key,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
				candidate.ID, candidate.UserID, candidate.Slug, candidate.Name, candidate.Description, candidate.Enabled, candidate.Version, candidate.FileCount, candidate.SizeBytes, candidate.ObjectKey, candidate.CreatedAt, candidate.UpdatedAt)
			if isDuplicate(err) {
				return ErrConflict
			}
			result = candidate
			return err
		default:
			return err
		}
	})
	return result, err
}

// UpdateSkillObjectKey points a skill at a newly uploaded object after an update.
func (s *Store) UpdateSkillObjectKey(ctx context.Context, id, userID, key string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE skills SET object_key=? WHERE id=? AND user_id=?`, key, id, userID)
	return err
}

// ListSkills lists all personal skills for a user.
func (s *Store) ListSkills(ctx context.Context, userID string) ([]Skill, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+skillColumns+` FROM skills WHERE user_id=? ORDER BY updated_at DESC, slug`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Skill{}
	for rows.Next() {
		sk, err := scanSkill(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sk)
	}
	return out, rows.Err()
}

// GetSkill loads one personal skill by id.
func (s *Store) GetSkill(ctx context.Context, userID, id string) (Skill, error) {
	sk, err := scanSkill(s.db.QueryRowContext(ctx, `SELECT `+skillColumns+` FROM skills WHERE user_id=? AND id=?`, userID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Skill{}, ErrNotFound
	}
	return sk, err
}

// GetSkillsByIDs loads selected skills in the order of ids; missing ids are skipped.
func (s *Store) GetSkillsByIDs(ctx context.Context, userID string, ids []string) ([]Skill, error) {
	if len(ids) == 0 {
		return []Skill{}, nil
	}
	all, err := s.ListSkills(ctx, userID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Skill, len(all))
	for _, sk := range all {
		byID[sk.ID] = sk
	}
	out := make([]Skill, 0, len(ids))
	for _, id := range ids {
		if sk, ok := byID[id]; ok {
			out = append(out, sk)
		}
	}
	return out, nil
}

// SetSkillEnabled toggles a skill.
func (s *Store) SetSkillEnabled(ctx context.Context, userID, id string, enabled bool, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE skills SET enabled=?, updated_at=? WHERE user_id=? AND id=?`, enabled, now, userID, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSkill removes a skill row and returns it so its object can be deleted.
func (s *Store) DeleteSkill(ctx context.Context, userID, id string) (Skill, error) {
	var sk Skill
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		sk, err = scanSkill(tx.QueryRowContext(ctx, `SELECT `+skillColumns+` FROM skills WHERE user_id=? AND id=? FOR UPDATE`, userID, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM skills WHERE user_id=? AND id=?`, userID, id)
		return err
	})
	return sk, err
}

// ---- MCP servers ----

const mcpColumns = `id,user_id,slug,name,transport,url,command,args_json,secrets_enc,enabled,require_confirmation,timeout_sec,last_status,last_error,last_tool_count,last_tested_at,created_at,updated_at`

func scanMCP(scanner interface{ Scan(...any) error }) (MCPServer, error) {
	var m MCPServer
	var argsJSON, secretsEnc sql.NullString
	var tested sql.NullTime
	if err := scanner.Scan(&m.ID, &m.UserID, &m.Slug, &m.Name, &m.Transport, &m.URL, &m.Command, &argsJSON, &secretsEnc, &m.Enabled, &m.RequireConfirmation, &m.TimeoutSec, &m.LastStatus, &m.LastError, &m.LastToolCount, &tested, &m.CreatedAt, &m.UpdatedAt); err != nil {
		return MCPServer{}, err
	}
	if argsJSON.Valid && argsJSON.String != "" {
		_ = json.Unmarshal([]byte(argsJSON.String), &m.Args)
	}
	if m.Args == nil {
		m.Args = []string{}
	}
	m.Secrets = MCPSecret{}
	if secretsEnc.Valid && secretsEnc.String != "" {
		m.Secrets.encrypted = secretsEnc.String
	}
	if tested.Valid {
		t := tested.Time
		m.LastTestedAt = &t
	}
	return m, nil
}

// CreateMCP inserts a personal MCP server. Secrets must already be encrypted.
func (s *Store) CreateMCP(ctx context.Context, m MCPServer) error {
	args, _ := json.Marshal(m.Args)
	_, err := s.db.ExecContext(ctx, `INSERT INTO mcp_servers(id,user_id,slug,name,transport,url,command,args_json,secrets_enc,enabled,require_confirmation,timeout_sec,last_status,last_error,last_tool_count,last_tested_at,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.UserID, m.Slug, m.Name, m.Transport, m.URL, m.Command, string(args), m.Secrets.encrypted, m.Enabled, m.RequireConfirmation, m.TimeoutSec, m.LastStatus, m.LastError, m.LastToolCount, m.LastTestedAt, m.CreatedAt, m.UpdatedAt)
	if isDuplicate(err) {
		return ErrConflict
	}
	return err
}

// GetMCP loads one MCP server by id for a user.
func (s *Store) GetMCP(ctx context.Context, userID, id string) (MCPServer, error) {
	m, err := scanMCP(s.db.QueryRowContext(ctx, `SELECT `+mcpColumns+` FROM mcp_servers WHERE user_id=? AND id=?`, userID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return MCPServer{}, ErrNotFound
	}
	return m, err
}

// ListMCP lists a user's MCP servers.
func (s *Store) ListMCP(ctx context.Context, userID string) ([]MCPServer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mcpColumns+` FROM mcp_servers WHERE user_id=? ORDER BY created_at, slug`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MCPServer{}
	for rows.Next() {
		m, err := scanMCP(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetMCPByIDs loads selected MCP servers in the order of ids.
func (s *Store) GetMCPByIDs(ctx context.Context, userID string, ids []string) ([]MCPServer, error) {
	if len(ids) == 0 {
		return []MCPServer{}, nil
	}
	all, err := s.ListMCP(ctx, userID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]MCPServer, len(all))
	for _, m := range all {
		byID[m.ID] = m
	}
	out := make([]MCPServer, 0, len(ids))
	for _, id := range ids {
		if m, ok := byID[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// UpdateMCP replaces the editable configuration of an MCP server.
func (s *Store) UpdateMCP(ctx context.Context, m MCPServer) error {
	args, _ := json.Marshal(m.Args)
	res, err := s.db.ExecContext(ctx, `UPDATE mcp_servers SET slug=?,name=?,transport=?,url=?,command=?,args_json=?,secrets_enc=?,enabled=?,require_confirmation=?,timeout_sec=?,last_status=?,last_error=?,last_tool_count=?,last_tested_at=?,updated_at=? WHERE user_id=? AND id=?`,
		m.Slug, m.Name, m.Transport, m.URL, m.Command, string(args), m.Secrets.encrypted, m.Enabled, m.RequireConfirmation, m.TimeoutSec, m.LastStatus, m.LastError, m.LastToolCount, m.LastTestedAt, m.UpdatedAt, m.UserID, m.ID)
	if isDuplicate(err) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		// RowsAffected can be 0 when the values are identical; check existence.
		if _, getErr := s.GetMCP(ctx, m.UserID, m.ID); getErr != nil {
			return getErr
		}
	}
	return nil
}

// SetMCPTestResult records the latest connectivity probe result.
func (s *Store) SetMCPTestResult(ctx context.Context, userID, id, status, errMsg string, toolCount int, testedAt time.Time) error {
	if len(errMsg) > 480 {
		errMsg = errMsg[:480]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE mcp_servers SET last_status=?,last_error=?,last_tool_count=?,last_tested_at=? WHERE user_id=? AND id=?`,
		status, errMsg, toolCount, testedAt, userID, id)
	return err
}

// DeleteMCP removes an MCP server.
func (s *Store) DeleteMCP(ctx context.Context, userID, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM mcp_servers WHERE user_id=? AND id=?`, userID, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// UserUsage computes personal usage counters.
func (s *Store) UserUsage(ctx context.Context, userID string) (UserUsage, error) {
	var u UserUsage
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id=?`, userID).Scan(&u.Sessions); err != nil {
		return u, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size),0) FROM files WHERE user_id=?`, userID).Scan(&u.Files, &u.StorageBytes); err != nil {
		return u, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM skills WHERE user_id=?`, userID).Scan(&u.Skills); err != nil {
		return u, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_servers WHERE user_id=?`, userID).Scan(&u.MCPServers); err != nil {
		return u, err
	}
	return u, nil
}
