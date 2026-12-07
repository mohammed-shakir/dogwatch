package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// fakeMedia is Frigate's media API.
type fakeMedia struct {
	mu        sync.Mutex
	latest    []byte
	latestErr error
	until     time.Time // what RecordedUntil answers
	untilErr  error
	clip      []byte
	clipErr   error
	release   chan struct{} // when set, a clip waits for it
	clips     int
	windows   [][2]int64
}

func (f *fakeMedia) Latest(context.Context, string, int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.latest, f.latestErr
}

func (f *fakeMedia) RecordedUntil(context.Context, string, time.Time, time.Time) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.until, f.untilErr
}

func (f *fakeMedia) Clip(ctx context.Context, _ string, start, end int64, w io.Writer, _ int64) error {
	f.mu.Lock()
	f.clips++
	f.windows = append(f.windows, [2]int64{start, end})
	release, b, err := f.release, f.clip, f.clipErr
	f.mu.Unlock()
	w.Write(b[:len(b)/2])
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	w.Write(b[len(b)/2:])
	return err
}

type mediaTest struct {
	t     *testing.T
	m     *media
	fr    *fakeMedia
	dir   string
	clock *testClock
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) set(s float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = sec(s)
}

func newMediaTest(t *testing.T) *mediaTest {
	st, dir := newActivityStore(t, "cam1")
	fr := &fakeMedia{clip: []byte("an mp4 of the barking" + strings.Repeat(".", clipMin)), latest: []byte("a jpeg")}
	m, err := newMedia(st, fr)
	if err != nil {
		t.Fatal(err)
	}
	c := &testClock{t: t0}
	m.now = c.now
	t.Cleanup(m.wg.Wait)
	return &mediaTest{t: t, m: m, fr: fr, dir: dir, clock: c}
}

func episode(id int64, start, end float64) store.SoundEpisode {
	ep := store.SoundEpisode{ID: id, Camera: "cam1", Kind: "bark", Start: sec(start)}
	if end >= 0 {
		ep.End = sec(end)
	}
	return ep
}

// files lists every file under the data directory but the database's.
func (mt *mediaTest) files() []string {
	var out []string
	filepath.WalkDir(mt.dir, func(path string, d os.DirEntry, err error) error {
		rel, _ := filepath.Rel(mt.dir, path)
		if err == nil && !d.IsDir() && !strings.HasPrefix(rel, "hub.db") && !strings.HasPrefix(rel, "raw") {
			out = append(out, rel)
		}
		return nil
	})
	return out
}

func TestClipWindow(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start, end float64
		from, to   float64
	}{
		{"five seconds either side, in whole seconds", 10.4, 20.2, 5, 26},
		{"on the second", 10, 20, 5, 25},
		{"its first minute at most", 10, 200, 5, 75},
		{"while it goes on, to after its first minute", 10, -1, 5, 75},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from, to := clipWindow(episode(1, tc.start, tc.end))
			if !from.Equal(sec(tc.from)) || !to.Equal(sec(tc.to)) {
				t.Errorf("window %s to %s, want %gs to %gs", secs2(from), secs2(to), tc.from, tc.to)
			}
		})
	}
}

func secs2(t time.Time) string { return t.Sub(t0).String() }

// The clip waits until Frigate has recorded all of it, is fetched once
// however many ask, read whole into a temporary file in the cache, and
// served from there.
func TestClipIsFetchedOnce(t *testing.T) {
	mt := newMediaTest(t)
	ctx := context.Background()
	ep := episode(7, 10, 20)
	check := func(want web.ClipStatus) {
		t.Helper()
		if got := mt.m.Clip(ctx, ep); got != want {
			t.Errorf("at %s: %v, want %v", mt.clock.now().Sub(t0), got, want)
		}
	}
	mt.clock.set(20)
	check(web.ClipWaiting) // the window ends at 25
	mt.clock.set(30)
	mt.fr.until = sec(20) // recorded only up to 20
	check(web.ClipWaiting)
	mt.fr.until = sec(30)
	mt.fr.release = make(chan struct{})
	check(web.ClipPreparing)
	check(web.ClipPreparing)
	// While it is fetched, half of it is in a temporary file in the cache.
	waitFor(t, func() bool {
		temps, _ := filepath.Glob(filepath.Join(mt.dir, "clips", "fetch-*.tmp"))
		return len(temps) == 1
	})
	if _, err := mt.m.OpenClip(ep); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a clip half fetched opens: %v", err)
	}
	close(mt.fr.release)
	mt.m.wg.Wait()
	check(web.ClipReady)
	if mt.fr.clips != 1 || mt.fr.windows[0] != [2]int64{sec(5).Unix(), sec(25).Unix()} {
		t.Errorf("%d fetches, windows %v", mt.fr.clips, mt.fr.windows)
	}
	f, err := mt.m.OpenClip(ep)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if !slices.Equal(b, mt.fr.clip) {
		t.Errorf("clip %q", b)
	}
	want := []string{filepath.Join("clips", "7-946900810.mp4")}
	if got := mt.files(); !slices.Equal(got, want) {
		t.Errorf("files %q, want %q", got, want)
	}
}

// A fetch that fails leaves nothing behind, is told as failed, and is tried
// again after a minute.
func TestClipFetchFails(t *testing.T) {
	mt := newMediaTest(t)
	ctx := context.Background()
	ep := episode(7, 10, 20)
	mt.clock.set(40)
	mt.fr.until = sec(30)
	mt.fr.clipErr = frigate.ErrTooLarge
	if got := mt.m.Clip(ctx, ep); got != web.ClipPreparing {
		t.Fatalf("%v", got)
	}
	mt.m.wg.Wait()
	if got := mt.files(); len(got) != 0 {
		t.Errorf("left %q", got)
	}
	if got := mt.m.Clip(ctx, ep); got != web.ClipFailed {
		t.Errorf("after failing: %v", got)
	}
	if got := queryDir(t, mt.dir, "SELECT detail FROM system_event WHERE kind = 'clip_failed'"); len(got) != 1 || !strings.Contains(got[0], "episode 7") {
		t.Errorf("events %q", got)
	}
	// A clip too small to hold video fails the same way.
	mt.fr.clipErr = nil
	clip := mt.fr.clip
	mt.fr.clip = clip[:clipMin-1]
	mt.clock.set(101)
	if got := mt.m.Clip(ctx, ep); got != web.ClipPreparing {
		t.Errorf("a minute later: %v", got)
	}
	mt.m.wg.Wait()
	if got := mt.m.Clip(ctx, ep); got != web.ClipFailed || len(mt.files()) != 0 {
		t.Errorf("a small clip: %v, files %q", got, mt.files())
	}
	mt.fr.clip = clip
	mt.clock.set(162)
	if got := mt.m.Clip(ctx, ep); got != web.ClipPreparing {
		t.Errorf("another minute later: %v", got)
	}
	mt.m.wg.Wait()
	if got := mt.m.Clip(ctx, ep); got != web.ClipReady {
		t.Errorf("then: %v", got)
	}
}

// Two clips are fetched at a time; a third waits for one of them.
func TestClipFetchesTwoAtATime(t *testing.T) {
	mt := newMediaTest(t)
	ctx := context.Background()
	mt.clock.set(100)
	mt.fr.until = sec(100)
	mt.fr.release = make(chan struct{})
	eps := []store.SoundEpisode{episode(1, 10, 20), episode(2, 30, 40), episode(3, 50, 60)}
	for _, ep := range eps {
		if got := mt.m.Clip(ctx, ep); got != web.ClipPreparing {
			t.Errorf("episode %d: %v", ep.ID, got)
		}
	}
	mt.m.mu.Lock()
	n := len(mt.m.fetching)
	mt.m.mu.Unlock()
	if n != 2 {
		t.Errorf("%d fetches at once", n)
	}
	close(mt.fr.release)
	mt.m.wg.Wait()
	mt.m.Clip(ctx, eps[2])
	mt.m.wg.Wait()
	for _, ep := range eps {
		if got := mt.m.Clip(ctx, ep); got != web.ClipReady {
			t.Errorf("episode %d then: %v", ep.ID, got)
		}
	}
}

// Once the hub stops, no fetch starts.
func TestClipAfterStop(t *testing.T) {
	mt := newMediaTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mt.m.run(ctx)
	mt.clock.set(100)
	mt.fr.until = sec(100)
	if got := mt.m.Clip(context.Background(), episode(1, 10, 20)); got != web.ClipFailed || mt.fr.clips != 0 {
		t.Errorf("%v, %d fetches", got, mt.fr.clips)
	}
}

// Frigate that can't be asked is a failure, not a fetch; with no recording
// two minutes after the window, there is none; with part of it, the hub
// takes that part.
func TestClipWithoutRecordings(t *testing.T) {
	mt := newMediaTest(t)
	ctx := context.Background()
	mt.clock.set(40)
	mt.fr.untilErr = errors.New("no answer")
	if got := mt.m.Clip(ctx, episode(1, 10, 20)); got != web.ClipFailed {
		t.Errorf("Frigate not answering: %v", got)
	}
	mt.fr.untilErr = nil
	if got := mt.m.Clip(ctx, episode(1, 10, 20)); got != web.ClipWaiting {
		t.Errorf("nothing recorded yet: %v", got)
	}
	mt.clock.set(145)
	if got := mt.m.Clip(ctx, episode(1, 10, 20)); got != web.ClipNone {
		t.Errorf("nothing recorded, 2 minutes on: %v", got)
	}
	mt.fr.until = sec(15)
	if got := mt.m.Clip(ctx, episode(1, 10, 20)); got != web.ClipPreparing {
		t.Errorf("partly recorded, 2 minutes on: %v", got)
	}
	mt.m.wg.Wait()
	if mt.fr.clips != 1 {
		t.Errorf("%d fetches", mt.fr.clips)
	}
}

// Snapshots are stored as an episode starts and go after 3 days.
func TestSnapshots(t *testing.T) {
	mt := newMediaTest(t)
	ctx := context.Background()
	ep := episode(3, 10, -1)
	mt.m.takeSnapshot(ctx, ep)
	if !mt.m.HasSnapshot(ep) {
		t.Fatal("no snapshot")
	}
	f, err := mt.m.OpenSnapshot(ep)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "a jpeg" {
		t.Errorf("snapshot %q", b)
	}
	if got := mt.files(); !slices.Equal(got, []string{filepath.Join("snapshots", "3-946900810.jpg")}) {
		t.Errorf("files %q", got)
	}
	mt.fr.latestErr = errors.New("camera off")
	mt.m.takeSnapshot(ctx, episode(4, 20, -1))
	if mt.m.HasSnapshot(episode(4, 20, -1)) {
		t.Error("a failed snapshot is there")
	}
	if got := queryDir(t, mt.dir, "SELECT detail FROM system_event WHERE kind = 'snapshot_failed'"); len(got) != 1 {
		t.Errorf("events %q", got)
	}
	mt.clock.set(10 + 3*24*3600)
	if mt.m.HasSnapshot(ep) {
		t.Error("still shown after 3 days")
	}
	if _, err := mt.m.OpenSnapshot(ep); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("opens after 3 days: %v", err)
	}
	if got := mt.m.Clip(ctx, ep); got != web.ClipRemoved {
		t.Errorf("clip after 3 days: %v", got)
	}
	mt.m.sweep()
	if got := mt.files(); len(got) != 0 {
		t.Errorf("after the sweep: %q", got)
	}
}

// The sweep deletes clips a day after their last view and media 3 days
// after its episode, then the least recently viewed clips until the cache
// fits; and temporary files a fetch left long ago.
func TestSweep(t *testing.T) {
	mt := newMediaTest(t)
	mt.m.cacheMax = 25
	now := t0.Add(5 * 24 * time.Hour)
	mt.m.now = func() time.Time { return now }
	put := func(dir, name string, size int, modified time.Time) {
		path := filepath.Join(mt.dir, dir, name)
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(path, modified, modified)
	}
	day := 24 * time.Hour
	start := func(ago time.Duration) string {
		return strings.TrimSuffix(clipName(store.SoundEpisode{ID: 1, Start: now.Add(-ago)}), ".mp4")[2:]
	}
	put("clips", "1-"+start(4*day)+".mp4", 1, now)                    // 4 days old, viewed now: gone
	put("clips", "2-"+start(2*day)+".mp4", 1, now.Add(-25*time.Hour)) // not viewed for a day: gone
	put("clips", "3-"+start(day)+".mp4", 10, now.Add(-3*time.Hour))   // viewed longest ago: gone for size
	put("clips", "4-"+start(day)+".mp4", 10, now.Add(-2*time.Hour))
	put("clips", "5-"+start(day)+".mp4", 10, now.Add(-time.Hour))
	put("clips", "fetch-1.tmp", 1, now.Add(-time.Hour)) // left by a fetch long ago: gone
	put("clips", "fetch-2.tmp", 1, now)                 // a fetch running now
	put("snapshots", "6-"+start(3*day)+".jpg", 1, now)  // 3 days old: gone
	put("snapshots", "7-"+start(2*day)+".jpg", 1, now.Add(-2*day))
	mt.m.sweep()
	want := []string{
		filepath.Join("clips", "4-"+start(day)+".mp4"),
		filepath.Join("clips", "5-"+start(day)+".mp4"),
		filepath.Join("clips", "fetch-2.tmp"),
		filepath.Join("snapshots", "7-"+start(2*day)+".jpg"),
	}
	if got := mt.files(); !slices.Equal(got, want) {
		t.Errorf("left\n%q\nwant\n%q", got, want)
	}
}

// Viewing a clip keeps it.
func TestViewingKeepsAClip(t *testing.T) {
	mt := newMediaTest(t)
	ep := episode(1, 0, 10)
	mt.clock.set(40)
	mt.fr.until = sec(40)
	mt.m.Clip(context.Background(), ep)
	mt.m.wg.Wait()
	mt.clock.set(40 + 20*3600)
	f, err := mt.m.OpenClip(ep)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	mt.clock.set(40 + 30*3600)
	mt.m.sweep()
	if len(mt.files()) != 1 {
		t.Error("a clip viewed 10 hours ago is gone")
	}
	mt.clock.set(40 + 45*3600)
	mt.m.sweep()
	if len(mt.files()) != 0 {
		t.Error("a clip not viewed for 25 hours is still there")
	}
}

// A fetch left at start, and temporary files, are cleared when the hub
// starts.
func TestMediaStartClearsTemporaryFiles(t *testing.T) {
	st, dir := newActivityStore(t)
	os.MkdirAll(filepath.Join(dir, "clips"), 0o700)
	os.WriteFile(filepath.Join(dir, "clips", "fetch-9.tmp"), nil, 0o600)
	if _, err := newMedia(st, &fakeMedia{}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"clips", "snapshots"} {
		fi, err := os.Stat(filepath.Join(dir, d))
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi, err)
		}
	}
	if temps, _ := filepath.Glob(filepath.Join(dir, "clips", "*.tmp")); len(temps) != 0 {
		t.Errorf("left %q", temps)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 500 {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out")
}
