package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func at(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

// alertFixture is two people: alice with a phone and a laptop, bob with a
// phone; and two cameras.
type alertFixture struct {
	st                   *Store
	alice, bob           int64
	alicePhone, aliceLap int64 // push addresses
	bobPhone             int64
	rows                 map[int64]int64
	cam1, cam2           Camera
}

func newAlertFixture(t *testing.T) *alertFixture {
	t.Helper()
	ctx := context.Background()
	f := &alertFixture{st: openTest(t), rows: map[int64]int64{}}
	st := f.st
	f.alice, _ = st.CreateUser(ctx, t0, "alice", "Alice", "$argon2id$a")
	f.bob, _ = st.CreateUser(ctx, t0, "bob", "Bob", "$argon2id$b")
	expires := t0.Add(90 * 24 * time.Hour)
	s1, _ := st.CreateSession(ctx, t0, f.alice, hash32(1), "iPhone app", expires)
	s2, _ := st.CreateSession(ctx, t0, f.alice, hash32(2), "Laptop", expires)
	s3, _ := st.CreateSession(ctx, t0, f.bob, hash32(3), "Android app", expires)
	var err error
	for _, p := range []struct {
		out     *int64
		user    int64
		session int64
	}{{&f.alicePhone, f.alice, s1}, {&f.aliceLap, f.alice, s2}, {&f.bobPhone, f.bob, s3}} {
		if *p.out, err = st.SavePush(ctx, t0, p.user, p.session, fmt.Sprintf("https://push.example/%d", p.session), "k", "a"); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []*Camera{&f.cam1, &f.cam2} {
		key := fmt.Sprintf("cam%d", i+1)
		if *c, err = st.AddCamera(ctx, t0, Camera{Key: key, Name: key, Room: "Room " + key, Stream: key, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *alertFixture) episode(t *testing.T, ref int64, cam, kind string, start float64) int64 {
	t.Helper()
	err := f.st.WriteActivity(context.Background(), []ActivityChange{{Kind: EpisodeOpened, Ref: ref, At: at(start), Camera: cam, Sound: kind, Detections: 1}}, f.rows)
	if err != nil {
		t.Fatal(err)
	}
	return f.rows[ref]
}

func (f *alertFixture) end(t *testing.T, ref int64, end float64, n int64) {
	t.Helper()
	if err := f.st.WriteActivity(context.Background(), []ActivityChange{{Kind: EpisodeClosed, Ref: ref, At: at(end), Detections: n}}, f.rows); err != nil {
		t.Fatal(err)
	}
}

func (f *alertFixture) alert(t *testing.T, cam string, runStart, trig float64, cooldown bool) AddedAlert {
	t.Helper()
	a, err := f.st.AddAlert(context.Background(), NewAlert{Kind: "bark", Camera: cam, Rule: "bark", Label: "Barking in Room " + cam,
		TriggeredAt: at(trig), RunStart: at(runStart), DecidedAt: at(trig + 0.1), Cooldown: cooldown})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f *alertFixture) statuses(t *testing.T, alert int64) []string {
	t.Helper()
	rows, err := f.st.r.Query("SELECT u.username, d.subscription_id, d.status FROM alert_delivery d JOIN user u ON u.id = d.user_id WHERE alert_id = ? ORDER BY d.id", alert)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var user, status string
		var sub int64
		rows.Scan(&user, &sub, &status)
		out = append(out, fmt.Sprintf("%s/%d %s", user, sub, status))
	}
	return out
}

func (f *alertFixture) linked(t *testing.T, alert int64) int64 {
	t.Helper()
	var ep *int64
	if err := f.st.r.QueryRow("SELECT sound_episode_id FROM alert WHERE id = ?", alert).Scan(&ep); err != nil {
		t.Fatal(err)
	}
	if ep == nil {
		return 0
	}
	return *ep
}

func TestAddAlertDeliveries(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	a := f.alert(t, "cam1", 10, 12, false)
	if a.CameraID != f.cam1.ID || len(a.Queued) != 3 {
		t.Fatalf("added %+v", a)
	}
	if got := []int64{a.Queued[0].Address.ID, a.Queued[1].Address.ID, a.Queued[2].Address.ID}; !slices.Equal(got, []int64{f.alicePhone, f.aliceLap, f.bobPhone}) {
		t.Errorf("queued to %v", got)
	}
	want := []string{fmt.Sprintf("alice/%d queued", f.alicePhone), fmt.Sprintf("alice/%d queued", f.aliceLap), fmt.Sprintf("bob/%d queued", f.bobPhone)}
	if got := f.statuses(t, a.ID); !slices.Equal(got, want) {
		t.Errorf("statuses %q", got)
	}

	// A cooldown alert is recorded for every phone, and queued for none.
	c := f.alert(t, "cam2", 20, 22, true)
	if len(c.Queued) != 0 {
		t.Errorf("cooldown queued %d", len(c.Queued))
	}
	if got := f.statuses(t, c.ID); len(got) != 3 || got[0] != fmt.Sprintf("alice/%d cooldown", f.alicePhone) {
		t.Errorf("cooldown statuses %q", got)
	}

	// Alice mutes for an hour: both her phones are muted, bob's isn't.
	if err := f.st.SetBarkMute(ctx, at(30), f.alice, Mute{Until: at(30 + 3600)}); err != nil {
		t.Fatal(err)
	}
	m := f.alert(t, "cam1", 40, 42, false)
	if len(m.Queued) != 1 || m.Queued[0].Address.ID != f.bobPhone {
		t.Errorf("muted: queued %+v", m.Queued)
	}
	if got := f.statuses(t, m.ID); got[0] != fmt.Sprintf("alice/%d muted", f.alicePhone) || got[1] != fmt.Sprintf("alice/%d muted", f.aliceLap) {
		t.Errorf("muted statuses %q", got)
	}
	// After the hour, her alerts come again.
	if a := f.alert(t, "cam1", 3640, 3642, false); len(a.Queued) != 3 {
		t.Errorf("after the mute: %d queued", len(a.Queued))
	}
	// Until she turns them back on.
	f.st.SetBarkMute(ctx, at(3700), f.alice, Mute{Forever: true})
	if a := f.alert(t, "cam1", 99000, 99002, false); len(a.Queued) != 1 {
		t.Errorf("muted until on: %d queued", len(a.Queued))
	}
	f.st.SetBarkMute(ctx, at(99100), f.alice, Mute{})
	if a := f.alert(t, "cam1", 99200, 99202, false); len(a.Queued) != 3 {
		t.Errorf("back on: %d queued", len(a.Queued))
	}
}

func TestBarkMute(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	if m, err := f.st.BarkMute(ctx, f.alice); err != nil || m != (Mute{}) || m.Active(t0) {
		t.Errorf("unset: %+v %v", m, err)
	}
	f.st.SetBarkMute(ctx, at(0), f.alice, Mute{Until: at(3600)})
	m, _ := f.st.BarkMute(ctx, f.alice)
	if !m.Until.Equal(at(3600)) || !m.Active(at(3599)) || m.Active(at(3600)) {
		t.Errorf("an hour: %+v", m)
	}
	f.st.SetBarkMute(ctx, at(10), f.alice, Mute{Forever: true})
	if m, _ := f.st.BarkMute(ctx, f.alice); !m.Forever || !m.Active(at(1e9)) {
		t.Errorf("forever: %+v", m)
	}
	if m, _ := f.st.BarkMute(ctx, f.bob); m.Active(t0) {
		t.Errorf("bob is muted too: %+v", m)
	}
	f.st.SetBarkMute(ctx, at(20), f.alice, Mute{})
	if m, _ := f.st.BarkMute(ctx, f.alice); m.Active(t0) {
		t.Errorf("back on: %+v", m)
	}
	var n int
	f.st.r.QueryRow("SELECT count(*) FROM system_event WHERE kind = 'bark_alerts' AND user_id = ?", f.alice).Scan(&n)
	if n != 3 {
		t.Errorf("%d bark_alerts events, want 3", n)
	}
}

// An alert links to its episode whichever is recorded first, never to the
// episode before on the same camera, nor to another camera's or sound's.
func TestAlertLinksToItsEpisode(t *testing.T) {
	f := newAlertFixture(t)
	// The usual order: the alert, 3 s before the engine starts the episode.
	a1 := f.alert(t, "cam1", 10, 12, false)
	f.episode(t, 1, "cam2", "bark", 10)
	f.episode(t, 2, "cam1", "whine", 10)
	if f.linked(t, a1.ID) != 0 {
		t.Fatal("linked to another camera's or sound's episode")
	}
	ep1 := f.episode(t, 3, "cam1", "bark", 10)
	if got := f.linked(t, a1.ID); got != ep1 {
		t.Errorf("alert 1 linked to %d, want %d", got, ep1)
	}
	// Barks far apart: the episode starts before its alert.
	ep2 := f.episode(t, 4, "cam1", "bark", 100)
	a2 := f.alert(t, "cam1", 100, 118, false)
	if got := f.linked(t, a2.ID); got != ep2 {
		t.Errorf("alert 2 linked to %d, want %d", got, ep2)
	}
	// A new run's alert while the last episode is still open in the
	// database: it waits for its own.
	a3 := f.alert(t, "cam1", 130, 132, true)
	if got := f.linked(t, a3.ID); got != 0 {
		t.Errorf("alert 3 linked to %d before its episode", got)
	}
	f.end(t, 4, 120, 4)
	ep3 := f.episode(t, 5, "cam1", "bark", 130)
	if got := f.linked(t, a3.ID); got != ep3 {
		t.Errorf("alert 3 linked to %d, want %d", got, ep3)
	}
	if got := f.linked(t, a2.ID); got != ep2 {
		t.Errorf("alert 2 moved to %d", got)
	}
}

// Pushes a stopped hub left queued fail as it starts again; the others keep
// their status.
func TestFailQueuedDeliveries(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	a := f.alert(t, "cam1", 10, 12, false)
	f.st.DeliveryResult(ctx, a.Queued[0].ID, at(13), "sent", 201)
	if err := f.st.FailQueuedDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"alice/1 sent", "alice/2 failed", "bob/3 failed"}
	if got := f.statuses(t, a.ID); !slices.Equal(got, want) {
		t.Errorf("deliveries %q, want %q", got, want)
	}
}

func TestDeliveryResultsAndOpening(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	ep := f.episode(t, 1, "cam1", "bark", 10)
	a := f.alert(t, "cam1", 10, 12, false)
	q := a.Queued
	f.st.DeliveryResult(ctx, q[0].ID, at(13), "sent", 201)
	f.st.DeliveryResult(ctx, q[1].ID, at(14), "gone", 410)
	f.st.DeliveryResult(ctx, q[2].ID, at(15), "failed", 0)

	// Only the delivery's own person can report it arrived; the first
	// report counts.
	if err := f.st.DeliveryReceived(ctx, at(16), f.bob, q[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob reporting alice's: %v", err)
	}
	if err := f.st.DeliveryReceived(ctx, at(16), f.alice, q[0].ID); err != nil {
		t.Fatal(err)
	}
	f.st.DeliveryReceived(ctx, at(30), f.alice, q[0].ID)
	if err := f.st.DeliveryReceived(ctx, at(16), f.alice, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown delivery: %v", err)
	}

	// Opening marks only the opener's deliveries, once.
	if got, err := f.st.OpenAlert(ctx, at(20), f.alice, a.ID); err != nil || got.Episode != ep ||
		!got.TriggeredAt.Equal(at(12)) || got.Label != "Barking in Room cam1" {
		t.Fatalf("open: %+v %v", got, err)
	}
	f.st.OpenAlert(ctx, at(40), f.alice, a.ID)
	if _, err := f.st.OpenAlert(ctx, at(20), f.alice, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown alert: %v", err)
	}

	got, err := f.st.SoundEpisodeByID(ctx, ep)
	if err != nil || got.Alert == nil {
		t.Fatalf("%+v %v", got, err)
	}
	var lines []string
	for _, d := range got.Alert.Deliveries {
		lines = append(lines, fmt.Sprintf("%s %s %s sent=%v received=%v opened=%v", d.Person, d.Device, d.Status,
			secs(d.SentAt), secs(d.ReceivedAt), secs(d.OpenedAt)))
	}
	want := []string{
		"Alice iPhone app sent sent=13 received=16 opened=20",
		"Alice Laptop gone sent=- received=- opened=20",
		"Bob Android app failed sent=- received=- opened=-",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("deliveries\n%q\nwant\n%q", lines, want)
	}
	if got.Alert.Label != "Barking in Room cam1" || !got.Alert.TriggeredAt.Equal(at(12)) {
		t.Errorf("alert %+v", got.Alert)
	}
}

func secs(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return fmt.Sprintf("%g", t.Sub(t0).Seconds())
}

func TestSoundEpisodes(t *testing.T) {
	f := newAlertFixture(t)
	ctx := context.Background()
	f.episode(t, 1, "cam1", "bark", -4*24*3600)
	e2 := f.episode(t, 2, "cam1", "bark", 10)
	f.end(t, 2, 20, 8)
	e3 := f.episode(t, 3, "cam2", "whine", 30)
	a := f.alert(t, "cam1", 10, 12, false)
	eps, err := f.st.SoundEpisodes(ctx, at(-3*24*3600))
	if err != nil {
		t.Fatal(err)
	}
	if len(eps) != 2 || eps[0].ID != e3 || eps[1].ID != e2 {
		t.Fatalf("episodes %+v", eps)
	}
	if e := eps[1]; e.Room != "Room cam1" || e.Camera != "cam1" || e.Kind != "bark" || !e.End.Equal(at(20)) || e.Detections != 8 ||
		e.Alert == nil || e.Alert.ID != a.ID || len(e.Alert.Deliveries) != 3 {
		t.Errorf("bark %+v", e)
	}
	if e := eps[0]; !e.End.IsZero() || e.Alert != nil {
		t.Errorf("whine %+v", e)
	}
	if _, err := f.st.SoundEpisodeByID(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}
