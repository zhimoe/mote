package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

// A workspace has one serving instance. Only jobs which have never started
// can be redelivered. Replaying a claimed tool batch could duplicate writes.
type Job struct {
	RequestID                   string `json:",omitempty"`
	FromQueue                   bool   `json:"-"`
	AllowQueue                  bool   `json:"-"`
	RetryOf                     string `json:",omitempty"`
	Run                         protocol.TurnRun
	Prompt, Schema, Key, Digest string
	Mode, Provider, Model       string
	Images                      []protocol.ImageAttachment
}
type JobStore interface {
	Enqueue(context.Context, Job) error
	LookupKey(context.Context, string, string) (string, string, error)
	Lease(context.Context, Job, string) error
	FinishJob(context.Context, protocol.TurnRun, string) error
	RecoverJobs(context.Context) ([]Job, error)
}

var ErrJobBusy = errors.New("job already claimed")

func (s *SQLiteStore) LookupKey(ctx context.Context, id, key string) (string, string, error) {
	if err := s.checkOwner(ctx, id); err != nil {
		return "", "", err
	}
	var turn, digest string
	err := s.db.QueryRowContext(ctx, "SELECT turn_id,digest FROM request_keys WHERE session_id=? AND request_key=?", id, key).Scan(&turn, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return turn, digest, err
}
func (s *SQLiteStore) Enqueue(ctx context.Context, j Job) (err error) {
	r := j.Run
	if r.Status != protocol.TurnRunQueued && r.Status != protocol.TurnRunRunning {
		return ErrJobBusy
	}
	if err := s.checkOwner(ctx, r.SessionID); err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(j)
	if err != nil {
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
	var res sql.Result
	if r.Status == protocol.TurnRunQueued {
		images, e := json.Marshal(j.Images)
		if e != nil {
			return e
		}
		res, err = tx.ExecContext(ctx, "INSERT INTO queued_followups(id,session_id,prompt,images_json,created_at) VALUES(?,?,?,?,?)", r.TurnID, r.SessionID, j.Prompt, string(images), queueTime(r.CreatedAt))
		if err == nil {
			_, err = tx.ExecContext(ctx, "INSERT INTO queued_metadata VALUES(?,?,?)", r.TurnID, j.Schema, j.RequestID)
		}
		if err == nil {
			err = bumpQueueRevisionTx(ctx, tx, r.SessionID)
		}
	} else {
		res, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO turn_jobs(session_id,turn_id,payload) VALUES(?,?,?)", r.SessionID, r.TurnID, data)
	}
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return ErrJobBusy
	}
	if j.Key != "" {
		res, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO request_keys VALUES(?,?,?,?)", r.SessionID, j.Key, j.Digest, r.TurnID)
		if err != nil {
			return err
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n == 0 {
			return ErrJobBusy
		}
	}
	statement := "INSERT INTO turn_runs VALUES(?,?,?,?,?,?)"
	if j.FromQueue {
		statement += " ON CONFLICT(turn_id) DO UPDATE SET status='running' WHERE turn_runs.status='queued' AND turn_runs.session_id=excluded.session_id"
	}
	res, err = tx.ExecContext(ctx, statement, r.TurnID, r.SessionID, r.Status, "", r.CreatedAt.UnixNano(), 0)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return ErrJobBusy
	}
	if j.FromQueue {
		// The head must still be pending. A concurrent withdrawal wins or loses atomically.
		res, err = tx.ExecContext(ctx, "DELETE FROM queued_followups WHERE id=? AND rowid=(SELECT min(rowid) FROM queued_followups WHERE session_id=?)", r.TurnID, r.SessionID)
		if err != nil {
			return err
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n == 0 {
			return ErrJobBusy
		}
		if err = bumpQueueRevisionTx(ctx, tx, r.SessionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *SQLiteStore) Lease(ctx context.Context, j Job, owner string) error {
	if err := s.checkOwner(ctx, j.Run.SessionID); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "UPDATE turn_jobs SET owner=?,lease=? WHERE session_id=? AND turn_id=? AND (owner='' OR owner=?)", owner, time.Now().Add(time.Minute).Unix(), j.Run.SessionID, j.Run.TurnID, owner)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return ErrJobBusy
	}
	return nil
}
func (s *SQLiteStore) FinishJob(ctx context.Context, r protocol.TurnRun, owner string) (err error) {
	if r.Status != protocol.TurnRunFinished && r.Status != protocol.TurnRunInterrupted {
		return ErrJobBusy
	}
	if err := s.checkOwner(ctx, r.SessionID); err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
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
	res, err := tx.ExecContext(ctx, "DELETE FROM turn_jobs WHERE session_id=? AND turn_id=? AND owner=?", r.SessionID, r.TurnID, owner)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return ErrJobBusy
	}
	_, err = tx.ExecContext(ctx, "UPDATE turn_runs SET status=?,stop_reason=?,finished_at=? WHERE turn_id=?", r.Status, r.StopReason, r.FinishedAt.UnixNano(), r.TurnID)
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (s *SQLiteStore) RecoverJobs(ctx context.Context) (result []Job, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if e := tx.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) {
			err = errors.Join(err, e)
		}
	}()
	expired := "SELECT turn_id FROM turn_jobs JOIN sessions ON sessions.id=turn_jobs.session_id WHERE owner<>'' AND lease<? AND (?='' OR " + wsMatch("workspace") + ")"
	args := []any{time.Now().Unix(), s.workspace, s.workspace}
	_, err = tx.ExecContext(ctx, "INSERT INTO interrupted_jobs SELECT turn_id,payload FROM turn_jobs WHERE turn_id IN ("+expired+")", args...)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE turn_runs SET status='interrupted',stop_reason='lease_expired',finished_at=unixepoch()*1000000000 WHERE turn_id IN ("+expired+")", args...)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM turn_jobs WHERE turn_id IN ("+expired+")", args...)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT payload FROM turn_jobs JOIN sessions ON sessions.id=turn_jobs.session_id WHERE owner='' AND (?='' OR "+wsMatch("workspace")+")", s.workspace, s.workspace)
	if err != nil {
		return nil, err
	}
	defer func() {
		if e := rows.Close(); err == nil {
			err = e
		}
	}()
	var jobs []Job
	for rows.Next() {
		var b []byte
		var j Job
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &j); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jobs, tx.Commit()
}

// AppendMessage consumes the row with the same ID in the message transaction.
type SteerQueue interface {
	QueueSteer(context.Context, string, string, string) error
	PendingSteers(context.Context, string) ([]protocol.Message, error)
	RemoveSteer(context.Context, string, string) (bool, error)
	ClearSteers(context.Context, string) error
}

// FollowUpQueue persists post-turn follow-up prompts for a session.
type FollowUpQueue interface {
	EnqueueFollowUp(context.Context, protocol.QueuedPrompt) error
	ListFollowUps(context.Context, string) ([]protocol.QueuedPrompt, error)
	PopFollowUp(context.Context, string) (protocol.QueuedPrompt, bool, error)
	RemoveFollowUp(context.Context, string, string) (bool, error)
	ClearFollowUps(context.Context, string) error
}

// QueueRevisionStore tracks a per-session monotonic revision for queue mutations.
type QueueRevisionStore interface {
	QueueRevision(context.Context, string) (int64, error)
}

// ErrQueueConflict reports an optimistic concurrency mismatch on a queue mutation.
var ErrQueueConflict = errors.New("queue revision conflict")

func queueTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseQueueTime(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, raw)
}

func bumpQueueRevisionTx(ctx context.Context, tx *sql.Tx, sid string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO queue_revisions(session_id,revision) VALUES(?,1)
 ON CONFLICT(session_id) DO UPDATE SET revision=revision+1`, sid)
	return err
}

// The revision write obtains SQLite's writer lock before changing queue contents.
// A missing item or stale revision rolls the transaction back, including the bump.
func (s *SQLiteStore) EditQueued(ctx context.Context, item protocol.QueuedPrompt, rev int64) error {
	sid := item.SessionID
	return s.snapshotTx(ctx, sid, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE queue_revisions SET revision=revision+1 WHERE session_id=? AND revision=?", sid, rev)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrQueueConflict
		}
		switch item.Kind {
		case "steer":
			res, err = tx.ExecContext(ctx, "UPDATE queued_steers SET instruction=? WHERE session_id=? AND id=?", item.Text, sid, item.ID)
		case "followup":
			data, e := json.Marshal(item.Images)
			if e != nil {
				return e
			}
			res, err = tx.ExecContext(ctx, "UPDATE queued_followups SET prompt=?,images_json=? WHERE session_id=? AND id=?", item.Text, string(data), sid, item.ID)
		default:
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n != 1 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *SQLiteStore) deleteQueued(ctx context.Context, sid, query string, args ...any) (bool, error) {
	var changed bool
	err := s.snapshotTx(ctx, sid, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changed = true
		return bumpQueueRevisionTx(ctx, tx, sid)
	})
	return changed && err == nil, err
}

func (s *SQLiteStore) QueueRevision(ctx context.Context, sid string) (int64, error) {
	if err := s.checkOwner(ctx, sid); err != nil {
		return 0, err
	}
	var rev int64
	err := s.db.QueryRowContext(ctx, "SELECT revision FROM queue_revisions WHERE session_id=?", sid).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return rev, err
}

func (s *SQLiteStore) QueueSteer(ctx context.Context, sid, id, text string) (err error) {
	if _, err := s.GetSession(ctx, sid); err != nil {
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
	if _, err = tx.ExecContext(ctx, "INSERT INTO queued_steers(id,session_id,instruction,created_at) VALUES(?,?,?,?)", id, sid, text, queueTime(time.Time{})); err != nil {
		return err
	}
	if err = bumpQueueRevisionTx(ctx, tx, sid); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) PendingSteers(ctx context.Context, sid string) (result []protocol.Message, err error) {
	if err := s.checkOwner(ctx, sid); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,instruction,created_at FROM queued_steers WHERE session_id=? ORDER BY rowid", sid)
	if err != nil {
		return nil, err
	}
	defer func() {
		if e := rows.Close(); err == nil {
			err = e
		}
	}()
	var list []protocol.Message
	for rows.Next() {
		var msg protocol.Message
		var created string
		if err := rows.Scan(&msg.ID, &msg.Content, &created); err != nil {
			return nil, err
		}
		msg.CreatedAt, err = parseQueueTime(created)
		if err != nil {
			return nil, err
		}
		msg.Role = protocol.RoleUser
		msg.Kind = "steer"
		msg.SessionID = sid
		list = append(list, msg)
	}
	return list, rows.Err()
}

func (s *SQLiteStore) RemoveSteer(ctx context.Context, sid, id string) (bool, error) {
	return s.deleteQueued(ctx, sid, "DELETE FROM queued_steers WHERE session_id=? AND id=?", sid, id)
}
func (s *SQLiteStore) ClearSteers(ctx context.Context, sid string) error {
	_, err := s.deleteQueued(ctx, sid, "DELETE FROM queued_steers WHERE session_id=?", sid)
	return err
}

func (s *SQLiteStore) EnqueueFollowUp(ctx context.Context, item protocol.QueuedPrompt) (err error) {
	if _, err := s.GetSession(ctx, item.SessionID); err != nil {
		return err
	}
	var imgJSON string
	if len(item.Images) > 0 {
		b, err := json.Marshal(item.Images)
		if err != nil {
			return err
		}
		imgJSON = string(b)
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
	if _, err = tx.ExecContext(ctx, "INSERT INTO queued_followups(id,session_id,prompt,images_json,created_at) VALUES(?,?,?,?,?)", item.ID, item.SessionID, item.Text, imgJSON, queueTime(item.CreatedAt)); err != nil {
		return err
	}
	if err = bumpQueueRevisionTx(ctx, tx, item.SessionID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) ListFollowUps(ctx context.Context, sid string) (out []protocol.QueuedPrompt, err error) {
	if err := s.checkOwner(ctx, sid); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT q.id,q.prompt,q.images_json,q.created_at,coalesce(s.schema_text,''),coalesce(s.request_id,'') FROM queued_followups q LEFT JOIN queued_metadata s ON q.id=s.id WHERE q.session_id=? ORDER BY q.rowid", sid)
	if err != nil {
		return nil, err
	}
	defer func() {
		if e := rows.Close(); err == nil {
			err = e
		}
	}()
	for rows.Next() {
		var item protocol.QueuedPrompt
		var imgJSON, created string
		if err := rows.Scan(&item.ID, &item.Text, &imgJSON, &created, &item.Schema, &item.RequestID); err != nil {
			return nil, err
		}
		item.SessionID = sid
		item.Kind = "followup"
		item.CreatedAt, err = parseQueueTime(created)
		if err != nil {
			return nil, err
		}
		if imgJSON != "" {
			if err := json.Unmarshal([]byte(imgJSON), &item.Images); err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) PopFollowUp(ctx context.Context, sid string) (item protocol.QueuedPrompt, ok bool, err error) {
	if err := s.checkOwner(ctx, sid); err != nil {
		return protocol.QueuedPrompt{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return protocol.QueuedPrompt{}, false, err
	}
	defer func() {
		if e := tx.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) {
			err = errors.Join(err, e)
		}
	}()
	var imgJSON, created string
	err = tx.QueryRowContext(ctx, "SELECT id,prompt,images_json,created_at FROM queued_followups WHERE rowid=(SELECT min(rowid) FROM queued_followups WHERE session_id=?) AND NOT EXISTS(SELECT 1 FROM turn_runs WHERE turn_id=queued_followups.id AND status='queued')", sid).Scan(&item.ID, &item.Text, &imgJSON, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.QueuedPrompt{}, false, nil
	}
	if err != nil {
		return protocol.QueuedPrompt{}, false, err
	}
	item.SessionID = sid
	item.Kind = "followup"
	item.CreatedAt, err = parseQueueTime(created)
	if err != nil {
		return protocol.QueuedPrompt{}, false, err
	}
	if imgJSON != "" {
		if err := json.Unmarshal([]byte(imgJSON), &item.Images); err != nil {
			return protocol.QueuedPrompt{}, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM queued_followups WHERE session_id=? AND id=?", sid, item.ID); err != nil {
		return protocol.QueuedPrompt{}, false, err
	}
	if err := bumpQueueRevisionTx(ctx, tx, sid); err != nil {
		return protocol.QueuedPrompt{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return protocol.QueuedPrompt{}, false, err
	}
	return item, true, nil
}

func (s *SQLiteStore) RemoveFollowUp(ctx context.Context, sid, id string) (bool, error) {
	return s.deleteQueued(ctx, sid, "DELETE FROM queued_followups WHERE session_id=? AND id=?", sid, id)
}
func (s *SQLiteStore) ClearFollowUps(ctx context.Context, sid string) error {
	_, err := s.deleteQueued(ctx, sid, "DELETE FROM queued_followups WHERE session_id=?", sid)
	return err
}

// WaitingSessions finds accepted HTTP work stranded between completion and promotion.
// Plain TUI follow-ups alone must never start an unattended HTTP turn.
func (s *SQLiteStore) WaitingSessions(ctx context.Context) (ids []string, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT r.session_id FROM turn_runs r
 JOIN sessions s ON s.id=r.session_id JOIN queued_followups q ON q.id=r.turn_id
 WHERE r.status='queued' AND (?='' OR `+wsMatch("s.workspace")+`)
 AND NOT EXISTS(SELECT 1 FROM turn_jobs j WHERE j.session_id=r.session_id)`, s.workspace, s.workspace)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *SQLiteStore) InterruptedJob(ctx context.Context, sid, tid string) (Job, error) {
	var j Job
	if err := s.checkOwner(ctx, sid); err != nil {
		return j, err
	}
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT i.payload FROM interrupted_jobs i JOIN turn_runs r ON r.turn_id=i.turn_id WHERE r.session_id=? AND r.turn_id=? AND r.status='interrupted'`, sid, tid).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	err = json.Unmarshal(data, &j)
	return j, err
}

// QueueDepth counts pending follow-ups without loading their attachments.
func (s *SQLiteStore) QueueDepth(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM queued_followups q JOIN sessions s ON s.id=q.session_id WHERE (?='' OR `+wsMatch("s.workspace")+`)`, s.workspace, s.workspace).Scan(&n)
	return n, err
}
