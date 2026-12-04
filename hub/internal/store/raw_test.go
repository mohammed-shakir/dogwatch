package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestRawWriteAndRead(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("test", 3600)
	r := newRawLog(t.TempDir(), loc)
	defer r.Close()

	// 22:59:59 and 23:00:00 UTC fall on different local days at UTC+1.
	beforeMidnight := time.Date(2000, 1, 3, 22, 59, 59, 0, time.UTC)
	afterMidnight := beforeMidnight.Add(time.Second)
	big := bytes.Repeat([]byte(`{"label":"dog","box":[1,2,3,4]}`), 64)
	noise := make([]byte, 2048)
	rand.Read(noise)
	msgs := []RawMessage{
		{ReceivedAt: beforeMidnight, Camera: "cam1", Topic: "frigate/events", Payload: big},
		{ReceivedAt: beforeMidnight, Topic: "frigate/available", Retained: true, Payload: []byte("online")},
		{ReceivedAt: afterMidnight, Camera: "cam2", Topic: "frigate/cam2/audio/bark", Payload: []byte("ON")},
		{ReceivedAt: afterMidnight, Camera: "cam2", Topic: "frigate/cam2/test", Payload: noise},
		// An empty retained message clears the topic's retained value.
		{ReceivedAt: afterMidnight, Camera: "cam2", Topic: "frigate/cam2/cleared", Retained: true, Payload: []byte{}},
		{ReceivedAt: afterMidnight, Camera: "cam2", Topic: "frigate/cam2/cleared", Retained: true},
	}
	levels := []AudioLevel{{At: afterMidnight, Camera: "cam2", DBFS: -42.06}}
	if err := r.Write(ctx, msgs, levels); err != nil {
		t.Fatal(err)
	}

	var got []RawMessage
	for _, day := range []string{"2000-01-03", "2000-01-04"} {
		err := ReadRawMessages(ctx, r.path(day), func(m RawMessage) error { got = append(got, m); return nil })
		if err != nil {
			t.Fatalf("%s: %v", day, err)
		}
	}
	if len(got) != len(msgs) {
		t.Fatalf("read %d messages, want %d", len(got), len(msgs))
	}
	for i, m := range msgs {
		g := got[i]
		if !g.ReceivedAt.Equal(m.ReceivedAt) || g.Camera != m.Camera || g.Topic != m.Topic ||
			g.Retained != m.Retained || !bytes.Equal(g.Payload, m.Payload) {
			t.Errorf("message %d: got %+v, want %+v", i, g, m)
		}
	}

	db, _ := sql.Open("sqlite", dsn(r.path("2000-01-04"), "mode=ro"))
	defer db.Close()
	var dbfs int
	db.QueryRow("SELECT dbfs FROM audio_level").Scan(&dbfs)
	if dbfs != -421 {
		t.Errorf("dbfs stored as %d, want -421 tenths", dbfs)
	}
	var compressed []bool
	rows, _ := db.Query("SELECT compressed FROM message ORDER BY id")
	for rows.Next() {
		var c bool
		rows.Scan(&c)
		compressed = append(compressed, c)
	}
	if !slices.Equal(compressed, []bool{false, false, false, false}) {
		t.Errorf("small or incompressible payloads compressed: %v", compressed)
	}
	db2, _ := sql.Open("sqlite", dsn(r.path("2000-01-03"), "mode=ro"))
	defer db2.Close()
	var c bool
	var n int
	db2.QueryRow("SELECT compressed, length(payload) FROM message WHERE topic = 'frigate/events'").Scan(&c, &n)
	if !c || n >= len(big) {
		t.Errorf("a %d-byte JSON payload stored with compressed=%v in %d bytes", len(big), c, n)
	}
	var camera sql.NullString
	db2.QueryRow("SELECT camera FROM message WHERE topic = 'frigate/available'").Scan(&camera)
	if camera.Valid {
		t.Errorf("a message without a camera stored camera %q", camera.String)
	}
}

func TestRawPrune(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r := newRawLog(dir, time.UTC)
	defer r.Close()
	payload := bytes.Repeat([]byte("x"), 400) // stays uncompressed, so file sizes are predictable
	today := t0
	for d := 40; d >= 0; d-- {
		at := today.AddDate(0, 0, -d)
		var msgs []RawMessage
		for range 50 {
			msgs = append(msgs, RawMessage{ReceivedAt: at, Topic: "frigate/events", Payload: payload})
		}
		if err := r.Write(ctx, msgs, nil); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := r.Prune(today, 30, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 10 || removed[0] != "1999-11-24" || removed[9] != "1999-12-03" {
		t.Errorf("age pruning removed %v, want the 10 days before 1999-12-04", removed)
	}
	files, _ := r.files()
	if len(files) != 31 || files[0].day != "1999-12-04" || files[30].day != "2000-01-03" {
		t.Errorf("kept %d files from %s, want 31 from 1999-12-04", len(files), files[0].day)
	}

	// Cap at three files' worth: the oldest go, never today's open file.
	limit := files[30].size + files[29].size + files[28].size
	if _, err := r.Prune(today, 30, limit); err != nil {
		t.Fatal(err)
	}
	files, _ = r.files()
	if len(files) > 3 || files[len(files)-1].day != "2000-01-03" {
		t.Errorf("after the size cap: %v", files)
	}
	if size, _ := r.Size(); size > limit {
		t.Errorf("size %d is over the cap %d", size, limit)
	}

	if _, err := r.Prune(today, 30, 0); err != nil {
		t.Fatal(err)
	}
	if files, _ = r.files(); len(files) != 1 || files[0].day != r.day {
		t.Errorf("a zero cap should leave only the open file: %v", files)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "*")); len(matches) > 3 {
		t.Errorf("leftover files: %v", matches)
	}
}
