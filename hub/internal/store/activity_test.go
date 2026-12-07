package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWriteActivity(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	for _, key := range []string{"cam1", "cam2"} {
		if _, err := st.AddCamera(ctx, t0, Camera{Key: key, Name: key, Room: key, Stream: key, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	exec(t, st, "INSERT INTO monitoring_session (id, requested_at, started_at) VALUES (7, ?, ?)", t0.UnixMilli(), t0.UnixMilli())
	s := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	peak, mean := -20.5, -31.25
	rows := map[int64]int64{}

	// A period and an episode open and close in one batch; others stay open.
	if err := st.WriteActivity(ctx, []ActivityChange{
		{Kind: PeriodOpened, Ref: 1, At: s(0), SessionID: 7, State: "not_visible"},
		{Kind: PeriodClosed, Ref: 1, At: s(30)},
		{Kind: PeriodOpened, Ref: 2, At: s(30), SessionID: 7, State: "active", Camera: "cam2"},
		{Kind: EpisodeOpened, Ref: 3, At: s(40), SessionID: 7, Camera: "cam1", Sound: "bark", Detections: 1, PeakDBFS: &peak, MeanDBFS: &peak},
		{Kind: EpisodeOpened, Ref: 4, At: s(41), SessionID: 7, Camera: "cam2", Sound: "whine", Detections: 1},
		{Kind: EpisodeClosed, Ref: 4, At: s(41), Detections: 1},
		{Kind: OutageOpened, Ref: 5, At: s(45), SessionID: 7, Camera: "cam1", Cause: "frigate_down"},
	}, rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[2] == 0 || rows[3] == 0 || rows[5] == 0 {
		t.Fatalf("open rows %v, want refs 2, 3, and 5", rows)
	}
	// The rest closes in a later batch.
	if err := st.WriteActivity(ctx, []ActivityChange{
		{Kind: EpisodeClosed, Ref: 3, At: s(52), Detections: 12, PeakDBFS: &peak, MeanDBFS: &mean},
		{Kind: PeriodClosed, Ref: 2, At: s(60)},
		{Kind: OutageClosed, Ref: 5, At: s(58)},
	}, rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("rows %v after closing everything", rows)
	}

	got := strings.Join(st.rowsAsText(t, `
		SELECT session_id || ' ' || track || ' ' || state || ' ' || ifnull(c.key, '-') || ' ' || started_at || ' ' || ifnull(ended_at, 'open')
		FROM state_period p LEFT JOIN camera c ON c.id = p.camera_id ORDER BY p.id`), "; ")
	want := strings.Join([]string{
		"7 activity not_visible - " + ms(s(0)) + " " + ms(s(30)),
		"7 activity active cam2 " + ms(s(30)) + " " + ms(s(60)),
	}, "; ")
	if got != want {
		t.Errorf("periods:\n  %s\nwant\n  %s", got, want)
	}
	got = strings.Join(st.rowsAsText(t, `
		SELECT c.key || ' ' || session_id || ' ' || kind || ' ' || started_at || ' ' || ended_at || ' ' || detections || ' ' ||
			ifnull(peak_dbfs, '-') || ' ' || ifnull(mean_dbfs, '-') || ' ' || ifnull(first_event_id, '-')
		FROM sound_episode e JOIN camera c ON c.id = e.camera_id ORDER BY e.id`), "; ")
	want = strings.Join([]string{
		"cam1 7 bark " + ms(s(40)) + " " + ms(s(52)) + " 12 -20.5 -31.25 -",
		"cam2 7 whine " + ms(s(41)) + " " + ms(s(41)) + " 1 - - -",
	}, "; ")
	if got != want {
		t.Errorf("episodes:\n  %s\nwant\n  %s", got, want)
	}
	got = strings.Join(st.rowsAsText(t, `
		SELECT c.key || ' ' || session_id || ' ' || cause || ' ' || started_at || ' ' || ended_at
		FROM camera_outage o JOIN camera c ON c.id = o.camera_id`), "; ")
	if want := "cam1 7 frigate_down " + ms(s(45)) + " " + ms(s(58)); got != want {
		t.Errorf("outages:\n  %s\nwant\n  %s", got, want)
	}

	// A failing batch writes nothing and leaves rows as they were.
	rows = map[int64]int64{}
	err := st.WriteActivity(ctx, []ActivityChange{
		{Kind: PeriodOpened, Ref: 5, At: s(70), State: "resting", Camera: "cam1"},
		{Kind: PeriodClosed, Ref: 99, At: s(80)},
	}, rows)
	if err == nil || len(rows) != 0 || count(t, st, "SELECT count(*) FROM state_period") != 2 {
		t.Errorf("failed batch: %v, rows %v", err, rows)
	}
	// So does an episode on a camera the registry doesn't have.
	if err := st.WriteActivity(ctx, []ActivityChange{
		{Kind: EpisodeOpened, Ref: 6, At: s(70), Camera: "cam9", Sound: "bark", Detections: 1},
	}, rows); err == nil || len(rows) != 0 {
		t.Errorf("an unknown camera's episode: %v, rows %v", err, rows)
	}
}

func TestCloseOpenActivity(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	if _, err := st.AddCamera(ctx, t0, Camera{Key: "cam1", Name: "c", Room: "r", Stream: "cam1", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	s := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	rows := map[int64]int64{}
	if err := st.WriteActivity(ctx, []ActivityChange{
		{Kind: PeriodOpened, Ref: 1, At: s(0), State: "resting", Camera: "cam1"},
		{Kind: EpisodeOpened, Ref: 2, At: s(100), Camera: "cam1", Sound: "howl", Detections: 1},
		{Kind: PeriodClosed, Ref: 1, At: s(200)},
		{Kind: PeriodOpened, Ref: 3, At: s(200), State: "active", Camera: "cam1"},
		{Kind: OutageOpened, Ref: 4, At: s(120), Camera: "cam1", Cause: "offline"},
	}, rows); err != nil {
		t.Fatal(err)
	}
	// The hub's last host sample is at 150, before the open period began.
	if err := st.AddHealthSamples(ctx, []HealthSample{{At: s(150)}, {At: s(170), CameraID: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := st.CloseOpenActivity(ctx, s(1000)); err != nil {
		t.Fatal(err)
	}
	if got := st.rowsAsText(t, "SELECT ended_at FROM state_period ORDER BY id"); strings.Join(got, " ") != ms(s(200))+" "+ms(s(200)) {
		t.Errorf("periods end %v, want both at 200 s", got)
	}
	if got := st.rowsAsText(t, "SELECT ended_at FROM sound_episode"); strings.Join(got, " ") != ms(s(150)) {
		t.Errorf("episode ends %v, want at the last host sample", got)
	}
	if got := st.rowsAsText(t, "SELECT at || ' ' || detail FROM system_event WHERE kind = 'activity_closed'"); strings.Join(got, "") != ms(s(1000))+" periods 1, episodes 1, outages 1" {
		t.Errorf("event %v", got)
	}
	// With nothing open, nothing changes and nothing is recorded.
	if err := st.CloseOpenActivity(ctx, s(2000)); err != nil || count(t, st, "SELECT count(*) FROM system_event WHERE kind = 'activity_closed'") != 1 {
		t.Errorf("second close: %v", err)
	}
}

func ms(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

func (st *Store) rowsAsText(t *testing.T, q string) []string {
	t.Helper()
	rows, err := st.w.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}
