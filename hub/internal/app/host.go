package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// host reads the Pi's own figures. /proc/stat and /proc/meminfo are the
// host's even inside a container.
type host struct {
	proc, sys           string // "/proc" and "/sys"; other roots in tests
	prevIdle, prevTotal uint64
}

type hostReading struct {
	CPUPct     *float64 // over the time since the previous reading
	TempC      *float64
	MemAvailMB *int64
}

func (h *host) read() hostReading {
	var r hostReading
	if idle, total, err := h.cpuTimes(); err == nil {
		if h.prevTotal != 0 && total > h.prevTotal {
			pct := 100 * (1 - float64(idle-h.prevIdle)/float64(total-h.prevTotal))
			r.CPUPct = &pct
		}
		h.prevIdle, h.prevTotal = idle, total
	}
	if b, err := os.ReadFile(filepath.Join(h.sys, "class/thermal/thermal_zone0/temp")); err == nil {
		if milli, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil {
			c := float64(milli) / 1000
			r.TempC = &c
		}
	}
	if kb, err := h.meminfo("MemAvailable"); err == nil {
		mb := kb / 1024
		r.MemAvailMB = &mb
	}
	return r
}

// cpuTimes returns the idle time (idle and iowait) and the total time of
// all CPUs, in clock ticks.
func (h *host) cpuTimes() (idle, total uint64, err error) {
	f, err := os.Open(filepath.Join(h.proc, "stat"))
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	line, err := bufio.NewReader(f).ReadString('\n')
	fields := strings.Fields(line)
	if err != nil || len(fields) < 6 || fields[0] != "cpu" {
		return 0, 0, errors.New("unexpected /proc/stat")
	}
	for i, s := range fields[1:] {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, 0, err
		}
		if i < 8 { // user to steal; guest time is already in user
			total += v
		}
		if i == 3 || i == 4 {
			idle += v
		}
	}
	return idle, total, nil
}

func (h *host) meminfo(key string) (int64, error) {
	b, err := os.ReadFile(filepath.Join(h.proc, "meminfo"))
	if err != nil {
		return 0, err
	}
	for line := range bytes.Lines(b) {
		if rest, ok := bytes.CutPrefix(line, []byte(key+":")); ok {
			return strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(string(rest)), " kB"), 10, 64)
		}
	}
	return 0, errors.New(key + " not in meminfo")
}

// certExpiry connects to Caddy as a phone would, by the app's name, and
// returns when its certificate expires. roots nil means the system's.
func certExpiry(ctx context.Context, addr, name string, roots *x509.CertPool) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	d := tls.Dialer{NetDialer: &net.Dialer{}, Config: &tls.Config{ServerName: name, RootCAs: roots}}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return time.Time{}, err
	}
	defer conn.Close()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates[0].NotAfter, nil
}
