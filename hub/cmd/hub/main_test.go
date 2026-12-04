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

// run calls the command with stdin as standard input and returns what it
// printed.
func run(t *testing.T, stdin string, args ...string) (string, error) {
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
	err = user(args)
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

	if _, err := run(t, "too short\n", "passwd", "-data", dir, "alice"); err == nil || hashOf() != old {
		t.Errorf("a short password: %v", err)
	}
	if _, err := run(t, "a new password\n", "passwd", "-data", dir, "bob"); err == nil || !strings.Contains(err.Error(), "no account") {
		t.Errorf("an unknown account: %v", err)
	}
	if _, err := run(t, "", "passwd", "-data", dir); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("no username: %v", err)
	}

	printed, err := run(t, "a new password\n", "passwd", "-data", dir, "Alice")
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
