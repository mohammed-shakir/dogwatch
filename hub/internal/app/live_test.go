package app

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

func TestLiveFeed(t *testing.T) {
	f := newLiveFeed()
	slow, cancelSlow := f.Subscribe()
	other, cancelOther := f.Subscribe()
	for _, s := range []string{"active", "resting", "not_visible"} {
		f.update(func(v *web.LiveView) { v.State = s })
	}
	// A subscriber that falls behind gets only the latest view.
	if v := <-slow; v.State != "not_visible" || len(slow) != 0 {
		t.Errorf("slow subscriber got %q, %d more", v.State, len(slow))
	}
	if f.Live().State != "not_visible" {
		t.Errorf("Live() is %+v", f.Live())
	}
	cancelSlow()
	if _, ok := <-slow; ok {
		t.Error("a cancelled subscription stays open")
	}
	<-other
	// Each part changes only its own fields, and no change sends nothing.
	f.update(func(v *web.LiveView) { v.Monitoring = "on" })
	if v := <-other; v.Monitoring != "on" || v.State != "not_visible" {
		t.Errorf("after the switch changed: %+v", v)
	}
	f.update(func(v *web.LiveView) { v.Monitoring = "on" })
	if len(other) != 0 {
		t.Error("a view that didn't change was sent")
	}
	f.update(func(v *web.LiveView) { *v = web.LiveView{} })
	f.close()
	if v, ok := <-other; !ok || v.Monitoring != "" {
		t.Errorf("the last view before closing: %+v, %v", v, ok)
	}
	if _, ok := <-other; ok {
		t.Error("closing leaves a subscription open")
	}
	cancelOther()
	late, _ := f.Subscribe()
	if _, ok := <-late; ok {
		t.Error("a subscription after closing is open")
	}
}

// The Live view streams to the app until the hub shuts down, which ends the
// stream rather than waiting for the phone to hang up.
func TestServeEndsLiveUpdates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	user, err := st.CreateUser(ctx, time.Now(), "alice", "Alice", "not a hash")
	if err != nil {
		t.Fatal(err)
	}
	token := []byte(strings.Repeat("k", 32))
	hash := sha256.Sum256(token)
	if _, err := st.CreateSession(ctx, time.Now(), user, hash[:], "Phone", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, st, Config{}) }()

	req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+"/updates", nil)
	req.Header.Set("Cookie", "__Host-dogwatch="+base64.RawURLEncoding.EncodeToString(token))
	var res *http.Response
	for range 50 {
		if res, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	r := bufio.NewReader(res.Body)
	if line, _ := r.ReadString('\n'); res.StatusCode != 200 || line != "event: swap\n" {
		t.Fatalf("stream: %d %q", res.StatusCode, line)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve waited for the live stream")
	}
}
