package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Monitoring is one monitoring session: from the request to turn monitoring
// on until Frigate confirms it is off again. Zero times haven't happened.
type Monitoring struct {
	ID             int64
	RequestedAt    time.Time
	StartedBy      int64     // 0: the hub, resuming after a restart
	StartedAt      time.Time // when Frigate confirmed; zero if it never did
	EndRequestedBy int64
	EndRequestedAt time.Time
	EndedAt        time.Time
	EndReason      string // user, restart, hub_down, or failure
}

// Open reports whether the session hasn't ended.
func (m Monitoring) Open() bool { return m.EndedAt.IsZero() }

// ResumesOn reports whether monitoring was meant to be on when the session
// was last written: the hub turns it back on after a restart.
func (m Monitoring) ResumesOn() bool {
	if m.Open() {
		return m.EndRequestedAt.IsZero()
	}
	return m.EndReason == "restart" || m.EndReason == "hub_down"
}

const monitoringColumns = "id, requested_at, started_by, started_at, end_requested_by, end_requested_at, ended_at, end_reason"

// LatestMonitoring returns the most recent session; false if there is none.
func (s *Store) LatestMonitoring(ctx context.Context) (Monitoring, bool, error) {
	var (
		m                                Monitoring
		requested                        int64
		by, started, endBy, endReq, ends sql.NullInt64
		reason                           sql.NullString
	)
	err := s.r.QueryRowContext(ctx, "SELECT "+monitoringColumns+" FROM monitoring_session ORDER BY id DESC LIMIT 1").
		Scan(&m.ID, &requested, &by, &started, &endBy, &endReq, &ends, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return Monitoring{}, false, nil
	}
	if err != nil {
		return Monitoring{}, false, err
	}
	m.RequestedAt, m.StartedBy, m.EndRequestedBy, m.EndReason = time.UnixMilli(requested), by.Int64, endBy.Int64, reason.String
	m.StartedAt, m.EndRequestedAt, m.EndedAt = nullTime(started), nullTime(endReq), nullTime(ends)
	return m, true, nil
}

func nullTime(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64)
}

func nullID(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: id != 0} }

// RequestMonitoring opens a session for the cameras given; userID 0 means the
// hub itself.
func (s *Store) RequestMonitoring(ctx context.Context, at time.Time, userID int64, cameraIDs []int64) (int64, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "INSERT INTO monitoring_session (requested_at, started_by) VALUES (?, ?)", at.UnixMilli(), nullID(userID))
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, c := range cameraIDs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO session_camera (session_id, camera_id) VALUES (?, ?)", id, c); err != nil {
			return 0, err
		}
	}
	if err := addEvent(ctx, tx, at, userID, "monitoring_on_requested", fmt.Sprintf("session %d, cameras %d", id, len(cameraIDs))); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// ConfirmMonitoring records that Frigate turned the session's cameras on,
// and which of them reported in.
func (s *Store) ConfirmMonitoring(ctx context.Context, id int64, at time.Time, confirmed []int64) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE monitoring_session SET started_at = ? WHERE id = ? AND started_at IS NULL", at.UnixMilli(), id); err != nil {
		return err
	}
	for _, c := range confirmed {
		if _, err := tx.ExecContext(ctx, "UPDATE session_camera SET confirmed_at = ? WHERE session_id = ? AND camera_id = ?", at.UnixMilli(), id, c); err != nil {
			return err
		}
	}
	if err := addEvent(ctx, tx, at, 0, "monitoring_on", fmt.Sprintf("session %d, cameras %d", id, len(confirmed))); err != nil {
		return err
	}
	return tx.Commit()
}

// RequestMonitoringEnd records that someone asked to turn monitoring off.
func (s *Store) RequestMonitoringEnd(ctx context.Context, id int64, at time.Time, userID int64) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		UPDATE monitoring_session SET end_requested_by = ?, end_requested_at = ?
		WHERE id = ? AND end_requested_at IS NULL`, nullID(userID), at.UnixMilli(), id); err != nil {
		return err
	}
	if err := addEvent(ctx, tx, at, userID, "monitoring_off_requested", fmt.Sprintf("session %d", id)); err != nil {
		return err
	}
	return tx.Commit()
}

// EndMonitoring ends a session: Frigate confirmed off (user), the hub
// stopped (restart), or Frigate never confirmed on (failure). A zero at means
// a hub that stopped without ending it (hub_down): the session ends at the
// hub's last health sample, as its periods do.
func (s *Store) EndMonitoring(ctx context.Context, id int64, at time.Time, reason string) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	end := sql.NullInt64{Int64: at.UnixMilli(), Valid: !at.IsZero()}
	res, err := tx.ExecContext(ctx, `
		UPDATE monitoring_session SET end_reason = ?, ended_at = coalesce(?, max(coalesce(started_at, requested_at),
			coalesce((SELECT max(at) FROM health_sample WHERE camera_id IS NULL), requested_at)))
		WHERE id = ? AND ended_at IS NULL`, reason, end, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	var ended int64
	if err := tx.QueryRowContext(ctx, "SELECT ended_at FROM monitoring_session WHERE id = ?", id).Scan(&ended); err != nil {
		return err
	}
	if err := addEvent(ctx, tx, time.UnixMilli(ended), 0, "monitoring_ended", fmt.Sprintf("session %d, %s", id, reason)); err != nil {
		return err
	}
	return tx.Commit()
}
