package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// NewAlert is an alert as the hub decides it.
type NewAlert struct {
	Kind        string // bark
	Camera      string // the camera's key
	Rule        string
	Label       string    // the push text
	TriggeredAt time.Time // Frigate's time of the detection that decided it
	RunStart    time.Time // Frigate's time of the run's first detection
	DecidedAt   time.Time
	Cooldown    bool // recorded, not pushed
}

// AddedAlert is a recorded alert and the pushes it still has to make.
type AddedAlert struct {
	ID       int64
	CameraID int64
	Queued   []Delivery
}

// Delivery is an alert's push to one phone.
type Delivery struct {
	ID      int64
	Address PushAddress
}

// AddAlert records an alert, linked to its sound episode if that has
// started, and a delivery for every phone with notifications on: cooldown
// during a cooldown, muted for a person who muted alerts of its kind,
// otherwise queued.
func (s *Store) AddAlert(ctx context.Context, a NewAlert) (AddedAlert, error) {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return AddedAlert{}, err
	}
	defer tx.Rollback()
	var out AddedAlert
	var camera sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO alert (kind, camera_id, sound_episode_id, rule, triggered_at, decided_at, label)
		VALUES (?1, (SELECT id FROM camera WHERE key = ?2),
			(SELECT e.id FROM sound_episode e JOIN camera c ON c.id = e.camera_id
				WHERE c.key = ?2 AND e.kind = ?1 AND e.started_at BETWEEN ?3 AND ?4
				ORDER BY e.started_at LIMIT 1),
			?5, ?4, ?6, ?7)
		RETURNING id, camera_id`,
		a.Kind, a.Camera, a.RunStart.UnixMilli(), a.TriggeredAt.UnixMilli(), a.Rule, a.DecidedAt.UnixMilli(), a.Label,
	).Scan(&out.ID, &camera)
	if err != nil {
		return AddedAlert{}, err
	}
	out.CameraID = camera.Int64
	muted := map[int64]bool{}
	if a.Kind == "bark" {
		if muted, err = mutedUsers(ctx, tx, a.DecidedAt); err != nil {
			return AddedAlert{}, err
		}
	}
	rows, err := tx.QueryContext(ctx, pushColumns+" ORDER BY p.id")
	if err != nil {
		return AddedAlert{}, err
	}
	var addrs []PushAddress
	for rows.Next() {
		p, err := scanPush(rows)
		if err != nil {
			rows.Close()
			return AddedAlert{}, err
		}
		addrs = append(addrs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return AddedAlert{}, err
	}
	for _, p := range addrs {
		status := "queued"
		switch {
		case a.Cooldown:
			status = "cooldown"
		case muted[p.UserID]:
			status = "muted"
		}
		var id int64
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO alert_delivery (alert_id, user_id, subscription_id, status) VALUES (?, ?, ?, ?) RETURNING id`,
			out.ID, p.UserID, p.ID, status).Scan(&id); err != nil {
			return AddedAlert{}, err
		}
		if status == "queued" {
			out.Queued = append(out.Queued, Delivery{ID: id, Address: p})
		}
	}
	return out, tx.Commit()
}

// DeliveryResult records how a push went: sent, failed, or gone.
func (s *Store) DeliveryResult(ctx context.Context, id int64, at time.Time, status string, httpStatus int) error {
	var sent sql.NullInt64
	if status == "sent" {
		sent = sql.NullInt64{Int64: at.UnixMilli(), Valid: true}
	}
	_, err := s.w.ExecContext(ctx, "UPDATE alert_delivery SET status = ?, sent_at = ?, http_status = ? WHERE id = ?",
		status, sent, sql.NullInt64{Int64: int64(httpStatus), Valid: httpStatus != 0}, id)
	return err
}

// FailQueuedDeliveries marks the pushes a stopped hub left queued as
// failed: nothing sends them after it starts again.
func (s *Store) FailQueuedDeliveries(ctx context.Context) error {
	_, err := s.w.ExecContext(ctx, "UPDATE alert_delivery SET status = 'failed' WHERE status = 'queued'")
	return err
}

// DeliveryReceived records when a phone reported that a push arrived, the
// first time it does. Only the delivery's own person can report it.
func (s *Store) DeliveryReceived(ctx context.Context, at time.Time, userID, id int64) error {
	res, err := s.w.ExecContext(ctx, `
		UPDATE alert_delivery SET received_at = coalesce(received_at, ?) WHERE id = ? AND user_id = ?`,
		at.UnixMilli(), id, userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return cmpErr(err, ErrNotFound)
	}
	return nil
}

// OpenedAlert is an alert a person opened.
type OpenedAlert struct {
	Episode     int64 // its sound episode; 0 if it isn't linked yet
	TriggeredAt time.Time
	Label       string
}

// OpenAlert records that a person opened an alert, on each of their
// deliveries not opened yet.
func (s *Store) OpenAlert(ctx context.Context, at time.Time, userID, id int64) (OpenedAlert, error) {
	var a OpenedAlert
	var episode sql.NullInt64
	var triggered int64
	err := s.w.QueryRowContext(ctx, "SELECT sound_episode_id, triggered_at, label FROM alert WHERE id = ?", id).
		Scan(&episode, &triggered, &a.Label)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	a.Episode, a.TriggeredAt = episode.Int64, time.UnixMilli(triggered)
	_, err = s.w.ExecContext(ctx, `
		UPDATE alert_delivery SET opened_at = ? WHERE alert_id = ? AND user_id = ? AND opened_at IS NULL`,
		at.UnixMilli(), id, userID)
	return a, err
}

func cmpErr(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

// Mute is how a person muted bark alerts: until a time, or until they turn
// them back on. The zero Mute is not muted.
type Mute struct {
	Until   time.Time
	Forever bool
}

// Active reports whether alerts are muted at now.
func (m Mute) Active(now time.Time) bool { return m.Forever || m.Until.After(now) }

const muteKey = "bark_mute"

// BarkMute returns how a person muted bark alerts, if they did.
func (s *Store) BarkMute(ctx context.Context, userID int64) (Mute, error) {
	var v string
	err := s.r.QueryRowContext(ctx, "SELECT value FROM user_setting WHERE user_id = ? AND key = ?", userID, muteKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return Mute{}, nil
	}
	if err != nil {
		return Mute{}, err
	}
	if v == "true" {
		return Mute{Forever: true}, nil
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return Mute{}, fmt.Errorf("%s: %q", muteKey, v)
	}
	return Mute{Until: time.UnixMilli(ms)}, nil
}

// SetBarkMute mutes a person's bark alerts, or with the zero Mute turns them
// back on, and records the change.
func (s *Store) SetBarkMute(ctx context.Context, at time.Time, userID int64, m Mute) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	detail := "on"
	if m == (Mute{}) {
		_, err = tx.ExecContext(ctx, "DELETE FROM user_setting WHERE user_id = ? AND key = ?", userID, muteKey)
	} else {
		value, _ := json.Marshal(m.Until.UnixMilli())
		detail = "muted until " + m.Until.UTC().Format(time.RFC3339)
		if m.Forever {
			value, detail = []byte("true"), "muted until turned back on"
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO user_setting (user_id, key, value, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (user_id, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			userID, muteKey, string(value), at.UnixMilli())
	}
	if err != nil {
		return err
	}
	if err := addEvent(ctx, tx, at, userID, "bark_alerts", detail); err != nil {
		return err
	}
	return tx.Commit()
}

func mutedUsers(ctx context.Context, tx *sql.Tx, now time.Time) (map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT user_id FROM user_setting WHERE key = ?
			AND (value = 'true' OR (json_type(value) = 'integer' AND CAST(value AS INTEGER) > ?))`,
		muteKey, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// SoundEpisode is a sound episode as the event pages show it.
type SoundEpisode struct {
	ID                 int64
	Camera             string // the camera's key
	Room               string
	Kind               string // bark, whine, or howl
	Start              time.Time
	End                time.Time // zero while it goes on
	Detections         int64
	PeakDBFS, MeanDBFS *float64
	Alert              *Alert // nil when none
}

// Alert is an alert with its deliveries.
type Alert struct {
	ID          int64
	TriggeredAt time.Time
	Label       string
	Deliveries  []DeliveryRow
}

// DeliveryRow is how an alert's push to one phone went.
type DeliveryRow struct {
	ID                           int64
	UserID                       int64
	Person                       string
	Device                       string
	Status                       string
	SentAt, ReceivedAt, OpenedAt time.Time // zero if not
}

// SoundEpisodes lists the episodes that started at or after since, the
// newest first, with their alerts.
func (s *Store) SoundEpisodes(ctx context.Context, since time.Time) ([]SoundEpisode, error) {
	return s.soundEpisodes(ctx, "e.started_at >= ?", since.UnixMilli())
}

// SoundEpisodeByID returns one episode, with its alert.
func (s *Store) SoundEpisodeByID(ctx context.Context, id int64) (SoundEpisode, error) {
	eps, err := s.soundEpisodes(ctx, "e.id = ?", id)
	if err != nil {
		return SoundEpisode{}, err
	}
	if len(eps) == 0 {
		return SoundEpisode{}, ErrNotFound
	}
	return eps[0], nil
}

func (s *Store) soundEpisodes(ctx context.Context, where string, arg any) ([]SoundEpisode, error) {
	rows, err := s.r.QueryContext(ctx, `
		SELECT e.id, c.key, c.room, e.kind, e.started_at, coalesce(e.ended_at, 0), e.detections, e.peak_dbfs, e.mean_dbfs
		FROM sound_episode e JOIN camera c ON c.id = e.camera_id
		WHERE `+where+` ORDER BY e.started_at DESC, e.id DESC`, arg)
	if err != nil {
		return nil, err
	}
	var out []SoundEpisode
	index := map[int64]int{}
	for rows.Next() {
		var e SoundEpisode
		var start, end int64
		if err := rows.Scan(&e.ID, &e.Camera, &e.Room, &e.Kind, &start, &end, &e.Detections, &e.PeakDBFS, &e.MeanDBFS); err != nil {
			rows.Close()
			return nil, err
		}
		e.Start = time.UnixMilli(start)
		if end != 0 {
			e.End = time.UnixMilli(end)
		}
		index[e.ID] = len(out)
		out = append(out, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	// Each episode's first alert, and its deliveries.
	rows, err = s.r.QueryContext(ctx, `
		SELECT a.id, a.sound_episode_id, a.triggered_at, a.label,
			coalesce(d.id, 0), coalesce(d.user_id, 0), coalesce(u.display_name, ''), coalesce(ls.device, ''),
			coalesce(d.status, ''), coalesce(d.sent_at, 0), coalesce(d.received_at, 0), coalesce(d.opened_at, 0)
		FROM alert a JOIN sound_episode e ON e.id = a.sound_episode_id
		LEFT JOIN alert_delivery d ON d.alert_id = a.id
		LEFT JOIN user u ON u.id = d.user_id
		LEFT JOIN push_subscription p ON p.id = d.subscription_id
		LEFT JOIN login_session ls ON ls.id = p.login_session_id
		WHERE `+where+` ORDER BY a.id, d.id`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ms := func(v int64) time.Time {
		if v == 0 {
			return time.Time{}
		}
		return time.UnixMilli(v)
	}
	for rows.Next() {
		var a Alert
		var episode, triggered, sent, received, opened int64
		var d DeliveryRow
		if err := rows.Scan(&a.ID, &episode, &triggered, &a.Label, &d.ID, &d.UserID, &d.Person, &d.Device,
			&d.Status, &sent, &received, &opened); err != nil {
			return nil, err
		}
		e := &out[index[episode]]
		if e.Alert == nil {
			a.TriggeredAt = time.UnixMilli(triggered)
			e.Alert = &a
		}
		if e.Alert.ID != a.ID || d.ID == 0 {
			continue
		}
		d.SentAt, d.ReceivedAt, d.OpenedAt = ms(sent), ms(received), ms(opened)
		e.Alert.Deliveries = append(e.Alert.Deliveries, d)
	}
	return out, rows.Err()
}
