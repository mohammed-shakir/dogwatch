package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// The event pages' media, all in the data directory inside the encrypted
// container. A snapshot of each sound episode is taken as it starts and kept
// as long as Frigate keeps recordings. A clip is fetched from Frigate when
// its page is first viewed, read in full at once, and kept a day after it
// was last viewed, the least recently viewed going first beyond the cache's
// size; never longer than Frigate keeps recordings.
const (
	mediaKeep    = 3 * 24 * time.Hour // Frigate's record retention
	clipKeep     = 24 * time.Hour     // after the last view
	clipCacheMax = 500 << 20
	clipMax      = 64 << 20 // one clip: over 70 s at 4 Mbit/s, with room to spare
	clipMin      = 1 << 10  // smaller holds no video
	clipFetches  = 2        // at a time; each can write clipMax before the cache is trimmed
	clipWait     = time.Minute
	clipRetry    = time.Minute
	snapshotMax  = 4 << 20

	// The clip runs from before the sound to after it, and covers its first
	// minute at most.
	clipBefore  = 5 * time.Second
	clipAfter   = 5 * time.Second
	clipLongest = time.Minute
	// Frigate writes 10 s segments and files them every 5 s. If the clip's
	// end isn't recorded this long after it, the hub takes what there is.
	clipGiveUp = 2 * time.Minute

	snapshotDir = "snapshots"
	clipDir     = "clips"
	tempPattern = "fetch-*.tmp"
)

// mediaSource is what media needs from Frigate.
type mediaSource interface {
	Latest(ctx context.Context, camera string, max int64) ([]byte, error)
	RecordedUntil(ctx context.Context, camera string, from, to time.Time) (time.Time, error)
	Clip(ctx context.Context, camera string, start, end int64, w io.Writer, max int64) error
}

type media struct {
	snaps, clips string
	fr           mediaSource
	st           *store.Store
	now          func() time.Time
	base         context.Context // what fetches run under: until the hub stops
	wg           sync.WaitGroup
	cacheMax     int64 // the clip cache's size; tests shrink it

	jobs chan snapshotJob

	mu       sync.Mutex
	fetching map[int64]bool
	failed   map[int64]time.Time
	stopped  bool // run has returned: no more fetches
}

type snapshotJob struct {
	ep store.SoundEpisode
}

// newMedia prepares the media directories; base must be set before use.
func newMedia(st *store.Store, fr mediaSource) (*media, error) {
	m := &media{snaps: filepath.Join(st.Dir(), snapshotDir), clips: filepath.Join(st.Dir(), clipDir), fr: fr, st: st,
		now: time.Now, base: context.Background(), cacheMax: clipCacheMax, jobs: make(chan snapshotJob, 16), fetching: map[int64]bool{}, failed: map[int64]time.Time{}}
	for _, d := range []string{m.snaps, m.clips} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
		// Left by a fetch the hub didn't finish.
		temps, _ := filepath.Glob(filepath.Join(d, tempPattern))
		for _, t := range temps {
			os.Remove(t)
		}
	}
	return m, nil
}

// run takes the snapshots, and sweeps the media at start and hourly.
func (m *media) run(ctx context.Context) {
	defer func() {
		m.mu.Lock()
		m.stopped = true
		m.mu.Unlock()
		m.wg.Wait()
	}()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	m.sweep()
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-m.jobs:
			m.takeSnapshot(ctx, j.ep)
		case <-t.C:
			m.sweep()
		}
	}
}

// snapshot asks for an episode's snapshot without waiting.
func (m *media) snapshot(ep store.SoundEpisode) {
	select {
	case m.jobs <- snapshotJob{ep}:
	default:
		slog.Error("a snapshot was skipped: too many waiting")
	}
}

// takeSnapshot stores the camera's latest frame. Frigate's own snapshot of
// a sound isn't there until 30 s after it ends. Errors go to the database,
// since they name the camera.
func (m *media) takeSnapshot(ctx context.Context, ep store.SoundEpisode) {
	b, err := m.fr.Latest(ctx, ep.Camera, snapshotMax)
	if err == nil {
		err = writeFile(m.snaps, snapshotName(ep), b)
	}
	if err != nil {
		slog.Error("taking a snapshot failed")
		m.event("snapshot_failed", fmt.Sprintf("episode %d: %v", ep.ID, err))
	}
}

func (m *media) event(kind, detail string) {
	if err := m.st.AddSystemEvent(context.WithoutCancel(m.base), m.now(), kind, detail); err != nil {
		slog.Error("recording a system event failed", "err", err)
	}
}

// File names hold only numbers: the episode and the second it started, so
// the sweep knows a file's age without the database.
func snapshotName(ep store.SoundEpisode) string {
	return fmt.Sprintf("%d-%d.jpg", ep.ID, ep.Start.Unix())
}
func clipName(ep store.SoundEpisode) string { return fmt.Sprintf("%d-%d.mp4", ep.ID, ep.Start.Unix()) }

// started is when the episode a media file belongs to started.
func started(name string) (time.Time, bool) {
	base, _, _ := strings.Cut(name, ".")
	_, sec, ok := strings.Cut(base, "-")
	s, err := strconv.ParseInt(sec, 10, 64)
	if !ok || err != nil {
		return time.Time{}, false
	}
	return time.Unix(s, 0), true
}

// writeFile writes a file whole or not at all.
func writeFile(dir, name string, b []byte) error {
	f, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return finish(f, err, filepath.Join(dir, name))
}

// finish closes a temporary file and, if all went well, renames it into
// place; otherwise it removes it.
func finish(f *os.File, err error, path string) error {
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

func (m *media) HasSnapshot(ep store.SoundEpisode) bool {
	_, err := os.Stat(filepath.Join(m.snaps, snapshotName(ep)))
	return err == nil && m.now().Sub(ep.Start) < mediaKeep
}

func (m *media) OpenSnapshot(ep store.SoundEpisode) (*os.File, error) {
	if m.now().Sub(ep.Start) >= mediaKeep {
		return nil, fs.ErrNotExist
	}
	return os.Open(filepath.Join(m.snaps, snapshotName(ep)))
}

// OpenClip opens a stored clip, and counts it as viewed now.
func (m *media) OpenClip(ep store.SoundEpisode) (*os.File, error) {
	now := m.now()
	if now.Sub(ep.Start) >= mediaKeep {
		return nil, fs.ErrNotExist
	}
	path := filepath.Join(m.clips, clipName(ep))
	f, err := os.Open(path)
	if err == nil {
		os.Chtimes(path, time.Time{}, now)
	}
	return f, err
}

// ClipWindow is the recording a clip holds, in whole seconds as Frigate
// takes them.
func (m *media) ClipWindow(ep store.SoundEpisode) (from, to time.Time) { return clipWindow(ep) }

// clipWindow is from before the sound to after it, or to after its first
// minute; while it goes on, to after its first minute, so its page waits
// until the episode ends or that minute has passed.
func clipWindow(ep store.SoundEpisode) (from, to time.Time) {
	from = ep.Start.Add(-clipBefore).Truncate(time.Second)
	last, longest := ep.End, ep.Start.Add(clipLongest)
	if last.IsZero() || last.After(longest) {
		last = longest
	}
	to = last.Add(clipAfter)
	if t := to.Truncate(time.Second); !t.Equal(to) {
		to = t.Add(time.Second)
	}
	return from, to
}

// Clip says where an episode's clip is. Once Frigate has recorded all of
// it, or the hub has waited long enough, it starts fetching it; one fetch
// per clip at a time.
func (m *media) Clip(ctx context.Context, ep store.SoundEpisode) web.ClipStatus {
	now := m.now()
	if now.Sub(ep.Start) >= mediaKeep {
		return web.ClipRemoved
	}
	if _, err := os.Stat(filepath.Join(m.clips, clipName(ep))); err == nil {
		return web.ClipReady
	}
	from, to := clipWindow(ep)
	if now.Before(to) {
		return web.ClipWaiting
	}
	m.mu.Lock()
	busy, failedAt := m.fetching[ep.ID], m.failed[ep.ID]
	m.mu.Unlock()
	switch {
	case busy:
		return web.ClipPreparing
	case !failedAt.IsZero() && now.Sub(failedAt) < clipRetry:
		return web.ClipFailed
	}
	until, err := m.fr.RecordedUntil(ctx, ep.Camera, from, to)
	late := now.Sub(to) >= clipGiveUp
	switch {
	case err != nil:
		return web.ClipFailed
	case until.IsZero() && late:
		return web.ClipNone
	case until.Before(to) && !late:
		return web.ClipWaiting
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.stopped:
		return web.ClipFailed
	case m.fetching[ep.ID] || len(m.fetching) >= clipFetches:
		return web.ClipPreparing
	}
	m.fetching[ep.ID] = true
	m.wg.Go(func() { m.fetch(ep, from, to) })
	return web.ClipPreparing
}

// fetch reads the clip from Frigate in one go into a temporary file in the
// cache, and renames it into place once it is complete.
func (m *media) fetch(ep store.SoundEpisode, from, to time.Time) {
	ctx, cancel := context.WithTimeout(m.base, clipWait)
	defer cancel()
	f, err := os.CreateTemp(m.clips, tempPattern)
	if err == nil {
		err = m.fr.Clip(ctx, ep.Camera, from.Unix(), to.Unix(), f, clipMax)
		if err == nil {
			err = notTooSmall(f)
		}
		err = finish(f, err, filepath.Join(m.clips, clipName(ep)))
	}
	m.mu.Lock()
	delete(m.fetching, ep.ID)
	if err != nil {
		m.failed[ep.ID] = m.now()
	} else {
		delete(m.failed, ep.ID)
	}
	m.mu.Unlock()
	if err != nil {
		slog.Error("fetching a clip failed")
		m.event("clip_failed", fmt.Sprintf("episode %d: %v", ep.ID, err))
		return
	}
	m.trim()
}

// notTooSmall refuses a clip too small to hold any video.
func notTooSmall(f *os.File) error {
	fi, err := f.Stat()
	if err == nil && fi.Size() < clipMin {
		err = fmt.Errorf("the clip has only %d bytes", fi.Size())
	}
	return err
}

// sweep deletes snapshots and clips past their time, and old temporary files
// a fetch left; then it trims the cache to its size.
func (m *media) sweep() {
	now := m.now()
	for _, dir := range []string{m.snaps, m.clips} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			slog.Error("reading the media failed", "err", err)
			continue
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			var expired bool
			if ok, _ := filepath.Match(tempPattern, e.Name()); ok {
				expired = now.Sub(info.ModTime()) > 2*clipWait
			} else if start, ok := started(e.Name()); ok {
				expired = now.Sub(start) >= mediaKeep || dir == m.clips && now.Sub(info.ModTime()) >= clipKeep
			}
			if expired {
				if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
					slog.Error("deleting media failed", "err", err)
				}
			}
		}
	}
	m.trim()
}

// trim deletes the least recently viewed clips until the cache fits.
func (m *media) trim() {
	entries, err := os.ReadDir(m.clips)
	if err != nil {
		slog.Error("reading the media failed", "err", err)
		return
	}
	type clip struct {
		name   string
		size   int64
		viewed time.Time
	}
	var clips []clip
	var total int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		total += info.Size()
		if _, ok := started(e.Name()); ok && strings.HasSuffix(e.Name(), ".mp4") {
			clips = append(clips, clip{e.Name(), info.Size(), info.ModTime()})
		}
	}
	sort.Slice(clips, func(i, j int) bool { return clips[i].viewed.Before(clips[j].viewed) })
	for _, c := range clips {
		if total <= m.cacheMax {
			return
		}
		if err := os.Remove(filepath.Join(m.clips, c.name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Error("deleting media failed", "err", err)
			continue
		}
		total -= c.size
	}
}
