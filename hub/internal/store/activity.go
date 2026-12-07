package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type ActivityKind int

const (
	PeriodOpened ActivityKind = iota + 1
	PeriodClosed
	EpisodeOpened
	EpisodeClosed
	OutageOpened
	OutageClosed
)

// ActivityChange is one of the engine's changes. Ref is the engine's number
// for the period, episode, or camera outage, which matches a close to its
// open.
type ActivityChange struct {
	Kind       ActivityKind
	Ref        int64
	At         time.Time
	SessionID  int64  // 0: none
	Camera     string // the camera's key; empty for none
	State      string // PeriodOpened: an activity state
	Sound      string // EpisodeOpened: bark, whine, or howl
	Cause      string // OutageOpened: offline, frigate_down, or mqtt_down
	Detections int64
	PeakDBFS   *float64
	MeanDBFS   *float64
}

// WriteActivity stores the engine's changes in one transaction. rows maps the
// Ref of each open period and episode to its row: once the transaction
// commits, WriteActivity adds the rows it opened and removes the ones it
// closed.
func (s *Store) WriteActivity(ctx context.Context, changes []ActivityChange, rows map[int64]int64) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	opened := map[int64]int64{}
	var closed []int64
	row := func(ref int64) (int64, error) {
		if id, ok := opened[ref]; ok {
			return id, nil
		}
		if id, ok := rows[ref]; ok {
			return id, nil
		}
		return 0, fmt.Errorf("closing %d, which isn't open", ref)
	}
	for _, c := range changes {
		session := sql.NullInt64{Int64: c.SessionID, Valid: c.SessionID != 0}
		var res sql.Result
		switch c.Kind {
		case PeriodOpened:
			res, err = tx.ExecContext(ctx, `
				INSERT INTO state_period (session_id, track, state, camera_id, started_at)
				VALUES (?, 'activity', ?, (SELECT id FROM camera WHERE key = ?), ?)`,
				session, c.State, c.Camera, c.At.UnixMilli())
		case EpisodeOpened:
			res, err = tx.ExecContext(ctx, `
				INSERT INTO sound_episode (camera_id, session_id, kind, started_at, detections, peak_dbfs, mean_dbfs)
				VALUES ((SELECT id FROM camera WHERE key = ?), ?, ?, ?, ?, ?, ?)`,
				c.Camera, session, c.Sound, c.At.UnixMilli(), c.Detections, c.PeakDBFS, c.MeanDBFS)
		case OutageOpened:
			res, err = tx.ExecContext(ctx, `
				INSERT INTO camera_outage (camera_id, session_id, started_at, cause)
				VALUES ((SELECT id FROM camera WHERE key = ?), ?, ?, ?)`,
				c.Camera, session, c.At.UnixMilli(), c.Cause)
		case PeriodClosed, EpisodeClosed, OutageClosed:
			var id int64
			if id, err = row(c.Ref); err != nil {
				return err
			}
			switch c.Kind {
			case PeriodClosed:
				_, err = tx.ExecContext(ctx, "UPDATE state_period SET ended_at = ? WHERE id = ?", c.At.UnixMilli(), id)
			case OutageClosed:
				_, err = tx.ExecContext(ctx, "UPDATE camera_outage SET ended_at = ? WHERE id = ?", c.At.UnixMilli(), id)
			default:
				_, err = tx.ExecContext(ctx, `
					UPDATE sound_episode SET ended_at = ?, detections = ?, peak_dbfs = ?, mean_dbfs = ? WHERE id = ?`,
					c.At.UnixMilli(), c.Detections, c.PeakDBFS, c.MeanDBFS, id)
			}
			closed = append(closed, c.Ref)
		default:
			err = fmt.Errorf("unknown change %d", c.Kind)
		}
		if err != nil {
			return err
		}
		if res != nil {
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			opened[c.Ref] = id
			// An alert decided before the engine started its episode.
			if c.Kind == EpisodeOpened {
				if _, err := tx.ExecContext(ctx, `
					UPDATE alert SET sound_episode_id = ? WHERE sound_episode_id IS NULL AND kind = ?
						AND camera_id = (SELECT id FROM camera WHERE key = ?) AND triggered_at >= ?`,
					id, c.Sound, c.Camera, c.At.UnixMilli()); err != nil {
					return err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for ref, id := range opened {
		rows[ref] = id
	}
	for _, ref := range closed {
		delete(rows, ref)
	}
	return nil
}

// CloseOpenActivity ends the periods, episodes, and outages left open by a
// hub that stopped without closing them. They end at the hub's last health sample,
// which it writes every minute, and never before they began. It records how
// many it closed.
func (s *Store) CloseOpenActivity(ctx context.Context, at time.Time) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n [3]int64
	for i, table := range []string{"state_period", "sound_episode", "camera_outage"} {
		res, err := tx.ExecContext(ctx, `
			UPDATE `+table+` SET ended_at = max(started_at,
				coalesce((SELECT max(at) FROM health_sample WHERE camera_id IS NULL), started_at))
			WHERE ended_at IS NULL`)
		if err != nil {
			return err
		}
		if n[i], err = res.RowsAffected(); err != nil {
			return err
		}
	}
	if n[0]+n[1]+n[2] > 0 {
		if err := addEvent(ctx, tx, at, 0, "activity_closed", fmt.Sprintf("periods %d, episodes %d, outages %d", n[0], n[1], n[2])); err != nil {
			return err
		}
	}
	return tx.Commit()
}
