package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *SQLiteStore) SaveGoal(ctx context.Context, sid string, data []byte) error {
	if err := s.checkOwner(ctx, sid); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "INSERT INTO goal_states(session_id,state) SELECT id,? FROM sessions WHERE id=? ON CONFLICT(session_id) DO UPDATE SET state=excluded.state", data, sid)
	if err != nil {
		return err
	}
	n, rErr := res.RowsAffected()
	if rErr != nil {
		return rErr
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
func (s *SQLiteStore) ReadGoal(ctx context.Context, sid string) ([]byte, error) {
	if err := s.checkOwner(ctx, sid); err != nil {
		return nil, err
	}
	var data []byte
	err := s.db.QueryRowContext(ctx, "SELECT state FROM goal_states WHERE session_id=?", sid).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}

type Schedule struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	At        time.Time `json:"at"`
	Every     int       `json:"every_sec,omitzero"`
	Prompt    string    `json:"prompt"`
	Watch     string    `json:"watch,omitempty"`
	Stamp     string    `json:"-"`
}

func (s *SQLiteStore) AddSchedule(ctx context.Context, j Schedule) error {
	if err := s.checkOwner(ctx, j.SessionID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO schedules(id,session_id,due,interval_sec,prompt,watch,stamp) VALUES(?,?,?,?,?,?,?)", j.ID, j.SessionID, j.At.UnixMilli(), j.Every, j.Prompt, j.Watch, j.Stamp)
	return err
}
func (s *SQLiteStore) Schedules(ctx context.Context, sid string, due time.Time) (result []Schedule, retErr error) {
	q := "SELECT j.id,j.session_id,j.due,j.interval_sec,j.prompt,j.watch,j.stamp FROM schedules j JOIN sessions s ON s.id=j.session_id WHERE 1=1"
	var args []any
	if s.workspace != "" {
		q += " AND " + wsMatch("s.workspace")
		args = append(args, s.workspace)
	}
	if sid != "" {
		q += " AND j.session_id=?"
		args = append(args, sid)
	}
	if !due.IsZero() {
		q += " AND j.due<=?"
		args = append(args, due.UnixMilli())
	}
	rows, err := s.db.QueryContext(ctx, q+" ORDER BY j.due,j.id LIMIT 256", args...)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	out := []Schedule{}
	for rows.Next() {
		var j Schedule
		var ms int64
		if err := rows.Scan(&j.ID, &j.SessionID, &ms, &j.Every, &j.Prompt, &j.Watch, &j.Stamp); err != nil {
			return nil, err
		}
		j.At = time.UnixMilli(ms).UTC()
		out = append(out, j)
	}
	return out, rows.Err()
}
func (s *SQLiteStore) RemoveSchedule(ctx context.Context, sid, id string) error {
	if err := s.checkOwner(ctx, sid); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM schedules WHERE session_id=? AND id=?", sid, id)
	if err != nil {
		return err
	}
	n, rErr := res.RowsAffected()
	if rErr != nil {
		return rErr
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
func (s *SQLiteStore) AdvanceSchedule(ctx context.Context, j Schedule, next time.Time) error {
	if err := s.checkOwner(ctx, j.SessionID); err != nil {
		return err
	}
	if next.IsZero() {
		return s.RemoveSchedule(ctx, j.SessionID, j.ID)
	}
	res, err := s.db.ExecContext(ctx, "UPDATE schedules SET due=?,stamp=? WHERE id=? AND session_id=? AND due=?", next.UnixMilli(), j.Stamp, j.ID, j.SessionID, j.At.UnixMilli())
	if err != nil {
		return err
	}
	n, rErr := res.RowsAffected()
	if rErr != nil {
		return rErr
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
