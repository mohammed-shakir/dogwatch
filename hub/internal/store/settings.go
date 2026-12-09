package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

type settingDef struct {
	Key      string
	Default  int64
	Min, Max int64
	Unit     string
}

// settingDefs holds every setting and its default. The setting table stores
// only changed values.
var settingDefs = []settingDef{
	{"raw_keep_days", 30, 1, 365, "days"},
	{"raw_max_mb", 2048, 16, 16384, "MB"},
	{"detail_keep_days", 90, 7, 3650, "days"},
	{"db_max_mb", 1024, 16, 16384, "MB"},
	{"backup_nights", 3, 1, 30, "nights"},
	{"disk_warn_pct", 80, 50, 99, "%"},

	// The engine's thresholds. All are first guesses, to tune with the real
	// camera.
	{"rest_after_s", 180, 10, 3600, "s"}, // still this long while visible: resting
	{"wake_after_s", 30, 1, 600, "s"},    // moving this long while resting: active again
	{"hidden_after_s", 30, 1, 600, "s"},  // seen on no camera this long: not visible
	{"sound_gap_s", 10, 1, 300, "s"},     // no detection this long ends a sound episode

	// Bark alerts: barking heard this long in one run alerts, and no other
	// alert is pushed for the cooldown after it.
	{"bark_alert_s", 3, 1, 60, "s"},
	{"bark_cooldown_s", 300, 0, 3600, "s"},

	// Both phones hear of a camera without a picture this long while
	// monitoring is on.
	{"outage_notice_after_s", 120, 10, 3600, "s"},

	// Both phones are reminded daily once a camera has recorded continuously
	// this long, the activity check's test window.
	{"continuous_notice_after_h", 72, 1, 720, "h"},
}

func lookupSetting(key string) (settingDef, bool) {
	for _, d := range settingDefs {
		if d.Key == key {
			return d, true
		}
	}
	return settingDef{}, false
}

type Settings map[string]int64

// Get returns a setting's value; an unknown key is a programming error.
func (s Settings) Get(key string) int64 {
	v, ok := s[key]
	if !ok {
		panic("store: unknown setting " + key)
	}
	return v
}

// Settings returns every setting, with stored values over the defaults.
func (s *Store) Settings(ctx context.Context) (Settings, error) {
	out := Settings{}
	for _, d := range settingDefs {
		out[d.Key] = d.Default
	}
	rows, err := s.r.QueryContext(ctx, "SELECT key, value FROM setting")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		if _, ok := out[key]; !ok {
			continue // left by a newer hub version
		}
		var v int64
		if err := json.Unmarshal([]byte(value), &v); err != nil {
			return nil, fmt.Errorf("setting %s: %w", key, err)
		}
		out[key] = v
	}
	return out, rows.Err()
}

// SetSetting stores a value and records the change. by is the user's id, or 0
// for the hub itself.
func (s *Store) SetSetting(ctx context.Context, at time.Time, key string, value, by int64) error {
	d, ok := lookupSetting(key)
	if !ok {
		return fmt.Errorf("unknown setting %q", key)
	}
	if value < d.Min || value > d.Max {
		return fmt.Errorf("%s must be between %d and %d %s", key, d.Min, d.Max, d.Unit)
	}
	user := sql.NullInt64{Int64: by, Valid: by != 0}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO setting (key, value, updated_at, updated_by) VALUES (?, ?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value,
			updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
		key, strconv.FormatInt(value, 10), at.UnixMilli(), user); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO system_event (at, user_id, kind, detail) VALUES (?, ?, 'setting', ?)",
		at.UnixMilli(), user, fmt.Sprintf("%s=%d", key, value)); err != nil {
		return err
	}
	return tx.Commit()
}
