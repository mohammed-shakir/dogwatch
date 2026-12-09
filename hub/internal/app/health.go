package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// Site is where the app is served, for the certificate check.
type Site struct {
	Origin string // https://APP_HOST:PORT; empty: the certificate isn't checked
	Caddy  string // where the hub reaches Caddy, such as caddy:8443
}

const (
	// Frigate publishes stats every minute; older ones are stale.
	statsFresh = 3 * time.Minute
	certEvery  = time.Hour
	certWarn   = 14 * 24 * time.Hour
	hotC       = 80.0 // where the Pi 5's firmware starts to throttle the CPU
)

// monitor takes the health samples every minute and prepares the health page.
type monitor struct {
	st    *store.Store
	state func() ingest.State // nil while recording is off
	watch *frigateWatch
	site  Site
	now   func() time.Time
	host  host
	rec   *continuousWatch

	mu      sync.Mutex
	reading hostReading
	certAt  time.Time
	certEnd time.Time
	certErr error
	dropped [2]int64 // messages, engine inputs
	failing bool
}

func newMonitor(st *store.Store, state func() ingest.State, watch *frigateWatch, site Site) *monitor {
	return &monitor{st: st, state: state, watch: watch, site: site, now: time.Now, host: host{proc: "/proc", sys: "/sys"},
		rec: &continuousWatch{st: st}}
}

// run reads the host at once, so the page has figures and the first sample
// has a CPU share, and takes a sample every minute after that.
func (m *monitor) run(ctx context.Context) {
	m.observe(ctx, m.now())
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.tick(ctx)
		}
	}
}

// observe reads the host, and checks the certificate when an hour has passed.
func (m *monitor) observe(ctx context.Context, now time.Time) hostReading {
	r := m.host.read()
	m.mu.Lock()
	m.reading = r
	checkCert := m.site.Origin != "" && (m.certAt.IsZero() || now.Sub(m.certAt) >= certEvery)
	m.mu.Unlock()
	if checkCert {
		m.checkCert(ctx, now)
	}
	return r
}

func (m *monitor) tick(ctx context.Context) {
	now := m.now()
	r := m.observe(ctx, now)
	err := m.st.AddHealthSamples(ctx, m.samples(ctx, now, r))
	m.mu.Lock()
	switch {
	case err != nil && !m.failing:
		slog.Error("recording health samples failed", "err", err)
	case err == nil && m.failing:
		slog.Info("recording health samples works again")
	}
	m.failing = err != nil
	m.mu.Unlock()
	_, cfg, _, _ := m.watch.snapshot()
	m.rec.check(ctx, now, cfg)

	if m.state != nil {
		s := m.state()
		for i, d := range []struct {
			kind, what string
			n          int64
		}{{"raw_dropped", "messages", s.Dropped}, {"inputs_dropped", "engine inputs", s.InputsDropped}} {
			if n := d.n - m.dropped[i]; n > 0 {
				if err := m.st.AddSystemEvent(ctx, now, d.kind, fmt.Sprintf("%d %s", n, d.what)); err != nil {
					slog.Error("recording a system event failed", "err", err)
				}
			}
			m.dropped[i] = d.n
		}
	}
}

func (m *monitor) checkCert(ctx context.Context, now time.Time) {
	end, err := time.Time{}, error(nil)
	u, perr := url.Parse(m.site.Origin)
	if perr != nil || u.Hostname() == "" {
		err = fmt.Errorf("the app's address %q isn't a URL", m.site.Origin)
	} else {
		end, err = certExpiry(ctx, m.site.Caddy, u.Hostname(), nil)
	}
	m.mu.Lock()
	m.certAt, m.certEnd, m.certErr = now, end, err
	m.mu.Unlock()
}

// samples is one host row, and one row per active camera.
func (m *monitor) samples(ctx context.Context, now time.Time, r hostReading) []store.HealthSample {
	h := store.HealthSample{At: now, CPUPct: r.CPUPct, TempC: r.TempC, MemAvailMB: r.MemAvailMB}
	if u, err := m.st.Usage(ctx); err == nil {
		free, db, raw := int64(u.DiskAvail>>20), u.DBBytes>>20, u.RawBytes>>20
		h.DiskFreeMB, h.DBMB, h.RawMB = &free, &db, &raw
	}
	out := []store.HealthSample{h}
	var s ingest.State
	if m.state != nil {
		s = m.state()
	}
	for _, c := range m.watch.registry() {
		if c.Status != "active" {
			continue
		}
		cs := store.HealthSample{At: now, CameraID: c.ID, Status: cameraStatus(s.Cameras[c.Key])}
		if st, ok := freshStats(s, now, c.Key); ok {
			cs.CameraFPS, cs.DetectFPS, cs.SkippedFPS = &st.CameraFPS, &st.DetectionFPS, &st.SkippedFPS
		}
		out = append(out, cs)
	}
	return out
}

// cameraStatus is the detect role's status, which turns disabled when
// monitoring is off, or the record role's.
func cameraStatus(roles map[string]string) string {
	for _, role := range []string{"detect", "record"} {
		if v := roles[role]; slices.Contains([]string{"online", "offline", "disabled"}, v) {
			return v
		}
	}
	return ""
}

func freshStats(s ingest.State, now time.Time, camera string) (frigate.CameraStats, bool) {
	if s.Stats == nil || now.Sub(s.StatsAt) > statsFresh {
		return frigate.CameraStats{}, false
	}
	st, ok := s.Stats.Cameras[camera]
	return st, ok
}

// report is the health page's content as of now.
func (m *monitor) report(ctx context.Context) web.Health {
	now := m.now()
	var h web.Health
	var s ingest.State
	if m.state != nil {
		s = m.state()
	}
	cams, cfg, cfgAt, cfgErr := m.watch.snapshot()
	h.Warnings = configWarnings(cams, cfg)
	if w := m.rec.warning(now); w != "" {
		h.Warnings = append(h.Warnings, w)
	}

	// Services.
	row := func(rows *[]web.HealthRow, label, value string, bad bool) {
		*rows = append(*rows, web.HealthRow{Label: label, Value: value, Bad: bad})
	}
	switch {
	case m.state == nil:
		row(&h.Services, "Broker", "not set up: the hub has no MQTT password", true)
	case s.Broker:
		row(&h.Services, "Broker", "connected since "+clock(s.BrokerSince, now), false)
	default:
		row(&h.Services, "Broker", joinNonEmpty("not connected since "+clock(s.BrokerSince, now), s.BrokerError), true)
	}
	switch s.Frigate {
	case "online":
		v := "online since " + clock(s.FrigateSince, now)
		if s.Stats != nil {
			v += ", version " + s.Stats.Service.Version
		}
		row(&h.Services, "Frigate", v, false)
	case "":
		row(&h.Services, "Frigate", "not heard from", true)
	default:
		row(&h.Services, "Frigate", s.Frigate+" since "+clock(s.FrigateSince, now), true)
	}
	if s.Profile != "" {
		row(&h.Services, "Frigate's profile", s.Profile, false)
	}
	switch {
	case m.watch.fr == nil:
		row(&h.Services, "Frigate's config", "not read", true)
	case cfgErr != nil && cfg == nil:
		row(&h.Services, "Frigate's config", "can't be read: "+cfgErr.Error(), true)
	case cfgErr != nil:
		row(&h.Services, "Frigate's config", "last read "+clock(cfgAt, now)+"; now: "+cfgErr.Error(), true)
	case cfg != nil:
		row(&h.Services, "Frigate's config", "read "+clock(cfgAt, now), false)
	}
	if m.state != nil {
		v := "working"
		if s.WriteError != "" {
			v = "failing: " + s.WriteError
		}
		if s.Dropped > 0 {
			v += fmt.Sprintf("; %d messages dropped since the hub started", s.Dropped)
		}
		row(&h.Services, "Recording", v, s.WriteError != "")
	}

	// Cameras: the registry's, then any only Frigate knows.
	known := map[string]bool{}
	for _, c := range cams {
		known[c.Key] = true
		if c.Status == "retired" {
			continue
		}
		v := c.Room + " · " + c.Status
		bad := false
		if c.Status == "active" {
			detail, b := cameraDetail(s, now, c.Key, cfg)
			v, bad = joinNonEmpty(v, detail), b
		}
		row(&h.Cameras, c.Name+" ("+c.Key+")", v, bad)
	}
	for _, name := range frigateCameras(cfg) {
		if !known[name] {
			detail, _ := cameraDetail(s, now, name, cfg)
			row(&h.Cameras, name, joinNonEmpty("in Frigate, not in the registry", detail), true)
		}
	}

	// The Pi.
	m.mu.Lock()
	r, certAt, certEnd, certErr := m.reading, m.certAt, m.certEnd, m.certErr
	m.mu.Unlock()
	if r.CPUPct != nil {
		row(&h.Pi, "CPU", fmt.Sprintf("%.0f%% over the last minute", *r.CPUPct), false)
	}
	if r.TempC != nil {
		row(&h.Pi, "Temperature", fmt.Sprintf("%.0f °C", *r.TempC), *r.TempC >= hotC)
	}
	if r.MemAvailMB != nil {
		row(&h.Pi, "Memory available", fmt.Sprintf("%d MB", *r.MemAvailMB), false)
	}
	set, err := m.st.Settings(ctx)
	if u, uerr := m.st.Usage(ctx); uerr == nil && err == nil {
		used := u.DiskUsedPct()
		row(&h.Pi, "Encrypted container", fmt.Sprintf("%.1f GB free, %.0f%% used", float64(u.DiskAvail)/(1<<30), used),
			used >= float64(set.Get("disk_warn_pct")))
		row(&h.Pi, "Database", fmt.Sprintf("%d MB of %d MB", u.DBBytes>>20, set.Get("db_max_mb")), u.DBBytes>>20 >= set.Get("db_max_mb"))
		row(&h.Pi, "Raw messages", fmt.Sprintf("%d MB of %d MB", u.RawBytes>>20, set.Get("raw_max_mb")), false)
	}
	if day, err := m.st.LastBackupDay(); err == nil {
		// Tonight's backup may not have run yet, but last night's should have.
		stale := day < now.In(time.Local).AddDate(0, 0, -1).Format(time.DateOnly)
		if day == "" {
			day = "none yet"
		}
		row(&h.Pi, "Last backup", day, stale)
	}
	switch {
	case m.site.Origin == "":
		row(&h.Pi, "Certificate", "not checked: the hub doesn't know the app's address", true)
	case certErr != nil:
		row(&h.Pi, "Certificate", "check failed "+clock(certAt, now)+": "+certErr.Error(), true)
	case !certEnd.IsZero():
		left := certEnd.Sub(now)
		row(&h.Pi, "Certificate", fmt.Sprintf("valid until %s (%d days)", certEnd.In(time.Local).Format("2 Jan 2006"), int(left.Hours()/24)), left < certWarn)
	}
	return h
}

// cameraDetail is Frigate's view of one camera: its roles' statuses and its
// frame rates. It is bad unless every role it reports is online. Where the
// detect input also records, Frigate's record status means nothing: the
// camera records while detect runs.
func cameraDetail(s ingest.State, now time.Time, name string, cfg *frigate.Config) (string, bool) {
	var parts []string
	shared := cfg != nil && cfg.Cameras[name].RecordsWithDetect()
	roles := make([]string, 0, len(s.Cameras[name]))
	for role := range s.Cameras[name] {
		if !shared || role != "record" {
			roles = append(roles, role)
		}
	}
	bad := len(roles) == 0
	sort.Strings(roles)
	for _, role := range roles {
		v := s.Cameras[name][role]
		parts = append(parts, role+" "+v)
		bad = bad || v != "online"
	}
	if shared && len(roles) > 0 {
		parts = append(parts, "records with detect")
	}
	if len(parts) == 0 {
		parts = append(parts, "no status from Frigate")
	}
	if st, ok := freshStats(s, now, name); ok {
		parts = append(parts, fmt.Sprintf("%.1f fps, detecting %.1f/s, skipping %.1f/s", st.CameraFPS, st.DetectionFPS, st.SkippedFPS))
	}
	return strings.Join(parts, ", "), bad
}

// configWarnings compares the registry with Frigate's config, for the
// mistakes that would break monitoring off or privacy.
func configWarnings(cams []store.Camera, cfg *frigate.Config) []string {
	if cfg == nil {
		return nil
	}
	var w []string
	if _, ok := cfg.Profiles["off"]; !ok {
		w = append(w, `Frigate has no "off" profile, so monitoring can't be turned off.`)
	}
	active := map[string]bool{}
	cameraNames := map[string]bool{} // the sorter takes these for cameras, never zones
	for _, c := range cams {
		active[c.Key] = c.Status == "active"
		cameraNames[c.Key] = true
	}
	for name := range cfg.Cameras {
		cameraNames[name] = true
	}
	for _, name := range frigateCameras(cfg) {
		c := cfg.Cameras[name]
		if !active[name] {
			w = append(w, fmt.Sprintf("Camera %s is in Frigate but not active in the registry.", name))
		}
		if off := c.Profiles["off"].Enabled; off == nil || *off {
			w = append(w, fmt.Sprintf(`Camera %s doesn't turn off in the "off" profile.`, name))
		}
		for _, label := range c.Audio.Listen {
			if label == "speech" || label == "yell" {
				w = append(w, fmt.Sprintf("Camera %s listens for %s.", name, label))
			}
		}
		if c.MQTT.Enabled {
			w = append(w, fmt.Sprintf("Camera %s sends snapshot images over MQTT.", name))
		}
		zones := make([]string, 0, len(c.Zones))
		for zone := range c.Zones {
			if cameraNames[zone] {
				zones = append(zones, zone)
			}
		}
		sort.Strings(zones)
		for _, zone := range zones {
			w = append(w, fmt.Sprintf("Zone %s on camera %s has a camera's name.", zone, name))
		}
	}
	for _, c := range cams {
		if c.Status == "active" {
			if _, ok := cfg.Cameras[c.Key]; !ok {
				w = append(w, fmt.Sprintf("Camera %s is active in the registry but not in Frigate.", c.Key))
			}
		}
	}
	return w
}

func frigateCameras(cfg *frigate.Config) []string {
	if cfg == nil {
		return nil
	}
	names := make([]string, 0, len(cfg.Cameras))
	for name := range cfg.Cameras {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// clock shows a time of today as 15:04, and an earlier one with its date.
func clock(t, now time.Time) string {
	t, now = t.In(time.Local), now.In(time.Local)
	if t.Format(time.DateOnly) == now.Format(time.DateOnly) {
		return t.Format("15:04")
	}
	return t.Format("2 Jan 15:04")
}

func joinNonEmpty(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ": ")
}
