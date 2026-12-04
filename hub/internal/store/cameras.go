package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var ErrCameraExists = errors.New("a camera with that key exists")

// Camera is a registry entry. Key is Frigate's name for the camera, and
// Stream is go2rtc's name for its live stream.
type Camera struct {
	ID        int64
	Key       string
	Name      string
	Room      string
	Status    string // planned, active, or retired
	Stream    string
	Sort      int64
	CreatedAt time.Time
	RetiredAt time.Time // zero unless retired
}

var cameraStatuses = []string{"planned", "active", "retired"}

func checkStatus(s string) error {
	if !slices.Contains(cameraStatuses, s) {
		return fmt.Errorf("a camera's status is one of %s", strings.Join(cameraStatuses, ", "))
	}
	return nil
}

const cameraColumns = "id, key, name, room, status, stream, sort, created_at, retired_at"

func scanCamera(row interface{ Scan(...any) error }) (Camera, error) {
	var (
		c       Camera
		created int64
		retired sql.NullInt64
	)
	if err := row.Scan(&c.ID, &c.Key, &c.Name, &c.Room, &c.Status, &c.Stream, &c.Sort, &created, &retired); err != nil {
		return Camera{}, err
	}
	c.CreatedAt = time.UnixMilli(created)
	if retired.Valid {
		c.RetiredAt = time.UnixMilli(retired.Int64)
	}
	return c, nil
}

// Cameras returns the registry in display order.
func (s *Store) Cameras(ctx context.Context) ([]Camera, error) {
	rows, err := s.r.QueryContext(ctx, "SELECT "+cameraColumns+" FROM camera ORDER BY sort, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Camera
	for rows.Next() {
		c, err := scanCamera(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) CameraByKey(ctx context.Context, key string) (Camera, error) {
	c, err := scanCamera(s.r.QueryRowContext(ctx, "SELECT "+cameraColumns+" FROM camera WHERE key = ?", key))
	if errors.Is(err, sql.ErrNoRows) {
		return Camera{}, ErrNotFound
	}
	return c, err
}

// AddCamera adds a camera to the registry and records it. A zero Sort puts it
// after the others.
func (s *Store) AddCamera(ctx context.Context, at time.Time, c Camera) (Camera, error) {
	if err := checkStatus(c.Status); err != nil {
		return Camera{}, err
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return Camera{}, err
	}
	defer tx.Rollback()
	if c.Sort == 0 {
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sort), 0) + 1 FROM camera").Scan(&c.Sort); err != nil {
			return Camera{}, err
		}
	}
	c.CreatedAt = at
	var retired sql.NullInt64
	if c.Status == "retired" {
		c.RetiredAt, retired = at, sql.NullInt64{Int64: at.UnixMilli(), Valid: true}
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO camera (key, name, room, status, stream, sort, created_at, retired_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		c.Key, c.Name, c.Room, c.Status, c.Stream, c.Sort, at.UnixMilli(), retired).Scan(&c.ID)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: camera.key") {
		return Camera{}, ErrCameraExists
	}
	if err != nil {
		return Camera{}, err
	}
	if err := cameraEvent(ctx, tx, at, c.ID, "camera_added", describe(c)); err != nil {
		return Camera{}, err
	}
	return c, tx.Commit()
}

// CameraChange holds the fields to change; nil leaves a field as it is.
type CameraChange struct {
	Name, Room, Status, Stream *string
	Sort                       *int64
}

// UpdateCamera changes a camera and records the change. Retiring it stamps
// the time; bringing it back clears it.
func (s *Store) UpdateCamera(ctx context.Context, at time.Time, key string, ch CameraChange) (Camera, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return Camera{}, err
	}
	defer tx.Rollback()
	c, err := scanCamera(tx.QueryRowContext(ctx, "SELECT "+cameraColumns+" FROM camera WHERE key = ?", key))
	if errors.Is(err, sql.ErrNoRows) {
		return Camera{}, ErrNotFound
	}
	if err != nil {
		return Camera{}, err
	}
	var changed []string
	set := func(field string, dst *string, v *string) {
		if v != nil && *v != *dst {
			*dst = *v
			changed = append(changed, fmt.Sprintf("%s=%q", field, *v))
		}
	}
	set("name", &c.Name, ch.Name)
	set("room", &c.Room, ch.Room)
	set("stream", &c.Stream, ch.Stream)
	wasRetired := c.Status == "retired"
	if ch.Status != nil {
		if err := checkStatus(*ch.Status); err != nil {
			return Camera{}, err
		}
	}
	set("status", &c.Status, ch.Status)
	if ch.Sort != nil && *ch.Sort != c.Sort {
		c.Sort = *ch.Sort
		changed = append(changed, fmt.Sprintf("sort=%d", c.Sort))
	}
	if len(changed) == 0 {
		return c, nil
	}
	switch isRetired := c.Status == "retired"; {
	case isRetired && !wasRetired:
		c.RetiredAt = at
	case !isRetired:
		c.RetiredAt = time.Time{}
	}
	var retired sql.NullInt64
	if !c.RetiredAt.IsZero() {
		retired = sql.NullInt64{Int64: c.RetiredAt.UnixMilli(), Valid: true}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE camera SET name = ?, room = ?, status = ?, stream = ?, sort = ?, retired_at = ? WHERE id = ?",
		c.Name, c.Room, c.Status, c.Stream, c.Sort, retired, c.ID); err != nil {
		return Camera{}, err
	}
	if err := cameraEvent(ctx, tx, at, c.ID, "camera_changed", strings.Join(changed, " ")); err != nil {
		return Camera{}, err
	}
	return c, tx.Commit()
}

func describe(c Camera) string {
	return fmt.Sprintf("name=%q room=%q status=%s stream=%q sort=%d", c.Name, c.Room, c.Status, c.Stream, c.Sort)
}

func cameraEvent(ctx context.Context, q execer, at time.Time, cameraID int64, kind, detail string) error {
	_, err := q.ExecContext(ctx, "INSERT INTO system_event (at, camera_id, kind, detail) VALUES (?, ?, ?, ?)",
		at.UnixMilli(), cameraID, kind, detail)
	return err
}
