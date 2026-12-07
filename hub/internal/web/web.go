// Package web serves the app: login, pages, and the files that make it
// installable on a phone.
package web

import (
	"bytes"
	"embed"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"time"

	"dogwatch/hub/internal/password"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

//go:embed templates
var templateFiles embed.FS

// No inline script or style anywhere, so the policy needs no exceptions.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; " +
	"connect-src 'self'; manifest-src 'self'; worker-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

type Config struct {
	Store       *store.Store
	Now         func() time.Time // nil: time.Now
	Password    password.Params  // zero: password.Default
	Push        *push.Sender     // nil: notifications are off
	PushChanged func()           // called after push addresses change
	Health      HealthFunc       // nil: the health page says checks aren't running
	Live        Live             // nil: monitoring shows as off, without updates
}

type server struct {
	st        *store.Store
	now       func() time.Time
	params    password.Params
	pages     map[string]*template.Template
	fragments *template.Template // parts of pages that live updates replace
	accounts  *limiter
	addrs     *limiter
	hashSlot  chan struct{} // one Argon2id hash at a time keeps memory inside the cap
	dummy     string        // checked for unknown usernames, so they take as long
	push      *push.Sender
	changed   func()

	healthReport HealthFunc
	live         Live
}

func New(cfg Config) http.Handler {
	s := &server{
		st:       cfg.Store,
		now:      cfg.Now,
		params:   cfg.Password,
		accounts: newLimiter(accountFailures, lockout),
		addrs:    newLimiter(addressFailures, lockout),
		hashSlot: make(chan struct{}, 1),
		push:     cfg.Push,
		changed:  cfg.PushChanged,

		healthReport: cfg.Health,
		live:         cfg.Live,
	}
	if s.changed == nil {
		s.changed = func() {}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.params == (password.Params{}) {
		s.params = password.Default
	}
	s.pages, s.fragments = parsePages()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.authed(s.logout))
	mux.HandleFunc("GET /{$}", s.authed(s.home))
	mux.HandleFunc("GET /updates", s.authed(s.updates))
	mux.HandleFunc("GET /health", s.authed(s.health))
	mux.HandleFunc("GET /settings", s.authed(s.settings))
	mux.HandleFunc("POST /settings/sessions/{id}/revoke", s.authed(s.revoke))
	mux.HandleFunc("POST /settings/password", s.authed(s.changePassword))
	mux.HandleFunc("POST /settings/push", s.authed(s.pushOn))
	mux.HandleFunc("POST /settings/push/off", s.authed(s.pushOff))
	mux.HandleFunc("POST /settings/push/{id}/test", s.authed(s.pushTest))
	mux.HandleFunc("GET /static/{name}", serveStatic)
	mux.HandleFunc("GET /manifest.webmanifest", serveRootFile("manifest.webmanifest", "application/manifest+json"))
	mux.HandleFunc("GET /sw.js", serveRootFile("sw.js", "text/javascript; charset=utf-8"))
	return securityHeaders(http.NewCrossOriginProtection().Handler(mux))
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", contentSecurityPolicy)
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
}

type page struct {
	Title     string
	Nav       string      // the current section, for the menu
	User      *store.User // nil when logged out
	Error     string
	Notice    string
	Device    string // login form
	DeviceApp string // login form, when opened from the Home Screen
	Sessions  []sessionRow
	MinLength int
	Push      *pushView // nil when notifications are off on the hub
	Health    *Health
	Live      LiveView
}

type sessionRow struct {
	store.Session
	Current bool
}

func parsePages() (pages map[string]*template.Template, fragments *template.Template) {
	funcs := template.FuncMap{
		"static":    staticURL,
		"when":      func(t time.Time) string { return t.Local().Format("2 Jan 2006, 15:04") },
		"clock":     func(t time.Time) string { return t.Local().Format("15:04") },
		"stateName": func(s string) string { return stateNames[s] },
		"soundName": func(s string) string { return soundNames[s] },
	}
	pages = map[string]*template.Template{}
	for _, name := range []string{"login", "home", "health", "settings"} {
		pages[name] = template.Must(template.New(name).Funcs(funcs).
			ParseFS(templateFiles, "templates/layout.html", "templates/live.html", "templates/"+name+".html"))
	}
	fragments = template.Must(template.New("fragments").Funcs(funcs).ParseFS(templateFiles, "templates/live.html"))
	return pages, fragments
}

func (s *server) render(w http.ResponseWriter, status int, name string, p page) {
	var b bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&b, "layout", p); err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	b.WriteTo(w)
}

// fail logs an internal error, never request details, and answers 500.
func (s *server) fail(w http.ResponseWriter, err error) {
	slog.Error("request failed", "err", err)
	http.Error(w, "Something went wrong. Try again.", http.StatusInternalServerError)
}

func (s *server) event(r *http.Request, at time.Time, userID int64, kind, detail string) {
	if err := s.st.AddUserEvent(r.Context(), at, userID, kind, detail); err != nil {
		slog.Error("recording a system event failed", "err", err)
	}
}

func (s *server) home(w http.ResponseWriter, _ *http.Request, a auth) {
	s.render(w, http.StatusOK, "home", page{Title: "Live", Nav: "live", User: &a.user, Live: s.liveView()})
}
