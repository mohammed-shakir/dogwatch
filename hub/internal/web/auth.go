package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"dogwatch/hub/internal/password"
	"dogwatch/hub/internal/store"
)

const (
	cookieName = "__Host-dogwatch"
	sessionTTL = 90 * 24 * time.Hour // without use
	touchEvery = 10 * time.Minute    // the most often last_seen is written
	maxForm    = 16 << 10
	hashWait   = 15 * time.Second

	accountFailures = 5  // per account, then a lockout
	addressFailures = 20 // per address, across accounts
	lockout         = 15 * time.Minute
)

var errBusy = errors.New("the password check is busy")

type auth struct {
	session store.Session
	user    store.User
}

// authed passes the request on only with a live session; anything else goes
// to the login page.
func (s *server) authed(h func(http.ResponseWriter, *http.Request, auth)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.current(w, r)
		if !ok {
			to := "/login"
			if r.Method == http.MethodGet && r.URL.Path != "/" {
				to += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
		h(w, r, a)
	}
}

func (s *server) current(w http.ResponseWriter, r *http.Request) (auth, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return auth{}, false
	}
	a, err := s.session(r.Context(), c.Value)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Error("loading a session failed", "err", err)
		}
		return auth{}, false
	}
	now, se := s.now(), a.session
	if now.Sub(se.LastSeenAt) >= touchEvery {
		expires := now.Add(sessionTTL)
		if err := s.st.TouchSession(r.Context(), se.ID, now, expires); err != nil {
			slog.Error("updating a session failed", "err", err)
		} else {
			se.LastSeenAt, se.ExpiresAt = now, expires
			setCookie(w, c.Value, sessionTTL)
		}
	}
	return auth{se, a.user}, true
}

// session finds the live session a cookie's value names, without touching
// it or logging. A value that names none gives store.ErrNotFound.
func (s *server) session(ctx context.Context, value string) (auth, error) {
	token, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(token) != 32 {
		return auth{}, store.ErrNotFound
	}
	se, u, err := s.st.SessionByToken(ctx, tokenHash(token), s.now())
	if err != nil {
		return auth{}, err
	}
	return auth{se, u}, nil
}

func tokenHash(token []byte) []byte {
	h := sha256.Sum256(token)
	return h[:]
}

func setCookie(w http.ResponseWriter, value string, maxAge time.Duration) {
	c := &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: int(maxAge.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if maxAge < 0 {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := localPath(r.URL.Query().Get("next"))
	if _, ok := s.current(w, r); ok {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	browser, app := deviceNames(r.UserAgent())
	s.render(w, http.StatusOK, "login", page{Title: "Log in", Device: browser, DeviceApp: app, Next: next})
}

// localPath is a page of this site to go to after logging in, such as the
// one a push links to; anything else is the Live page.
func localPath(v string) string {
	if !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.ContainsFunc(v, func(r rune) bool {
		return r == '\\' || unicode.IsControl(r) || unicode.IsSpace(r)
	}) {
		return "/"
	}
	if u, err := url.Parse(v); err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "/"
	}
	return v
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request.", http.StatusBadRequest)
		return
	}
	username := strings.ToLower(strings.TrimSpace(r.PostFormValue("username")))
	pw := r.PostFormValue("password")
	device := cleanDevice(r.PostFormValue("device"), r.UserAgent())
	addr := clientAddr(r)
	now := s.now()
	// The username isn't filled in again: it may be a password typed in the wrong field.
	next := localPath(r.PostFormValue("next"))
	p := page{Title: "Log in", Device: device, Next: next}

	if wait := max(s.accounts.blocked(username, now), s.addrs.blocked(addr, now)); wait > 0 {
		s.tooMany(w, "login", p, wait)
		return
	}
	u, hash, err := s.st.UserByName(r.Context(), username)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	known := err == nil
	ok, err := s.check(r.Context(), pw, hash, u.ID)
	if err != nil {
		s.busy(w, err)
		return
	}
	if !ok || !known {
		// Nor is the typed username stored.
		s.event(r, now, u.ID, "login_failed", "from "+addr)
		lockedAccount := s.accounts.fail(username, now)
		lockedAddress := s.addrs.fail(addr, now)
		if lockedAccount {
			s.event(r, now, u.ID, "login_locked", "account, from "+addr)
		}
		if lockedAddress {
			s.event(r, now, 0, "login_locked", "address "+addr)
		}
		if lockedAccount || lockedAddress {
			s.tooMany(w, "login", p, lockout)
			return
		}
		p.Error = "Wrong username or password."
		s.render(w, http.StatusUnauthorized, "login", p)
		return
	}
	s.accounts.reset(username)

	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		s.fail(w, err)
		return
	}
	if _, err := s.st.CreateSession(r.Context(), now, u.ID, tokenHash(token), device, now.Add(sessionTTL)); err != nil {
		s.fail(w, err)
		return
	}
	setCookie(w, base64.RawURLEncoding.EncodeToString(token), sessionTTL)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// check verifies a password, taking the hash slot. An empty hash (an unknown
// username) is checked against a dummy, so it takes as long and never matches.
// A match on old parameters is rehashed with the current ones.
func (s *server) check(ctx context.Context, pw, hash string, userID int64) (bool, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if hash == "" {
		if s.dummy == "" {
			if s.dummy, err = password.Hash(rand.Text(), s.params); err != nil {
				return false, err
			}
		}
		_, err := password.Verify(pw, s.dummy)
		return false, err
	}
	ok, err := password.Verify(pw, hash)
	if ok && password.NeedsRehash(hash, s.params) {
		if h, err := password.Hash(pw, s.params); err == nil {
			err = s.st.Rehash(ctx, userID, h)
			if err != nil {
				slog.Error("storing a rehashed password failed", "err", err)
			}
		}
	}
	return ok, err
}

func (s *server) hash(ctx context.Context, pw string) (string, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return password.Hash(pw, s.params)
}

func (s *server) acquire(ctx context.Context) (func(), error) {
	t := time.NewTimer(hashWait)
	defer t.Stop()
	select {
	case s.hashSlot <- struct{}{}:
		return func() { <-s.hashSlot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, errBusy
	}
}

func (s *server) busy(w http.ResponseWriter, err error) {
	if errors.Is(err, errBusy) || errors.Is(err, context.Canceled) {
		http.Error(w, "Busy. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	s.fail(w, err)
}

func (s *server) tooMany(w http.ResponseWriter, name string, p page, wait time.Duration) {
	p.Error = tryAgain(wait)
	s.render(w, http.StatusTooManyRequests, name, p)
}

func tryAgain(wait time.Duration) string {
	return fmt.Sprintf("Too many failed attempts. Try again in %d minutes.", int(math.Ceil(wait.Minutes())))
}

func (s *server) logout(w http.ResponseWriter, r *http.Request, a auth) {
	err := s.st.RevokeSession(r.Context(), s.now(), a.user.ID, a.session.ID, "logout")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	s.changed()
	s.closeStreams(a.session.ID)
	setCookie(w, "", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// clientAddr is the phone's address. Only Caddy can reach the hub, and Caddy
// replaces any X-Forwarded-For a client sends, so its last entry is Caddy's.
func clientAddr(r *http.Request) string {
	if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
		f := strings.Split(v[len(v)-1], ",")
		if a := strings.TrimSpace(f[len(f)-1]); a != "" {
			return a
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// deviceNames suggests names for the login form: one for a browser and, on a
// phone, one for the app opened from the Home Screen, which app.js picks when
// the page runs standalone.
func deviceNames(ua string) (browser, app string) {
	switch {
	case strings.Contains(ua, "iPhone"):
		return "iPhone Safari", "iPhone app"
	case strings.Contains(ua, "iPad"):
		return "iPad Safari", "iPad app"
	case strings.Contains(ua, "Android"):
		return "Android", "Android app"
	case strings.Contains(ua, "Macintosh"), strings.Contains(ua, "Windows"), strings.Contains(ua, "Linux"), strings.Contains(ua, "CrOS"):
		return "Laptop", ""
	}
	return "Browser", ""
}

// cleanDevice keeps a typed device name printable and short.
func cleanDevice(v, ua string) string {
	v = strings.Join(strings.FieldsFunc(v, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }), " ")
	if r := []rune(v); len(r) > 40 {
		v = string(r[:40])
	}
	if v == "" {
		v, _ = deviceNames(ua)
	}
	return v
}

// limiter counts failed attempts per key. maxFailures within the window lock
// the key out for the window. State is in memory, so a restart clears it.
type limiter struct {
	mu          sync.Mutex
	maxFailures int
	window      time.Duration
	keys        map[string]*strikes
}

type strikes struct {
	n           int
	first, till time.Time
}

func newLimiter(maxFailures int, window time.Duration) *limiter {
	return &limiter{maxFailures: maxFailures, window: window, keys: map[string]*strikes{}}
}

// blocked returns how long key stays locked out.
func (l *limiter) blocked(key string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.keys[key]; s != nil && now.Before(s.till) {
		return s.till.Sub(now)
	}
	return 0
}

// fail counts a failure and reports whether it locked key out.
func (l *limiter) fail(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.keys) >= 10000 {
		l.prune(now)
	}
	s := l.keys[key]
	if s == nil || now.Sub(s.first) >= l.window {
		s = &strikes{first: now}
		l.keys[key] = s
	}
	s.n++
	if s.n < l.maxFailures {
		return false
	}
	s.n, s.first, s.till = 0, now, now.Add(l.window)
	return true
}

func (l *limiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.keys, key)
}

func (l *limiter) prune(now time.Time) {
	for k, s := range l.keys {
		if now.Sub(s.first) >= l.window && !now.Before(s.till) {
			delete(l.keys, k)
		}
	}
	if len(l.keys) >= 10000 { // keep memory bounded, whatever comes
		clear(l.keys)
	}
}
