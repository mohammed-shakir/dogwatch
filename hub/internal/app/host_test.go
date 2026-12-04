package app

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHost is a /proc and /sys with the files the host reader uses.
func fakeHost(t *testing.T) *host {
	root := t.TempDir()
	h := &host{proc: filepath.Join(root, "proc"), sys: filepath.Join(root, "sys")}
	os.MkdirAll(filepath.Join(h.sys, "class/thermal/thermal_zone0"), 0o755)
	os.MkdirAll(h.proc, 0o755)
	h.write(t, "sys", "class/thermal/thermal_zone0/temp", "52150\n")
	h.write(t, "proc", "meminfo", "MemTotal:        4045000 kB\nMemFree:          100000 kB\nMemAvailable:    2097152 kB\n")
	h.write(t, "proc", "stat", "cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 25 0 25 175 25 0 0 0 0 0\n")
	return h
}

func (h *host) write(t *testing.T, root, name, content string) {
	dir := map[string]string{"proc": h.proc, "sys": h.sys}[root]
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHostReading(t *testing.T) {
	h := fakeHost(t)
	r := h.read()
	if r.CPUPct != nil {
		t.Errorf("a CPU share from one reading: %v", *r.CPUPct)
	}
	if r.TempC == nil || *r.TempC != 52.15 || r.MemAvailMB == nil || *r.MemAvailMB != 2048 {
		t.Errorf("first reading: %+v", r)
	}

	// 1000 ticks later, 250 of them idle or waiting: 75% busy. Guest time
	// (the last two fields) is already in user time.
	h.write(t, "proc", "stat", "cpu  700 0 200 900 150 0 0 50 99 99\n")
	if r := h.read(); r.CPUPct == nil || *r.CPUPct != 75 {
		t.Errorf("CPU share: %v", r.CPUPct)
	}

	// Missing figures stay empty rather than failing the rest.
	os.Remove(filepath.Join(h.sys, "class/thermal/thermal_zone0/temp"))
	h.write(t, "proc", "meminfo", "MemTotal: 1 kB\n")
	h.write(t, "proc", "stat", "intr 1 2 3\n")
	if r := h.read(); r.CPUPct != nil || r.TempC != nil || r.MemAvailMB != nil {
		t.Errorf("reading without the files: %+v", r)
	}
}

func TestCertExpiry(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	addr := strings.TrimPrefix(srv.URL, "https://")
	ctx := context.Background()

	// httptest's certificate is for example.com.
	end, err := certExpiry(ctx, addr, "example.com", roots)
	if err != nil || !end.Equal(srv.Certificate().NotAfter) {
		t.Errorf("expiry %v, %v; want %v", end, err, srv.Certificate().NotAfter)
	}
	if _, err := certExpiry(ctx, addr, "other.example", roots); err == nil {
		t.Error("accepted a certificate for another name")
	}
	if _, err := certExpiry(ctx, addr, "example.com", nil); err == nil {
		t.Error("accepted a certificate the system doesn't trust")
	}
	if _, err := certExpiry(ctx, closedAddr(t), "example.com", roots); err == nil {
		t.Error("no error from a closed port")
	}
}
