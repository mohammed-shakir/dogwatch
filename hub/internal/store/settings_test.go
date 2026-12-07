package store

import (
	"context"
	"testing"
)

func TestSettings(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()

	set, err := st.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int64{"raw_keep_days": 30, "raw_max_mb": 2048, "detail_keep_days": 90,
		"db_max_mb": 1024, "backup_nights": 3, "disk_warn_pct": 80,
		"rest_after_s": 180, "wake_after_s": 30, "hidden_after_s": 30, "sound_gap_s": 10} {
		if got := set.Get(key); got != want {
			t.Errorf("default %s = %d, want %d", key, got, want)
		}
	}

	if err := st.SetSetting(ctx, t0, "backup_nights", 5, 0); err != nil {
		t.Fatal(err)
	}
	if set, _ = st.Settings(ctx); set.Get("backup_nights") != 5 {
		t.Errorf("backup_nights = %d after setting 5", set.Get("backup_nights"))
	}
	if n := count(t, st, "SELECT count(*) FROM system_event WHERE kind = 'setting' AND detail = 'backup_nights=5' AND user_id IS NULL"); n != 1 {
		t.Error("the change was not recorded")
	}

	if err := st.SetSetting(ctx, t0, "no_such_setting", 1, 0); err == nil {
		t.Error("an unknown setting was accepted")
	}
	if err := st.SetSetting(ctx, t0, "disk_warn_pct", 100, 0); err == nil {
		t.Error("an out-of-range value was accepted")
	}

	// A value left by a newer hub version is ignored.
	exec(t, st, "INSERT INTO setting (key, value, updated_at) VALUES ('from_the_future', '1', 0)")
	if _, err := st.Settings(ctx); err != nil {
		t.Errorf("an unknown stored setting broke loading: %v", err)
	}

	defer func() {
		if recover() == nil {
			t.Error("Get of an unknown key did not panic")
		}
	}()
	set.Get("typo")
}
