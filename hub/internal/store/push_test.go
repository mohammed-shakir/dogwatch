package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPushAddresses(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, t0, "alice", "Alice", "$argon2id$a")
	bob, _ := st.CreateUser(ctx, t0, "bob", "Bob", "$argon2id$b")
	expires := t0.Add(90 * 24 * time.Hour)
	phone, _ := st.CreateSession(ctx, t0, alice, hash32(1), "iPhone app", expires)
	laptop, _ := st.CreateSession(ctx, t0, alice, hash32(2), "Laptop", expires)
	bobs, _ := st.CreateSession(ctx, t0, bob, hash32(3), "Android app", expires)

	if _, err := st.SavePush(ctx, t0, bob, phone, "https://push.example/x", "k", "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob saving on alice's session: %v", err)
	}
	a1, err := st.SavePush(ctx, t0, alice, phone, "https://push.example/1", "k1", "a1")
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := st.SavePush(ctx, t0, bob, bobs, "https://push.example/2", "k2", "a2")

	list, _ := st.PushAddresses(ctx, alice)
	if len(list) != 1 || list[0].ID != a1 || list[0].Device != "iPhone app" || list[0].SessionID != phone || list[0].P256dh != "k1" {
		t.Errorf("alice's addresses: %+v", list)
	}
	if all, _ := st.PushAddresses(ctx, 0); len(all) != 2 {
		t.Errorf("everyone's addresses: %+v", all)
	}
	if _, err := st.PushAddressOf(ctx, alice, b1); !errors.Is(err, ErrNotFound) {
		t.Errorf("alice reading bob's address: %v", err)
	}

	// The phone subscribes again with a new endpoint: the old one goes off.
	a2, _ := st.SavePush(ctx, t0.Add(time.Minute), alice, phone, "https://push.example/3", "k3", "a3")
	if list, _ := st.PushAddresses(ctx, alice); len(list) != 1 || list[0].ID != a2 {
		t.Errorf("after a new endpoint: %+v", list)
	}

	// Results: a success clears failures, a dead address goes off.
	st.PushResult(ctx, t0, a2, false, false)
	st.PushResult(ctx, t0, a2, false, false)
	if p, _ := st.PushAddressOf(ctx, alice, a2); p.Failures != 2 || !p.LastOKAt.IsZero() {
		t.Errorf("after two failures: %+v", p)
	}
	st.PushResult(ctx, t0.Add(time.Hour), a2, true, false)
	if p, _ := st.PushAddressOf(ctx, alice, a2); p.Failures != 0 || !p.LastOKAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("after a success: %+v", p)
	}
	st.PushResult(ctx, t0, b1, false, true)
	if _, err := st.PushAddressOf(ctx, bob, b1); !errors.Is(err, ErrNotFound) {
		t.Errorf("a dead address is still on: %v", err)
	}

	// The laptop takes over an endpoint seen before; it comes back on, clean.
	if id, _ := st.SavePush(ctx, t0, alice, laptop, "https://push.example/2", "k4", "a4"); id != b1 {
		t.Errorf("a known endpoint got a new row: %d, want %d", id, b1)
	}
	if p, err := st.PushAddressOf(ctx, alice, b1); err != nil || p.Failures != 0 || p.SessionID != laptop || p.P256dh != "k4" {
		t.Errorf("the taken-over address: %+v, %v", p, err)
	}

	if ok, _ := st.DisablePush(ctx, t0, alice, laptop); !ok {
		t.Error("DisablePush found nothing to turn off")
	}
	if ok, _ := st.DisablePush(ctx, t0, alice, laptop); ok {
		t.Error("DisablePush turned off an address twice")
	}

	// A disabled account's addresses get nothing.
	exec(t, st, "UPDATE user SET disabled_at = 1 WHERE id = ?", alice)
	if all, _ := st.PushAddresses(ctx, 0); len(all) != 0 {
		t.Errorf("addresses of a disabled account: %+v", all)
	}

	for kind, want := range map[string]int{"push_on": 4, "push_off": 1} {
		if n := count(t, st, "SELECT count(*) FROM system_event WHERE kind = ?", kind); n != want {
			t.Errorf("%d %s events, want %d", n, kind, want)
		}
	}
}
