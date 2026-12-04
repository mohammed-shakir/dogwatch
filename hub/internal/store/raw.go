package store

import (
	"bytes"
	"compress/flate"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed raw.sql
var rawSchema string

// Payloads above this size are compressed; Frigate's object updates are about 2 KB of JSON.
const compressAbove = 512

type RawMessage struct {
	ReceivedAt time.Time
	Camera     string // empty if the topic isn't about one camera
	Topic      string
	Retained   bool
	Payload    []byte
}

type AudioLevel struct {
	At     time.Time
	Camera string
	DBFS   float64
}

// RawLog writes Frigate's messages into one SQLite file per local day, so
// retention deletes whole files and a recorded day can be replayed on its own.
type RawLog struct {
	dir string
	loc *time.Location
	mu  sync.Mutex
	day string // the open file's day
	db  *sql.DB
}

func newRawLog(dir string, loc *time.Location) *RawLog {
	return &RawLog{dir: dir, loc: loc}
}

func (r *RawLog) dayOf(t time.Time) string { return t.In(r.loc).Format(time.DateOnly) }

func (r *RawLog) path(day string) string { return filepath.Join(r.dir, day+".db") }

// Write stores messages and loudness samples, each in the file for its day.
func (r *RawLog) Write(ctx context.Context, msgs []RawMessage, levels []AudioLevel) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	byDay := map[string]*rawBatch{}
	var days []string
	batch := func(t time.Time) *rawBatch {
		d := r.dayOf(t)
		if byDay[d] == nil {
			byDay[d] = &rawBatch{}
			days = append(days, d)
		}
		return byDay[d]
	}
	for _, m := range msgs {
		b := batch(m.ReceivedAt)
		b.msgs = append(b.msgs, m)
	}
	for _, l := range levels {
		b := batch(l.At)
		b.levels = append(b.levels, l)
	}
	sort.Strings(days)
	for _, d := range days {
		if err := r.writeDay(ctx, d, byDay[d]); err != nil {
			return err
		}
	}
	return nil
}

type rawBatch struct {
	msgs   []RawMessage
	levels []AudioLevel
}

func (r *RawLog) writeDay(ctx context.Context, day string, b *rawBatch) error {
	db, err := r.open(ctx, day)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range b.msgs {
		payload, compressed, err := pack(m.Payload)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO message (received_at, camera, topic, retained, compressed, payload) VALUES (?, ?, ?, ?, ?, ?)",
			m.ReceivedAt.UnixMilli(), sql.NullString{String: m.Camera, Valid: m.Camera != ""},
			m.Topic, m.Retained, compressed, payload); err != nil {
			return err
		}
	}
	for _, l := range b.levels {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO audio_level (at, camera, dbfs) VALUES (?, ?, ?)",
			l.At.UnixMilli(), l.Camera, int64(math.Round(l.DBFS*10))); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// open returns the file for day, closing the previously open one. Messages
// arrive in time order, so files switch once, at midnight.
func (r *RawLog) open(ctx context.Context, day string) (*sql.DB, error) {
	if r.db != nil && r.day == day {
		return r.db, nil
	}
	if r.db != nil {
		r.db.Close()
		r.db, r.day = nil, ""
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn(r.path(day),
		"_pragma=busy_timeout(5000)", "_pragma=journal_mode(WAL)", "_pragma=synchronous(NORMAL)", "_txlock=immediate"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	v, err := userVersion(ctx, db)
	if err == nil && v == 0 {
		_, err = db.ExecContext(ctx, rawSchema)
	} else if err == nil && v != 1 {
		err = fmt.Errorf("raw file %s has schema v%d", day, v)
	}
	if err == nil {
		p := r.path(day)
		err = restrict(p, p+"-wal", p+"-shm")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	r.db, r.day = db, day
	return db, nil
}

func (r *RawLog) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db == nil {
		return nil
	}
	err := r.db.Close()
	r.db, r.day = nil, ""
	return err
}

type rawFile struct {
	day  string
	size int64
}

// files lists the day files, oldest first, with their WAL included in the size.
func (r *RawLog) files() ([]rawFile, error) {
	entries, err := os.ReadDir(r.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []rawFile
	for _, e := range entries {
		day, ok := strings.CutSuffix(e.Name(), ".db")
		if !ok {
			continue
		}
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			continue
		}
		out = append(out, rawFile{day: day, size: fileSize(r.path(day)) + fileSize(r.path(day)+"-wal")})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].day < out[j].day })
	return out, nil
}

// Size is the total size of the day files.
func (r *RawLog) Size() (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	files, err := r.files()
	var total int64
	for _, f := range files {
		total += f.size
	}
	return total, err
}

// Prune deletes day files older than keepDays, then the oldest files until
// the rest fit in maxBytes. The open file is never deleted.
func (r *RawLog) Prune(now time.Time, keepDays int, maxBytes int64) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	files, err := r.files()
	if err != nil {
		return nil, err
	}
	cutoff := now.In(r.loc).AddDate(0, 0, -keepDays).Format(time.DateOnly)
	var removed []string
	var keep []rawFile
	var total int64
	for _, f := range files {
		if f.day < cutoff && f.day != r.day {
			if err := r.remove(f.day); err != nil {
				return removed, err
			}
			removed = append(removed, f.day)
			continue
		}
		keep = append(keep, f)
		total += f.size
	}
	for len(keep) > 1 && total > maxBytes && keep[0].day != r.day {
		if err := r.remove(keep[0].day); err != nil {
			return removed, err
		}
		removed = append(removed, keep[0].day)
		total -= keep[0].size
		keep = keep[1:]
	}
	return removed, nil
}

func (r *RawLog) remove(day string) error {
	p := r.path(day)
	for _, f := range []string{p + "-wal", p + "-shm", p} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ReadRawMessages calls fn for each message in a day file, in the order received.
func ReadRawMessages(ctx context.Context, path string, fn func(RawMessage) error) error {
	db, err := sql.Open("sqlite", dsn(path, "mode=ro"))
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx,
		"SELECT received_at, camera, topic, retained, compressed, payload FROM message ORDER BY id")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			at         int64
			camera     sql.NullString
			m          RawMessage
			compressed bool
			payload    []byte
		)
		if err := rows.Scan(&at, &camera, &m.Topic, &m.Retained, &compressed, &payload); err != nil {
			return err
		}
		if m.Payload, err = unpack(payload, compressed); err != nil {
			return err
		}
		m.ReceivedAt, m.Camera = time.UnixMilli(at), camera.String
		if err := fn(m); err != nil {
			return err
		}
	}
	return rows.Err()
}

func pack(p []byte) ([]byte, bool, error) {
	if p == nil {
		p = []byte{} // the driver stores nil as NULL
	}
	if len(p) <= compressAbove {
		return p, false, nil
	}
	var b bytes.Buffer
	w, err := flate.NewWriter(&b, flate.DefaultCompression)
	if err != nil {
		return nil, false, err
	}
	if _, err := w.Write(p); err != nil {
		return nil, false, err
	}
	if err := w.Close(); err != nil {
		return nil, false, err
	}
	if b.Len() >= len(p) {
		return p, false, nil
	}
	return b.Bytes(), true, nil
}

func unpack(p []byte, compressed bool) ([]byte, error) {
	if !compressed {
		return p, nil
	}
	return io.ReadAll(flate.NewReader(bytes.NewReader(p)))
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}
