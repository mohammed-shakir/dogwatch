package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var (
	ErrNotFound   = errors.New("not found")
	ErrUserExists = errors.New("the username is taken")
)

type User struct {
	ID          int64
	Username    string
	DisplayName string
}

type Session struct {
	ID         int64
	UserID     int64
	Device     string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func addEvent(ctx context.Context, q execer, at time.Time, userID int64, kind, detail string) error {
	_, err := q.ExecContext(ctx, "INSERT INTO system_event (at, user_id, kind, detail) VALUES (?, ?, ?, ?)",
		at.UnixMilli(), sql.NullInt64{Int64: userID, Valid: userID != 0}, kind, detail)
	return err
}

// AddUserEvent records an event about an account; userID 0 means none is known.
func (s *Store) AddUserEvent(ctx context.Context, at time.Time, userID int64, kind, detail string) error {
	return addEvent(ctx, s.w, at, userID, kind, detail)
}

func (s *Store) CreateUser(ctx context.Context, at time.Time, username, displayName, hash string) (int64, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM user WHERE username = ?", username).Scan(&n); err != nil {
		return 0, err
	}
	if n > 0 {
		return 0, ErrUserExists
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO user (username, display_name, password_hash, created_at, password_changed_at)
		VALUES (?, ?, ?, ?, ?)`, username, displayName, hash, at.UnixMilli(), at.UnixMilli())
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if err := addEvent(ctx, tx, at, id, "user_added", ""); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// UserByName returns an enabled account and its password hash.
func (s *Store) UserByName(ctx context.Context, username string) (User, string, error) {
	return s.user(ctx, "username = ?", username)
}

func (s *Store) UserByID(ctx context.Context, id int64) (User, string, error) {
	return s.user(ctx, "id = ?", id)
}

func (s *Store) user(ctx context.Context, where string, arg any) (User, string, error) {
	var u User
	var hash string
	err := s.r.QueryRowContext(ctx, "SELECT id, username, display_name, password_hash FROM user WHERE disabled_at IS NULL AND "+where, arg).
		Scan(&u.ID, &u.Username, &u.DisplayName, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return u, hash, err
}

// SetPassword replaces a password and revokes every other session of the
// account, along with their push addresses; keepSession 0 revokes them all.
// kind is the event to record. It returns how many sessions it ended.
func (s *Store) SetPassword(ctx context.Context, at time.Time, userID int64, hash string, keepSession int64, kind string) (int64, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE user SET password_hash = ?, password_changed_at = ? WHERE id = ?",
		hash, at.UnixMilli(), userID); err != nil {
		return 0, err
	}
	n, err := revoke(ctx, tx, at, "user_id = ? AND id != ?", userID, keepSession)
	if err != nil {
		return 0, err
	}
	if err := addEvent(ctx, tx, at, userID, kind, ""); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// Rehash stores a hash made with new parameters for an unchanged password.
func (s *Store) Rehash(ctx context.Context, userID int64, hash string) error {
	_, err := s.w.ExecContext(ctx, "UPDATE user SET password_hash = ? WHERE id = ?", hash, userID)
	return err
}

// CreateSession stores a login. Only the token's hash is kept.
func (s *Store) CreateSession(ctx context.Context, at time.Time, userID int64, tokenHash []byte, device string, expires time.Time) (int64, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO login_session (user_id, token_hash, device, created_at, last_seen_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`, userID, tokenHash, device, at.UnixMilli(), at.UnixMilli(), expires.UnixMilli())
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if err := addEvent(ctx, tx, at, userID, "login", device); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// SessionByToken returns the live session with this token hash and its account.
func (s *Store) SessionByToken(ctx context.Context, tokenHash []byte, now time.Time) (Session, User, error) {
	var se Session
	var u User
	var created, seen, expires int64
	err := s.r.QueryRowContext(ctx, `SELECT s.id, s.user_id, s.device, s.created_at, s.last_seen_at, s.expires_at, u.username, u.display_name
		FROM login_session s JOIN user u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.revoked_at IS NULL AND s.expires_at > ? AND u.disabled_at IS NULL`,
		tokenHash, now.UnixMilli()).Scan(&se.ID, &se.UserID, &se.Device, &created, &seen, &expires, &u.Username, &u.DisplayName)
	if errors.Is(err, sql.ErrNoRows) {
		return se, u, ErrNotFound
	}
	u.ID = se.UserID
	se.CreatedAt, se.LastSeenAt, se.ExpiresAt = time.UnixMilli(created), time.UnixMilli(seen), time.UnixMilli(expires)
	return se, u, err
}

func (s *Store) TouchSession(ctx context.Context, id int64, at, expires time.Time) error {
	_, err := s.w.ExecContext(ctx, "UPDATE login_session SET last_seen_at = ?, expires_at = ? WHERE id = ? AND revoked_at IS NULL",
		at.UnixMilli(), expires.UnixMilli(), id)
	return err
}

// Sessions lists an account's live sessions, most recently used first.
func (s *Store) Sessions(ctx context.Context, userID int64, now time.Time) ([]Session, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT id, device, created_at, last_seen_at, expires_at FROM login_session
		WHERE user_id = ? AND revoked_at IS NULL AND expires_at > ? ORDER BY last_seen_at DESC, id DESC`, userID, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		se := Session{UserID: userID}
		var created, seen, expires int64
		if err := rows.Scan(&se.ID, &se.Device, &created, &seen, &expires); err != nil {
			return nil, err
		}
		se.CreatedAt, se.LastSeenAt, se.ExpiresAt = time.UnixMilli(created), time.UnixMilli(seen), time.UnixMilli(expires)
		out = append(out, se)
	}
	return out, rows.Err()
}

// RevokeSession ends one of an account's sessions and disables its push
// address. kind is the event to record, such as logout. It returns
// ErrNotFound if the account has no such live session.
func (s *Store) RevokeSession(ctx context.Context, at time.Time, userID, sessionID int64, kind string) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var device string
	err = tx.QueryRowContext(ctx, "SELECT device FROM login_session WHERE id = ? AND user_id = ? AND revoked_at IS NULL",
		sessionID, userID).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := revoke(ctx, tx, at, "id = ?", sessionID); err != nil {
		return err
	}
	if err := addEvent(ctx, tx, at, userID, kind, device); err != nil {
		return err
	}
	return tx.Commit()
}

// revoke ends the live sessions that match where and disables their push
// addresses. It returns how many sessions it ended.
func revoke(ctx context.Context, tx *sql.Tx, at time.Time, where string, args ...any) (int64, error) {
	ms := at.UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE push_subscription SET disabled_at = ? WHERE disabled_at IS NULL AND login_session_id IN
		(SELECT id FROM login_session WHERE revoked_at IS NULL AND `+where+`)`, append([]any{ms}, args...)...); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE login_session SET revoked_at = ? WHERE revoked_at IS NULL AND "+where, append([]any{ms}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
