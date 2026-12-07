package app

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

// addPhone adds a person with one phone that has notifications on, and
// returns the person and the phone's push address.
func addPhone(t *testing.T, st *store.Store, name string) (user, addr int64) {
	t.Helper()
	ctx := context.Background()
	user, err := st.CreateUser(ctx, t0, name, "Name of "+name, "$argon2id$x")
	if err != nil {
		t.Fatal(err)
	}
	var token [32]byte
	copy(token[:], name)
	session, err := st.CreateSession(ctx, t0, user, token[:], name+"'s phone", t0.Add(1000*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if addr, err = st.SavePush(ctx, t0, user, session, "https://push.example/"+name, testP256dh, testAuth); err != nil {
		t.Fatal(err)
	}
	return user, addr
}

// sentPush is a push the fake push service took, and when.
type sentPush struct {
	at   time.Time
	to   string
	m    push.Message
	resp push.Result
}

type fakeSender struct {
	mu     sync.Mutex
	sent   []sentPush
	answer func(endpoint string) push.Result // nil: accepted
}

func (f *fakeSender) send(_ context.Context, a push.Address, m push.Message) push.Result {
	r := push.Result{Status: 201}
	if f.answer != nil {
		r = f.answer(a.Endpoint)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentPush{time.Now(), a.Endpoint, m, r})
	return r
}

func (f *fakeSender) pushes() []sentPush {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// barkRun is a running activity loop with bark alerts, in a synctest
// bubble.
type barkRun struct {
	t      *testing.T
	st     *store.Store
	dir    string
	a      *activity
	fake   *fakeSender
	cancel context.CancelFunc
	mu     sync.Mutex
	snaps  []store.SoundEpisode
}

func newBarkRun(t *testing.T, people ...string) *barkRun {
	st, dir := newActivityStore(t, "cam1", "cam2")
	r := &barkRun{t: t, st: st, dir: dir, a: newActivity(st), fake: &fakeSender{}}
	for _, p := range people {
		addPhone(t, st, p)
	}
	r.a.alerts = newBarkAlerts(st, nil)
	r.a.alerts.send = r.fake.send
	r.a.snap = func(ep store.SoundEpisode) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.snaps = append(r.snaps, ep)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go r.a.run(ctx)
	go r.a.alerts.run(ctx)
	t.Cleanup(func() { cancel(); synctest.Wait() })
	return r
}

func (r *barkRun) begin() {
	r.a.begin(context.Background(), time.Now(), 0, []string{"cam1", "cam2"}, nil)
}
func (r *barkRun) end() { r.a.end(context.Background(), time.Now()) }

// bark sends a detection as ingest does, stamped with Frigate's time a
// little before it arrives.
func (r *barkRun) bark(cam string) {
	r.a.inputs <- engine.Input{Kind: engine.SoundHeard, At: time.Now().Add(-200 * time.Millisecond), Camera: cam, Sound: engine.Bark}
}

// barks sends n detections a second apart, the first now.
func (r *barkRun) barks(cam string, n int) {
	for i := range n {
		if i > 0 {
			time.Sleep(time.Second)
		}
		r.bark(cam)
	}
}

func (r *barkRun) alerts() []string {
	return queryDir(r.t, r.dir, fmt.Sprintf(`
		SELECT format('%%s %%s at %%gs, episode %%s', a.kind, c.key, (a.triggered_at - %d) / 1000.0, ifnull(a.sound_episode_id, '-'))
		FROM alert a JOIN camera c ON c.id = a.camera_id ORDER BY a.id`, bubbleStart.UnixMilli()))
}

// The push goes out as the third second of barking arrives, without waiting
// for the engine's reorder window; the alert links to its episode once the
// engine starts it, and the episode's snapshot is asked for then.
func TestBarkAlertGoesOutOnArrival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newBarkRun(t, "alice")
		r.begin()
		time.Sleep(10 * time.Second)
		r.barks("cam1", 6)
		time.Sleep(30 * time.Second)
		synctest.Wait()

		sent := r.fake.pushes()
		if len(sent) != 1 {
			t.Fatalf("%d pushes", len(sent))
		}
		if got := secs(sent[0].at); got != "12s" {
			t.Errorf("pushed at %s, want 12s: as the third bark arrived", got)
		}
		m := sent[0].m
		want := push.Message{Title: "dogwatch", Body: "Barking in Room cam1", URL: "/alerts/1", Tag: "bark-1", Topic: "c1",
			Receipt: "/deliveries/1/received"}
		if m != want {
			t.Errorf("push %+v\nwant %+v", m, want)
		}
		if got := r.alerts(); !slices.Equal(got, []string{"bark cam1 at 11.8s, episode 1"}) {
			t.Errorf("alerts %q", got)
		}
		if got := queryDir(t, r.dir, "SELECT format('%s %s', status, sent_at IS NOT NULL) FROM alert_delivery"); !slices.Equal(got, []string{"sent 1"}) {
			t.Errorf("deliveries %q", got)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.snaps) != 1 || r.snaps[0].ID != 1 || r.snaps[0].Camera != "cam1" || secs(r.snaps[0].Start) != "9.8s" {
			t.Errorf("snapshots %+v", r.snaps)
		}
	})
}

// Once monitoring is off, barking alerts nothing; a new session starts
// without the old run or cooldown.
func TestBarkAlertsStopWithMonitoring(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newBarkRun(t, "alice")
		r.begin()
		time.Sleep(time.Second)
		r.barks("cam1", 2)
		r.end()
		time.Sleep(time.Second)
		r.barks("cam1", 5)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if n := len(r.fake.pushes()); n != 0 {
			t.Fatalf("%d pushes while off", n)
		}
		r.begin()
		time.Sleep(time.Second)
		r.barks("cam1", 3)
		time.Sleep(time.Second)
		synctest.Wait()
		if n := len(r.fake.pushes()); n != 1 {
			t.Errorf("%d pushes in the new session, want 1", n)
		}
	})
}

// A person who muted bark alerts gets none; the other still does. A bark on
// another camera within the cooldown is recorded, not pushed.
func TestBarkAlertMutesAndCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newBarkRun(t, "alice", "bob")
		alice, _, _ := r.st.UserByName(context.Background(), "alice")
		if err := r.st.SetBarkMute(context.Background(), time.Now(), alice.ID, store.Mute{Until: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		r.begin()
		time.Sleep(time.Second)
		r.barks("cam1", 3)
		time.Sleep(20 * time.Second)
		r.barks("cam2", 3)
		time.Sleep(20 * time.Second)
		synctest.Wait()
		sent := r.fake.pushes()
		if len(sent) != 1 || sent[0].to != "https://push.example/bob" {
			t.Fatalf("pushes %+v", sent)
		}
		got := queryDir(t, r.dir, `SELECT format('%s %s %s', d.alert_id, u.username, d.status)
			FROM alert_delivery d JOIN user u ON u.id = d.user_id ORDER BY d.id`)
		want := []string{"1 alice muted", "1 bob sent", "2 alice cooldown", "2 bob cooldown"}
		if !slices.Equal(got, want) {
			t.Errorf("deliveries %q, want %q", got, want)
		}
	})
}

// How each push went is recorded; a phone that dropped its subscription is
// turned off.
func TestBarkAlertPushResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newBarkRun(t, "alice", "bob", "carol")
		r.fake.answer = func(endpoint string) push.Result {
			switch endpoint {
			case "https://push.example/bob":
				return push.Result{Status: 410, Err: fmt.Errorf("gone")}
			case "https://push.example/carol":
				return push.Result{Status: 400, Err: fmt.Errorf("bad")}
			}
			return push.Result{Status: 201}
		}
		r.begin()
		time.Sleep(time.Second)
		r.barks("cam1", 3)
		time.Sleep(time.Second)
		synctest.Wait()
		got := queryDir(t, r.dir, `SELECT format('%s %s %s', u.username, d.status, ifnull(d.http_status, '-'))
			FROM alert_delivery d JOIN user u ON u.id = d.user_id ORDER BY d.id`)
		want := []string{"alice sent 201", "bob gone 410", "carol failed 400"}
		if !slices.Equal(got, want) {
			t.Errorf("deliveries %q, want %q", got, want)
		}
		if got := queryDir(t, r.dir, "SELECT endpoint FROM push_subscription WHERE disabled_at IS NOT NULL"); !slices.Equal(got, []string{"https://push.example/bob"}) {
			t.Errorf("turned off: %q", got)
		}
	})
}

// With push off on the hub, the alert is recorded and its deliveries fail.
func TestBarkAlertWithPushOff(t *testing.T) {
	st, dir := newActivityStore(t, "cam1")
	addPhone(t, st, "alice")
	a := newActivity(st)
	a.alerts = newBarkAlerts(st, nil)
	ctx := context.Background()
	a.start(ctx, t0, 0, []string{"cam1"})
	for s := 1.0; s <= 3; s++ {
		a.heard(ctx, engine.Input{Kind: engine.SoundHeard, At: sec(s), Camera: "cam1", Sound: engine.Bark})
	}
	if got := queryDir(t, dir, "SELECT status FROM alert_delivery"); !slices.Equal(got, []string{"failed"}) {
		t.Errorf("deliveries %q", got)
	}
}
