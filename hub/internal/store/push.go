package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// PushAddress is a phone's push subscription and the device that made it.
type PushAddress struct {
	ID        int64
	UserID    int64
	SessionID int64
	Device    string
	CreatedAt time.Time
	LastOKAt  time.Time // zero if never
	Failures  int
	Endpoint  string
	P256dh    string
	Auth      string
}

// SavePush stores the push address of a live session. It replaces any other
// address of that session, and an endpoint seen before is taken over and
// turned on again.
func (s *Store) SavePush(ctx context.Context, at time.Time, userID, sessionID int64, endpoint, p256dh, auth string) (int64, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var device string
	err = tx.QueryRowContext(ctx, "SELECT device FROM login_session WHERE id = ? AND user_id = ? AND revoked_at IS NULL",
		sessionID, userID).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	ms := at.UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE push_subscription SET disabled_at = ?
		WHERE disabled_at IS NULL AND login_session_id = ? AND endpoint != ?`, ms, sessionID, endpoint); err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO push_subscription (user_id, login_session_id, endpoint, p256dh, auth, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (endpoint) DO UPDATE SET user_id = excluded.user_id, login_session_id = excluded.login_session_id,
			p256dh = excluded.p256dh, auth = excluded.auth, created_at = excluded.created_at,
			last_ok_at = NULL, last_error_at = NULL, failures = 0, disabled_at = NULL
		RETURNING id`, userID, sessionID, endpoint, p256dh, auth, ms).Scan(&id)
	if err != nil {
		return 0, err
	}
	if err := addEvent(ctx, tx, at, userID, "push_on", device); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// DisablePush turns off a session's push address. It reports whether there
// was one.
func (s *Store) DisablePush(ctx context.Context, at time.Time, userID, sessionID int64) (bool, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE push_subscription SET disabled_at = ? WHERE disabled_at IS NULL AND user_id = ? AND login_session_id = ?",
		at.UnixMilli(), userID, sessionID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	var device string
	if err := tx.QueryRowContext(ctx, "SELECT device FROM login_session WHERE id = ?", sessionID).Scan(&device); err != nil {
		return false, err
	}
	if err := addEvent(ctx, tx, at, userID, "push_off", device); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

const pushColumns = `SELECT p.id, p.user_id, coalesce(p.login_session_id, 0), coalesce(s.device, ''), p.created_at,
	coalesce(p.last_ok_at, 0), p.failures, p.endpoint, p.p256dh, p.auth
	FROM push_subscription p LEFT JOIN login_session s ON s.id = p.login_session_id
	JOIN user u ON u.id = p.user_id
	WHERE p.disabled_at IS NULL AND u.disabled_at IS NULL`

// PushAddresses lists the addresses that are on: an account's if userID is
// set, otherwise everyone's.
func (s *Store) PushAddresses(ctx context.Context, userID int64) ([]PushAddress, error) {
	q, args := pushColumns+" ORDER BY p.id", []any{}
	if userID != 0 {
		q, args = pushColumns+" AND p.user_id = ? ORDER BY p.id", []any{userID}
	}
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushAddress
	for rows.Next() {
		a, err := scanPush(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PushAddressOf returns one of an account's addresses that are on.
func (s *Store) PushAddressOf(ctx context.Context, userID, id int64) (PushAddress, error) {
	a, err := scanPush(s.r.QueryRowContext(ctx, pushColumns+" AND p.user_id = ? AND p.id = ?", userID, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return a, err
}

func scanPush(row interface{ Scan(...any) error }) (PushAddress, error) {
	var a PushAddress
	var created, ok int64
	err := row.Scan(&a.ID, &a.UserID, &a.SessionID, &a.Device, &created, &ok, &a.Failures, &a.Endpoint, &a.P256dh, &a.Auth)
	a.CreatedAt = time.UnixMilli(created)
	if ok != 0 {
		a.LastOKAt = time.UnixMilli(ok)
	}
	return a, err
}

// PushResult records how a send went. A dead address (gone) is turned off.
func (s *Store) PushResult(ctx context.Context, at time.Time, id int64, ok, gone bool) error {
	q := "UPDATE push_subscription SET last_ok_at = ?1, failures = 0 WHERE id = ?2"
	switch {
	case gone:
		q = "UPDATE push_subscription SET last_error_at = ?1, failures = failures + 1, disabled_at = coalesce(disabled_at, ?1) WHERE id = ?2"
	case !ok:
		q = "UPDATE push_subscription SET last_error_at = ?1, failures = failures + 1 WHERE id = ?2"
	}
	_, err := s.w.ExecContext(ctx, q, at.UnixMilli(), id)
	return err
}
