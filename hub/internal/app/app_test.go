package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/store"
)

// closedAddr is an address nothing listens on.
func closedAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	return ln.Addr().String()
}

// The hub serves, and stops promptly, while the broker and Frigate are down.
func TestServeStartsAndStops(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	down := closedAddr(t)
	cfg := Config{Broker: ingest.Broker{URL: "tcp://" + down}, Frigate: frigate.NewClient("http://"+down, nil)}
	go func() { done <- Serve(ctx, ln, st, cfg) }()

	if err := CheckHealth(context.Background(), "http://"+ln.Addr().String()+"/healthz"); err != nil {
		t.Fatalf("health check on a running hub: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v after shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the context was cancelled")
	}
}

func TestCheckHealthFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if err := CheckHealth(context.Background(), srv.URL); err == nil {
		t.Error("CheckHealth accepted a 503")
	}

	if err := CheckHealth(context.Background(), "http://"+closedAddr(t)+"/healthz"); err == nil {
		t.Error("CheckHealth accepted a closed port")
	}
}
