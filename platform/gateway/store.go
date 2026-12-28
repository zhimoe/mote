package gateway

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrQuota    = errors.New("quota exceeded")
)

const gatewaySchema = `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL UNIQUE COLLATE NOCASE,
	name TEXT NOT NULL DEFAULT '',
	password_hash TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tenants (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS memberships (
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
	role TEXT NOT NULL,
	PRIMARY KEY (user_id, tenant_id)
);
CREATE TABLE IF NOT EXISTS auth_tokens (
	token_hash TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS workspaces (
	id TEXT PRIMARY KEY,
	tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	worker_url TEXT NOT NULL,
	worker_token TEXT NOT NULL,
	container_id TEXT NOT NULL DEFAULT '',
	volume TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'ready',
	quotas_json TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	id TEXT NOT NULL,
	user_id TEXT NOT NULL REFERENCES users(id),
	title TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (workspace_id, id)
);
CREATE TABLE IF NOT EXISTS session_reservations (
 workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
 id TEXT NOT NULL, nonce TEXT NOT NULL, expires_at INTEGER NOT NULL, PRIMARY KEY(workspace_id,id)
);
CREATE TABLE IF NOT EXISTS prompt_keys(
 workspace_id TEXT NOT NULL,session_id TEXT NOT NULL,key_hash TEXT NOT NULL,digest TEXT NOT NULL,
 PRIMARY KEY(workspace_id,session_id,key_hash),
 FOREIGN KEY(workspace_id,session_id) REFERENCES sessions(workspace_id,id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS session_cleanup (
 workspace_id TEXT NOT NULL,id TEXT NOT NULL,PRIMARY KEY(workspace_id,id),
 FOREIGN KEY(workspace_id,id) REFERENCES sessions(workspace_id,id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS files (
	id TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	session_id TEXT NOT NULL,
	user_id TEXT NOT NULL,
	name TEXT NOT NULL,
	kind TEXT NOT NULL,
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	path TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'complete',
	object_key TEXT NOT NULL DEFAULT '',
	worker_artifact_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_gateway_files_session ON files(workspace_id, session_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_gateway_files_worker_artifact ON files(workspace_id, session_id, worker_artifact_id) WHERE worker_artifact_id <> '';
CREATE TABLE IF NOT EXISTS interactions (
	workspace_id TEXT NOT NULL,
	id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	user_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (workspace_id, id)
);
CREATE TABLE IF NOT EXISTS prompt_usage (
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	day TEXT NOT NULL,
	count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (workspace_id, day)
);
`

// Store is the gateway metadata database.
type Store struct {
	db *sql.DB
}

// OpenStore opens or creates the gateway SQLite database.
func OpenStore(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	dsn := path + sep + "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if _, err := db.Exec(gatewaySchema); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate gateway schema: %w", err), db.Close())
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func fromNanos(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

func toNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixNano()
}

func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) (err error) {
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

// CreateAccount creates a user, personal tenant, owner membership, and token in one transaction.
func (s *Store) CreateAccount(ctx context.Context, email, name, passwordHash, tenantName string) (User, Tenant, Role, error) {
	now := time.Now().UTC()
	user := User{ID: newID(), Email: strings.ToLower(strings.TrimSpace(email)), Name: strings.TrimSpace(name), CreatedAt: now}
	tenant := Tenant{ID: newID(), Name: strings.TrimSpace(tenantName), CreatedAt: now}
	if tenant.Name == "" {
		tenant.Name = cmpOr(user.Name, user.Email)
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash,created_at) VALUES(?,?,?,?,?)`,
			user.ID, user.Email, user.Name, passwordHash, toNanos(now)); err != nil {
			if isUniqueViolation(err) {
				return ErrConflict
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tenants(id,name,created_at) VALUES(?,?,?)`, tenant.ID, tenant.Name, toNanos(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO memberships(user_id,tenant_id,role) VALUES(?,?,?)`, user.ID, tenant.ID, string(RoleOwner)); err != nil {
			return err
		}
		return nil
	})
	return user, tenant, RoleOwner, err
}

// CreateMember creates a new user account directly inside a tenant with role.
func (s *Store) CreateMember(ctx context.Context, tenantID, email, name, passwordHash string, role Role) (User, error) {
	now := time.Now().UTC()
	user := User{ID: newID(), Email: strings.ToLower(strings.TrimSpace(email)), Name: strings.TrimSpace(name), CreatedAt: now}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM tenants WHERE id=?`, tenantID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash,created_at) VALUES(?,?,?,?,?)`,
			user.ID, user.Email, user.Name, passwordHash, toNanos(now)); err != nil {
			if isUniqueViolation(err) {
				return ErrConflict
			}
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO memberships(user_id,tenant_id,role) VALUES(?,?,?)`, user.ID, tenantID, string(role))
		return err
	})
	return user, err
}

func isUniqueViolation(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "UNIQUE constraint failed"))
}

// UserAuth returns the user and password hash by email.
func (s *Store) UserAuth(ctx context.Context, email string) (User, string, error) {
	var u User
	var hash string
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT id,email,name,password_hash,created_at FROM users WHERE email=?`, strings.ToLower(strings.TrimSpace(email))).
		Scan(&u.ID, &u.Email, &u.Name, &hash, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", ErrNotFound
	}
	if err != nil {
		return User{}, "", err
	}
	u.CreatedAt = fromNanos(created)
	return u, hash, nil
}

// ListMemberships returns all tenant memberships for a user.
func (s *Store) ListMemberships(ctx context.Context, userID string) ([]Membership, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.user_id,m.tenant_id,m.role,u.email,u.name,t.name
		FROM memberships m JOIN users u ON u.id=m.user_id JOIN tenants t ON t.id=m.tenant_id
		WHERE m.user_id=? ORDER BY t.created_at,m.tenant_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		var m Membership
		var role string
		if err := rows.Scan(&m.UserID, &m.TenantID, &role, &m.Email, &m.Name, &m.TenantName); err != nil {
			return nil, err
		}
		m.Role = Role(role)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListMembers returns all members of a tenant.
func (s *Store) ListMembers(ctx context.Context, tenantID string) ([]Membership, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.user_id,m.tenant_id,m.role,u.email,u.name
		FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=? ORDER BY m.role DESC,u.email`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		var m Membership
		var role string
		if err := rows.Scan(&m.UserID, &m.TenantID, &role, &m.Email, &m.Name); err != nil {
			return nil, err
		}
		m.Role = Role(role)
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetMembership returns one user's role in a tenant.
func (s *Store) GetMembership(ctx context.Context, userID, tenantID string) (Role, error) {
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT role FROM memberships WHERE user_id=? AND tenant_id=?`, userID, tenantID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return Role(role), nil
}

// SaveAuthToken stores a hashed session token.
func (s *Store) SaveAuthToken(ctx context.Context, tokenHash, userID string, expiresAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO auth_tokens(token_hash,user_id,expires_at,created_at) VALUES(?,?,?,?)`,
		tokenHash, userID, toNanos(expiresAt), toNanos(time.Now()))
	return err
}

// TokenUser resolves an unexpired token to its user.
func (s *Store) TokenUser(ctx context.Context, tokenHash string, now time.Time) (User, error) {
	var u User
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT u.id,u.email,u.name,u.created_at
		FROM auth_tokens t JOIN users u ON u.id=t.user_id
		WHERE t.token_hash=? AND t.expires_at>?`, tokenHash, toNanos(now)).
		Scan(&u.ID, &u.Email, &u.Name, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.CreatedAt = fromNanos(created)
	return u, nil
}

// DeleteAuthToken revokes a session token.
func (s *Store) DeleteAuthToken(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM auth_tokens WHERE token_hash=?`, tokenHash)
	return err
}

// CreateWorkspace persists a provisioned workspace.
func (s *Store) CreateWorkspace(ctx context.Context, w Workspace) error {
	quotas, err := json.Marshal(w.Quotas)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO workspaces(id,tenant_id,name,worker_url,worker_token,container_id,volume,status,quotas_json,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		w.ID, w.TenantID, w.Name, w.WorkerURL, w.WorkerToken, w.ContainerID, w.Volume, w.Status, string(quotas), toNanos(w.CreatedAt), toNanos(w.UpdatedAt))
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func scanWorkspace(scanner interface{ Scan(...any) error }) (Workspace, error) {
	var w Workspace
	var quotas string
	var created, updated int64
	if err := scanner.Scan(&w.ID, &w.TenantID, &w.Name, &w.WorkerURL, &w.WorkerToken, &w.ContainerID, &w.Volume, &w.Status, &quotas, &created, &updated); err != nil {
		return Workspace{}, err
	}
	if err := json.Unmarshal([]byte(quotas), &w.Quotas); err != nil {
		return Workspace{}, err
	}
	w.CreatedAt, w.UpdatedAt = fromNanos(created), fromNanos(updated)
	return w, nil
}

// GetWorkspace loads a workspace by id.
func (s *Store) GetWorkspace(ctx context.Context, id string) (Workspace, error) {
	w, err := scanWorkspace(s.db.QueryRowContext(ctx, `SELECT id,tenant_id,name,worker_url,worker_token,container_id,volume,status,quotas_json,created_at,updated_at FROM workspaces WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, ErrNotFound
	}
	return w, err
}

// ListWorkspaces lists workspaces in a tenant.
func (s *Store) ListWorkspaces(ctx context.Context, tenantID string) ([]Workspace, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,tenant_id,name,worker_url,worker_token,container_id,volume,status,quotas_json,created_at,updated_at FROM workspaces WHERE tenant_id=? ORDER BY created_at`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		w, err := scanWorkspace(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// SetWorkspaceCleanup transitions a workspace to cleanup_pending and clears worker container/volume refs once destroyed.
func (s *Store) SetWorkspaceCleanup(ctx context.Context, id string, clearWorker bool) error {
	if clearWorker {
		_, err := s.db.ExecContext(ctx, `UPDATE workspaces SET status='cleanup_pending', container_id='', volume='', updated_at=? WHERE id=?`, toNanos(time.Now()), id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE workspaces SET status='cleanup_pending', updated_at=? WHERE id=?`, toNanos(time.Now()), id)
	return err
}

// DeleteWorkspace removes a workspace and its cascade rows.
func (s *Store) DeleteWorkspace(ctx context.Context, id string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM interactions WHERE workspace_id=?`, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM workspaces WHERE id=?`, id)
		if err != nil {
			return err
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// reserveSession keeps in-flight creates out of the visible session list.
func (s *Store) reserveSession(ctx context.Context, wid, id, nonce string, maxSessions int) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		if _, err := tx.ExecContext(ctx, "DELETE FROM session_reservations WHERE expires_at<=?", toNanos(now)); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE workspace_id=? AND id=?)", wid, id).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO session_reservations VALUES(?,?,?,?)", wid, id, nonce, toNanos(now.Add(5*time.Minute))); err != nil {
			if isUniqueViolation(err) {
				return ErrConflict
			}
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sessions WHERE workspace_id=?)+(SELECT count(*) FROM session_reservations WHERE workspace_id=?)`, wid, wid).Scan(&n); err != nil {
			return err
		}
		if maxSessions > 0 && n > maxSessions {
			return ErrQuota
		}
		return nil
	})
}

func (s *Store) releaseReservation(ctx context.Context, wid, id, nonce string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM session_reservations WHERE workspace_id=? AND id=? AND nonce=?", wid, id, nonce)
	return err
}

func (s *Store) finishSession(ctx context.Context, rec SessionRecord, id, nonce string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM session_reservations WHERE workspace_id=? AND id=? AND nonce=?", rec.WorkspaceID, id, nonce)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sessions(workspace_id,id,user_id,title,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
			rec.WorkspaceID, rec.ID, rec.UserID, rec.Title, toNanos(rec.CreatedAt), toNanos(rec.UpdatedAt))
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return err
	})
}

// GetSession loads one owned session record.
func (s *Store) GetSession(ctx context.Context, workspaceID, id string) (SessionRecord, error) {
	var rec SessionRecord
	var created, updated int64
	err := s.db.QueryRowContext(ctx, `SELECT id,workspace_id,user_id,title,created_at,updated_at FROM sessions WHERE workspace_id=? AND id=?`, workspaceID, id).
		Scan(&rec.ID, &rec.WorkspaceID, &rec.UserID, &rec.Title, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionRecord{}, ErrNotFound
	}
	if err != nil {
		return SessionRecord{}, err
	}
	rec.CreatedAt, rec.UpdatedAt = fromNanos(created), fromNanos(updated)
	return rec, nil
}

// ListSessions lists sessions owned by user in a workspace.
func (s *Store) ListSessions(ctx context.Context, workspaceID, userID string) ([]SessionRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,workspace_id,user_id,title,created_at,updated_at FROM sessions WHERE workspace_id=? AND user_id=? ORDER BY updated_at DESC,id`, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionRecord{}
	for rows.Next() {
		var rec SessionRecord
		var created, updated int64
		if err := rows.Scan(&rec.ID, &rec.WorkspaceID, &rec.UserID, &rec.Title, &created, &updated); err != nil {
			return nil, err
		}
		rec.CreatedAt, rec.UpdatedAt = fromNanos(created), fromNanos(updated)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// UpdateSessionTitle updates the cached title and timestamp.
func (s *Store) UpdateSessionTitle(ctx context.Context, workspaceID, id, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET title=?, updated_at=? WHERE workspace_id=? AND id=?`, title, toNanos(time.Now()), workspaceID, id)
	return err
}

func (s *Store) markCleanup(ctx context.Context, wid, id string) error {
	_, err := s.db.ExecContext(ctx, "INSERT OR IGNORE INTO session_cleanup VALUES(?,?)", wid, id)
	return err
}

func (s *Store) cleanupPending(ctx context.Context, wid, id string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM session_cleanup WHERE workspace_id=? AND id=?)", wid, id).Scan(&pending)
	return pending, err
}

// Keep all cleanup references until the worker and object store have acknowledged deletion.
func (s *Store) DeleteSession(ctx context.Context, wid, sid string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{"DELETE FROM interactions WHERE workspace_id=? AND session_id=?", "DELETE FROM files WHERE workspace_id=? AND session_id=?", "DELETE FROM sessions WHERE workspace_id=? AND id=?"} {
			if _, err := tx.ExecContext(ctx, stmt, wid, sid); err != nil {
				return err
			}
		}
		return nil
	})
}

// CountSessions returns how many gateway session records exist in a workspace.
func (s *Store) CountSessions(ctx context.Context, workspaceID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE workspace_id=?`, workspaceID).Scan(&n)
	return n, err
}

// reserveFile uses the immediate transaction to serialize quota checks across sessions.
func (s *Store) reserveFile(ctx context.Context, f FileRecord, limit int64, expired time.Time) error {
	if f.Size < 0 || (f.Status != FilePending && f.Status != FileUploading && f.Status != FileComplete) {
		return errors.New("invalid initial file state")
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM files WHERE workspace_id=? AND status='pending' AND created_at<?", f.WorkspaceID, toNanos(expired)); err != nil {
			return err
		}
		var used int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(size),0) FROM files WHERE workspace_id=? AND status<>'deleted'", f.WorkspaceID).Scan(&used); err != nil {
			return err
		}
		if f.Size > limit-used {
			return ErrQuota
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO files(id,workspace_id,session_id,user_id,name,kind,size,sha256,path,status,object_key,worker_artifact_id,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			f.ID, f.WorkspaceID, f.SessionID, f.UserID, f.Name, f.Kind, f.Size, f.SHA256, f.Path, f.Status, f.ObjectKey, f.WorkerArtifactID, toNanos(f.CreatedAt))
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return err
	})
}

func scanFile(scanner interface{ Scan(...any) error }) (FileRecord, error) {
	var f FileRecord
	var created int64
	if err := scanner.Scan(&f.ID, &f.WorkspaceID, &f.SessionID, &f.UserID, &f.Name, &f.Kind, &f.Size, &f.SHA256, &f.Path, &f.Status, &f.ObjectKey, &f.WorkerArtifactID, &created); err != nil {
		return FileRecord{}, err
	}
	f.CreatedAt = fromNanos(created)
	return f, nil
}

const fileColumns = `id,workspace_id,session_id,user_id,name,kind,size,sha256,path,status,object_key,worker_artifact_id,created_at`

// GetFile loads a gateway file by id.
func (s *Store) GetFile(ctx context.Context, id string) (FileRecord, error) {
	f, err := scanFile(s.db.QueryRowContext(ctx, `SELECT `+fileColumns+` FROM files WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return FileRecord{}, ErrNotFound
	}
	return f, err
}

// GetFileByWorkerArtifact finds a mirrored file by its worker artifact id.
func (s *Store) GetFileByWorkerArtifact(ctx context.Context, workspaceID, sessionID, workerID string) (FileRecord, error) {
	f, err := scanFile(s.db.QueryRowContext(ctx, `SELECT `+fileColumns+` FROM files WHERE workspace_id=? AND session_id=? AND worker_artifact_id=?`, workspaceID, sessionID, workerID))
	if errors.Is(err, sql.ErrNoRows) {
		return FileRecord{}, ErrNotFound
	}
	return f, err
}

// ListFilesBySession lists gateway files for a session.
func (s *Store) ListFilesBySession(ctx context.Context, workspaceID, sessionID string) ([]FileRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+fileColumns+` FROM files WHERE workspace_id=? AND session_id=? ORDER BY created_at,id`, workspaceID, sessionID)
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

// ListFilesByWorkspace lists all files for workspace teardown.
func (s *Store) ListFilesByWorkspace(ctx context.Context, workspaceID string) ([]FileRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+fileColumns+` FROM files WHERE workspace_id=?`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRecord
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SumFileBytes returns total recorded stored/pending bytes for a workspace.
func (s *Store) SumFileBytes(ctx context.Context, workspaceID string) (int64, error) {
	var total sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT sum(size) FROM files WHERE workspace_id=? AND status<>'deleted'`, workspaceID).Scan(&total)
	return total.Int64, err
}

// MarkFileStored records a direct upload that reached object storage.
func (s *Store) MarkFileStored(ctx context.Context, id, key string, size int64, sha string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE files SET object_key=?,status='stored' WHERE id=? AND status='pending' AND size=? AND sha256=?`, key, id, size, sha)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return ErrConflict
	}
	return nil
}

// CompleteFile links a stored object to the worker upload artifact.
func (s *Store) CompleteFile(ctx context.Context, id, workerArtifactID, workerPath string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE files SET worker_artifact_id=?,path=?,status='complete' WHERE id=? AND status IN ('stored','uploading')`, workerArtifactID, workerPath, id)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) cancelPending(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM files WHERE id=? AND status='pending'", id)
	return err
}

func (s *Store) DeleteFile(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM files WHERE id=?`, id)
	return err
}

// UpsertInteraction records a pending approval/ask owner.
func (s *Store) UpsertInteraction(ctx context.Context, in Interaction) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO interactions(workspace_id,id,session_id,user_id,kind,created_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(workspace_id,id) DO UPDATE SET session_id=excluded.session_id,user_id=excluded.user_id,kind=excluded.kind`,
		in.WorkspaceID, in.ID, in.SessionID, in.UserID, in.Kind, toNanos(in.CreatedAt))
	return err
}

// GetInteraction loads a pending interaction by workspace and id.
func (s *Store) GetInteraction(ctx context.Context, workspaceID, id string) (Interaction, error) {
	var in Interaction
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT id,workspace_id,session_id,user_id,kind,created_at FROM interactions WHERE workspace_id=? AND id=?`, workspaceID, id).
		Scan(&in.ID, &in.WorkspaceID, &in.SessionID, &in.UserID, &in.Kind, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Interaction{}, ErrNotFound
	}
	if err != nil {
		return Interaction{}, err
	}
	in.CreatedAt = fromNanos(created)
	return in, nil
}

// DeleteInteraction removes one pending interaction.
func (s *Store) DeleteInteraction(ctx context.Context, workspaceID, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM interactions WHERE workspace_id=? AND id=?`, workspaceID, id)
	return err
}

// A replay is free even after the UTC day changes. The worker still resolves the original turn.
type promptCharge struct{ workspace, session, day, key, digest string }

func (s *Store) reservePrompt(ctx context.Context, c promptCharge, max int) (bool, error) {
	charged := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if c.key != "" {
			var prev string
			err := tx.QueryRowContext(ctx, "SELECT digest FROM prompt_keys WHERE workspace_id=? AND session_id=? AND key_hash=?", c.workspace, c.session, c.key).Scan(&prev)
			if err == nil {
				if prev != c.digest {
					return ErrConflict
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO prompt_keys VALUES(?,?,?,?)", c.workspace, c.session, c.key, c.digest); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO prompt_usage(workspace_id,day,count) VALUES(?,?,1)
 ON CONFLICT(workspace_id,day) DO UPDATE SET count=count+1 WHERE count<? OR ?<=0`, c.workspace, c.day, max, max)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrQuota
		}
		charged = true
		return nil
	})
	return charged, err
}

func (s *Store) refundPrompt(ctx context.Context, c promptCharge) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if c.key != "" {
			if _, err := tx.ExecContext(ctx, "DELETE FROM prompt_keys WHERE workspace_id=? AND session_id=? AND key_hash=?", c.workspace, c.session, c.key); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "UPDATE prompt_usage SET count=count-1 WHERE workspace_id=? AND day=? AND count>0", c.workspace, c.day)
		return err
	})
}

// GetDailyPrompts returns today's prompt count.
func (s *Store) GetDailyPrompts(ctx context.Context, workspaceID, day string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT count FROM prompt_usage WHERE workspace_id=? AND day=?`, workspaceID, day).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return count, err
}

func cmpOr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// DeleteInteractionsBySession clears interactions for a finished session/turn.
func (s *Store) DeleteInteractionsBySession(ctx context.Context, workspaceID, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM interactions WHERE workspace_id=? AND session_id=?`, workspaceID, sessionID)
	return err
}
