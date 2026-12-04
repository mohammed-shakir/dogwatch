package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func hash32(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestUsersAndSessions(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, t0, "alice", "Alice", "$argon2id$a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(ctx, t0, "alice", "Other", "$argon2id$b"); !errors.Is(err, ErrUserExists) {
		t.Errorf("a second alice: %v", err)
	}
	bob, _ := st.CreateUser(ctx, t0, "bob", "Bob", "$argon2id$c")
	if u, h, err := st.UserByName(ctx, "alice"); err != nil || u.ID != alice || u.DisplayName != "Alice" || h != "$argon2id$a" {
		t.Errorf("UserByName: %+v %q %v", u, h, err)
	}
	if _, _, err := st.UserByName(ctx, "carol"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown user: %v", err)
	}

	expires := t0.Add(90 * 24 * time.Hour)
	phone, _ := st.CreateSession(ctx, t0, alice, hash32(1), "Phone", expires)
	laptop, _ := st.CreateSession(ctx, t0.Add(time.Minute), alice, hash32(2), "Laptop", expires)
	st.CreateSession(ctx, t0, bob, hash32(3), "Bob's phone", expires)
	exec(t, st, "INSERT INTO push_subscription (user_id, login_session_id, endpoint, p256dh, auth, created_at) VALUES (?, ?, 'https://push.example/1', 'k', 'a', 0), (?, ?, 'https://push.example/2', 'k', 'a', 0)",
		alice, phone, alice, laptop)

	se, u, err := st.SessionByToken(ctx, hash32(1), t0)
	if err != nil || se.ID != phone || se.Device != "Phone" || u.ID != alice || u.Username != "alice" || !se.ExpiresAt.Equal(expires) {
		t.Errorf("SessionByToken: %+v %+v %v", se, u, err)
	}
	if _, _, err := st.SessionByToken(ctx, hash32(1), expires); !errors.Is(err, ErrNotFound) {
		t.Errorf("an expired session: %v", err)
	}
	if list, _ := st.Sessions(ctx, alice, t0); len(list) != 2 || list[0].ID != laptop {
		t.Errorf("alice's sessions, newest first: %+v", list)
	}

	later := t0.Add(time.Hour)
	if err := st.TouchSession(ctx, phone, later, later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if se, _, _ := st.SessionByToken(ctx, hash32(1), later); !se.LastSeenAt.Equal(later) {
		t.Errorf("last seen %v after touching", se.LastSeenAt)
	}

	if err := st.RevokeSession(ctx, later, bob, phone, "session_revoked"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob revoking alice's session: %v", err)
	}
	if err := st.RevokeSession(ctx, later, alice, phone, "session_revoked"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SessionByToken(ctx, hash32(1), later); !errors.Is(err, ErrNotFound) {
		t.Errorf("a revoked session: %v", err)
	}
	if count(t, st, "SELECT count(*) FROM push_subscription WHERE disabled_at IS NOT NULL AND login_session_id = ?", phone) != 1 {
		t.Error("revoking left the session's push address on")
	}
	if err := st.RevokeSession(ctx, later, alice, phone, "session_revoked"); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoking twice: %v", err)
	}

	// A new password ends the other sessions, not the one that changed it.
	third, _ := st.CreateSession(ctx, later, alice, hash32(4), "Tablet", expires)
	if n, err := st.SetPassword(ctx, later, alice, "$argon2id$new", third, "password_changed"); err != nil || n != 1 {
		t.Fatalf("SetPassword ended %d sessions, %v; want the laptop's only", n, err)
	}
	if _, _, err := st.SessionByToken(ctx, hash32(2), later); !errors.Is(err, ErrNotFound) {
		t.Error("the laptop survived a password change")
	}
	if _, _, err := st.SessionByToken(ctx, hash32(4), later); err != nil {
		t.Error("the changing session was revoked")
	}
	if _, _, err := st.SessionByToken(ctx, hash32(3), later); err != nil {
		t.Error("bob's session was revoked by alice's password change")
	}
	if count(t, st, "SELECT count(*) FROM push_subscription WHERE disabled_at IS NULL") != 0 {
		t.Error("the laptop's push address is still on")
	}
	if _, h, _ := st.UserByID(ctx, alice); h != "$argon2id$new" {
		t.Errorf("hash after SetPassword: %q", h)
	}

	// From the command line no session is kept.
	if n, err := st.SetPassword(ctx, later, alice, "$argon2id$reset", 0, "password_reset"); err != nil || n != 1 {
		t.Fatalf("a reset ended %d sessions, %v; want the tablet's", n, err)
	}
	if list, _ := st.Sessions(ctx, alice, later); len(list) != 0 {
		t.Errorf("sessions left after a reset: %+v", list)
	}

	exec(t, st, "UPDATE user SET disabled_at = 1 WHERE id = ?", bob)
	if _, _, err := st.SessionByToken(ctx, hash32(3), later); !errors.Is(err, ErrNotFound) {
		t.Error("a disabled account's session still works")
	}
	if _, _, err := st.UserByName(ctx, "bob"); !errors.Is(err, ErrNotFound) {
		t.Error("a disabled account can still log in")
	}

	for kind, want := range map[string]int{"user_added": 2, "login": 4, "session_revoked": 1, "password_changed": 1, "password_reset": 1} {
		if n := count(t, st, "SELECT count(*) FROM system_event WHERE kind = ? AND user_id IS NOT NULL", kind); n != want {
			t.Errorf("%d %s events, want %d", n, kind, want)
		}
	}
}
