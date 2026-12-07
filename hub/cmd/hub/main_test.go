package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"dogwatch/hub/internal/password"
	"dogwatch/hub/internal/store"
)

// run calls cmd with stdin as standard input and returns what it printed.
func run(t *testing.T, stdin string, cmd func([]string) error, args ...string) (string, error) {
	t.Helper()
	in, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		io.WriteString(w, stdin)
		w.Close()
	}()
	r, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = in, out
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()
	printed := make(chan string)
	go func() {
		var b bytes.Buffer
		io.Copy(&b, r)
		printed <- b.String()
	}()
	err = cmd(args)
	out.Close()
	in.Close()
	return <-printed, err
}

func TestUserPasswd(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := password.Hash("the old password", password.Default)
	now := time.Now()
	id, err := st.CreateUser(ctx, now, "alice", "Alice", old)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		st.CreateSession(ctx, now, id, bytes.Repeat([]byte{byte(i)}, 32), "phone", now.Add(time.Hour))
	}
	st.Close()

	hashOf := func() string {
		st, err := store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_, h, _ := st.UserByID(ctx, id)
		return h
	}

	if _, err := run(t, "too short\n", user, "passwd", "-data", dir, "alice"); err == nil || hashOf() != old {
		t.Errorf("a short password: %v", err)
	}
	if _, err := run(t, "a new password\n", user, "passwd", "-data", dir, "bob"); err == nil || !strings.Contains(err.Error(), "no account") {
		t.Errorf("an unknown account: %v", err)
	}
	if _, err := run(t, "", user, "passwd", "-data", dir); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("no username: %v", err)
	}

	printed, err := run(t, "a new password\n", user, "passwd", "-data", dir, "Alice")
	if err != nil || !strings.Contains(printed, "changed the password of alice and ended 2 sessions") {
		t.Fatalf("passwd printed %q, %v", printed, err)
	}
	if strings.Contains(printed, "new password") {
		t.Error("the password was printed")
	}
	h := hashOf()
	if ok, _ := password.Verify("a new password", h); !ok {
		t.Error("the new password doesn't verify")
	}
	if ok, _ := password.Verify("the old password", h); ok {
		t.Error("the old password still verifies")
	}
	st, _ = store.Open(ctx, dir)
	defer st.Close()
	if list, _ := st.Sessions(ctx, id, time.Now()); len(list) != 0 {
		t.Errorf("sessions left: %+v", list)
	}
}

func TestCamera(t *testing.T) {
	dir := t.TempDir()
	cam := func(args ...string) (string, error) {
		t.Helper()
		return run(t, "", camera, append(args[:1:1], append([]string{"-data", dir}, args[1:]...)...)...)
	}
	if out, err := cam("list"); err != nil || out != "no cameras\n" {
		t.Errorf("an empty list: %q, %v", out, err)
	}
	for _, c := range []struct{ room, key string }{{"Room one", "cam1"}, {"Room two", "cam2"}, {"Room three", "cam3"}} {
		if _, err := cam("add", "-room", c.room, c.key); err != nil {
			t.Fatal(err)
		}
	}
	out, err := cam("list")
	want := "SORT  KEY   NAME        ROOM        STATUS   STREAM\n" +
		"1     cam1  Room one    Room one    planned  cam1\n" +
		"2     cam2  Room two    Room two    planned  cam2\n" +
		"3     cam3  Room three  Room three  planned  cam3\n"
	if err != nil || out != want {
		t.Errorf("list:\n%s%v", out, err)
	}
	out, err = cam("set", "-status", "active", "-name", "Sofa", "cam1")
	if err != nil || !strings.Contains(out, "1     cam1  Sofa        Room one    active   cam1") {
		t.Errorf("set:\n%s%v", out, err)
	}
	for _, bad := range [][]string{
		{"add", "-room", "Room", "cam1"},        // taken
		{"add", "-room", "Room", "living room"}, // not a Frigate name
		{"add", "-room", "Room", "events"},      // one of Frigate's topics
		{"add", "cam4"},                         // no room
		{"add", "-room", "Room", "-status", "on", "cam4"},
		{"add", "-room", "Room", "-stream", "rtsp://cam4", "cam4"}, // not a go2rtc name
		{"set", "-stream", "exec:sh", "cam1"},
		{"set", "-status", "active", "cam9"}, // unknown
		{"set", "-room", " ", "cam1"},
		{"set", "cam1", "cam2"},
		{"remove", "cam1"},
	} {
		if _, err := cam(bad...); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	if out, _ := cam("list"); strings.Count(out, "\n") != 4 {
		t.Errorf("refused commands changed the registry:\n%s", out)
	}
}
