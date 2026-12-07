package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"dogwatch/hub/internal/password"
	"dogwatch/hub/internal/store"
)

var cheap = password.Params{Memory: 64, Time: 1, Threads: 1}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type harness struct {
	t     *testing.T
	dir   string
	st    *store.Store
	srv   *httptest.Server
	clock *clock
	seen  []string // every response body and header except Set-Cookie
	logs  *bytes.Buffer
}

type response struct {
	code   int
	body   string
	header http.Header
}

func newHarness(t *testing.T, params password.Params) *harness {
	t.Helper()
	return newHarnessWith(t, Config{Password: params})
}

// newHarnessWith starts the hub with cfg; the store, clock, and logs are the
// harness's own.
func newHarnessWith(t *testing.T, cfg Config) *harness {
	t.Helper()
	h := &harness{t: t, dir: t.TempDir(), clock: &clock{t: time.Date(2000, 1, 3, 12, 0, 0, 0, time.UTC)}, logs: &bytes.Buffer{}}
	var err error
	if h.st, err = store.Open(context.Background(), h.dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.st.Close() })
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(h.logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	cfg.Store, cfg.Now = h.st, h.clock.now
	h.srv = httptest.NewTLSServer(New(cfg))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) addUser(name, pw string) int64 {
	h.t.Helper()
	hash, err := password.Hash(pw, cheap)
	if err != nil {
		h.t.Fatal(err)
	}
	id, err := h.st.CreateUser(context.Background(), h.clock.now(), name, "Name of "+name, hash)
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

// browser returns a client with its own cookies that doesn't follow redirects.
func (h *harness) browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Transport: h.srv.Client().Transport, Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// do sends a request as a same-origin browser would, unless headers (name,
// value pairs) say otherwise.
func (h *harness) do(c *http.Client, method, path string, form url.Values, headers ...string) response {
	h.t.Helper()
	if form == nil {
		return h.send(c, method, path, "", nil, headers...)
	}
	return h.send(c, method, path, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), headers...)
}

func (h *harness) send(c *http.Client, method, path, contentType string, body io.Reader, headers ...string) response {
	h.t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+path, body)
	if err != nil {
		h.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	for k, v := range res.Header {
		if k != "Set-Cookie" {
			h.seen = append(h.seen, k+": "+strings.Join(v, ", "))
		}
	}
	h.seen = append(h.seen, string(b))
	return response{res.StatusCode, string(b), res.Header}
}

func (h *harness) login(c *http.Client, user, pw, device string, headers ...string) response {
	h.t.Helper()
	return h.do(c, "POST", "/login", url.Values{"username": {user}, "password": {pw}, "device": {device}}, headers...)
}

func (h *harness) mustLogin(c *http.Client, user, pw, device string) {
	h.t.Helper()
	if r := h.login(c, user, pw, device); r.code != http.StatusSeeOther || r.header.Get("Location") != "/" {
		h.t.Fatalf("login as %s: %d %s", user, r.code, r.body)
	}
}

func (h *harness) cookie(c *http.Client) string {
	u, _ := url.Parse(h.srv.URL)
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == cookieName {
			return ck.Value
		}
	}
	return ""
}

func (h *harness) count(q string, args ...any) int {
	h.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, "hub.db")+"?mode=ro")
	if err != nil {
		h.t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		h.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func expect(t *testing.T, what string, r response, code int, contains ...string) {
	t.Helper()
	if r.code != code {
		t.Errorf("%s: status %d, want %d", what, r.code, code)
	}
	for _, s := range contains {
		if !strings.Contains(r.body, s) {
			t.Errorf("%s: body lacks %q", what, s)
		}
	}
}

func TestPublicAndProtected(t *testing.T) {
	h := newHarness(t, cheap)
	c := h.browser()

	r := h.do(c, "GET", "/healthz", nil)
	expect(t, "healthz", r, 200, "ok")
	r = h.do(c, "GET", "/login", nil)
	expect(t, "login page", r, 200, `name="password"`, `value="iPhone Safari" data-app="iPhone app"`)
	if r.header.Get("Content-Security-Policy") != contentSecurityPolicy || r.header.Get("X-Content-Type-Options") != "nosniff" ||
		r.header.Get("Cache-Control") != "no-store" {
		t.Errorf("login page headers: %v", r.header)
	}

	r = h.do(c, "GET", "/manifest.webmanifest", nil)
	var m struct {
		Display string
		Icons   []struct{ Src, Purpose string }
	}
	if err := json.Unmarshal([]byte(r.body), &m); err != nil || r.header.Get("Content-Type") != "application/manifest+json" ||
		m.Display != "standalone" || len(m.Icons) != 3 {
		t.Errorf("manifest: %v %q %+v", err, r.header.Get("Content-Type"), m)
	}
	for _, ic := range m.Icons {
		if r := h.do(c, "GET", ic.Src, nil); r.code != 200 || r.header.Get("Content-Type") != "image/png" {
			t.Errorf("icon %s: %d %s", ic.Src, r.code, r.header.Get("Content-Type"))
		}
	}
	if r := h.do(c, "GET", "/sw.js", nil); r.code != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/javascript") {
		t.Errorf("service worker: %d %s", r.code, r.header.Get("Content-Type"))
	}
	versioned, _ := staticURL("app.css")
	if r := h.do(c, "GET", versioned, nil); r.code != 200 || !strings.Contains(r.header.Get("Cache-Control"), "immutable") {
		t.Errorf("versioned static file: %d %q", r.code, r.header.Get("Cache-Control"))
	}
	if r := h.do(c, "GET", "/static/app.css", nil); r.header.Get("Cache-Control") != "no-cache" {
		t.Errorf("unversioned static file: %q", r.header.Get("Cache-Control"))
	}

	for _, path := range []string{"/static/nothing.css", "/static/sw.js", "/live/mse/api/ws", "/nothing"} {
		if r := h.do(c, "GET", path, nil); r.code != 404 || r.header.Get("Content-Security-Policy") == "" {
			t.Errorf("GET %s: %d, CSP %q", path, r.code, r.header.Get("Content-Security-Policy"))
		}
	}
	// A page asked for without a session comes back after login.
	for _, req := range []struct{ method, path, to string }{
		{"GET", "/", "/login"}, {"GET", "/health", "/login?next=%2Fhealth"}, {"GET", "/settings", "/login?next=%2Fsettings"},
		{"POST", "/logout", "/login"}, {"POST", "/settings/password", "/login"}, {"POST", "/settings/sessions/1/revoke", "/login"},
		{"POST", "/monitoring", "/login"}, {"POST", "/settings/mute", "/login"},
		{"GET", "/events", "/login?next=%2Fevents"}, {"GET", "/events/sound/1", "/login?next=%2Fevents%2Fsound%2F1"},
		{"POST", "/events/sound/1/mute", "/login"}, {"GET", "/alerts/1", "/login?next=%2Falerts%2F1"},
		{"GET", "/media/sound/1/snapshot.jpg", "/login?next=%2Fmedia%2Fsound%2F1%2Fsnapshot.jpg"},
		{"GET", "/media/sound/1/clip.mp4", "/login?next=%2Fmedia%2Fsound%2F1%2Fclip.mp4"},
	} {
		if r := h.do(c, req.method, req.path, url.Values{}); r.code != 303 || r.header.Get("Location") != req.to {
			t.Errorf("%s %s without a session: %d %s", req.method, req.path, r.code, r.header.Get("Location"))
		}
	}
	if r := h.do(c, "POST", "/deliveries/1/received", url.Values{}); r.code != 401 {
		t.Errorf("POST /deliveries/1/received without a session: %d", r.code)
	}
	if r := h.do(c, "POST", "/healthz", nil); r.code != 405 {
		t.Errorf("POST /healthz: %d", r.code)
	}
}

func TestLogin(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	c := h.browser()

	expect(t, "wrong password", h.login(c, "alice", "wrong horse battery", "Phone"), 401, "Wrong username or password.")
	expect(t, "unknown user", h.login(c, "mallory", "correct horse battery", "Phone"), 401, "Wrong username or password.")
	if h.cookie(c) != "" {
		t.Fatal("a failed login set a cookie")
	}

	r := h.login(c, "  Alice ", "correct horse battery", "Kitchen\x00 phone")
	if r.code != 303 || r.header.Get("Location") != "/" {
		t.Fatalf("login: %d %s", r.code, r.body)
	}
	sc := r.header.Get("Set-Cookie")
	for _, attr := range []string{cookieName + "=", "Path=/", "Max-Age=7776000", "HttpOnly", "Secure", "SameSite=Lax"} {
		if !strings.Contains(sc, attr) {
			t.Errorf("cookie %q lacks %s", sc, attr)
		}
	}
	if strings.Contains(sc, "Domain=") {
		t.Errorf("a __Host- cookie has a domain: %q", sc)
	}
	expect(t, "home", h.do(c, "GET", "/", nil), 200, "Live", "Checking monitoring…")
	if r := h.do(c, "GET", "/login", nil); r.code != 303 || r.header.Get("Location") != "/" {
		t.Errorf("login page while logged in: %d", r.code)
	}
	expect(t, "settings", h.do(c, "GET", "/settings", nil), 200, "Kitchen phone", "this device", "Name of alice")

	// The database holds the token's SHA-256 and never the token.
	token, err := base64.RawURLEncoding.DecodeString(h.cookie(c))
	if err != nil || len(token) != 32 {
		t.Fatalf("cookie value: %v, %d bytes", err, len(token))
	}
	sum := sha256.Sum256(token)
	if h.count("SELECT count(*) FROM login_session WHERE token_hash = ?", sum[:]) != 1 {
		t.Error("the session's token hash isn't the cookie's SHA-256")
	}
	for _, f := range []string{"hub.db", "hub.db-wal"} {
		b, _ := os.ReadFile(filepath.Join(h.dir, f))
		if bytes.Contains(b, token) || bytes.Contains(b, []byte(h.cookie(c))) {
			t.Errorf("%s contains the session token", f)
		}
	}
	if h.count("SELECT count(*) FROM system_event WHERE kind = 'login' AND detail = 'Kitchen phone' AND user_id = 1") != 1 ||
		h.count("SELECT count(*) FROM system_event WHERE kind = 'login_failed'") != 2 {
		t.Error("logins aren't recorded")
	}
}

func TestLockout(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	h.addUser("bob", "another long password")
	c := h.browser()

	for i := 1; i <= accountFailures; i++ {
		want := 401
		if i == accountFailures {
			want = 429
		}
		expect(t, "wrong password", h.login(c, "alice", "guess", "Phone"), want)
	}
	expect(t, "right password while locked", h.login(c, "alice", "correct horse battery", "Phone"), 429, "Try again in 15 minutes")
	expect(t, "another account from the same address", h.login(h.browser(), "bob", "another long password", "Phone"), 303)
	h.clock.add(lockout)
	expect(t, "after the lockout", h.login(c, "alice", "correct horse battery", "Phone"), 303)
	if h.count("SELECT count(*) FROM system_event WHERE kind = 'login_locked' AND user_id = 1") != 1 {
		t.Error("the lockout wasn't recorded")
	}

	// Per address, across usernames. The last X-Forwarded-For entry is Caddy's.
	for i := 1; i <= addressFailures; i++ {
		r := h.login(h.browser(), "nobody"+strings.Repeat("x", i), "guess", "Phone", "X-Forwarded-For", "192.0.2.7")
		if want := map[bool]int{true: 429, false: 401}[i == addressFailures]; r.code != want {
			t.Fatalf("failure %d from one address: %d, want %d", i, r.code, want)
		}
	}
	expect(t, "right password from a blocked address", h.login(h.browser(), "bob", "another long password", "Phone", "X-Forwarded-For", "192.0.2.7"), 429)
	expect(t, "a forged first entry", h.login(h.browser(), "bob", "another long password", "Phone", "X-Forwarded-For", "192.0.2.99, 192.0.2.7"), 429)
	expect(t, "another address", h.login(h.browser(), "bob", "another long password", "Phone", "X-Forwarded-For", "192.0.2.8"), 303)
}

func TestCrossSiteRequests(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "Phone")

	for _, tc := range []struct {
		name, path string
		headers    []string
	}{
		{"cross-site login", "/login", []string{"Sec-Fetch-Site", "cross-site"}},
		{"cross-site logout", "/logout", []string{"Sec-Fetch-Site", "cross-site"}},
		{"same-site password change", "/settings/password", []string{"Sec-Fetch-Site", "same-site"}},
		{"foreign origin revoke", "/settings/sessions/1/revoke", []string{"Sec-Fetch-Site", "", "Origin", "https://evil.example"}},
	} {
		form := url.Values{"username": {"alice"}, "password": {"correct horse battery"}, "current": {"correct horse battery"},
			"new": {"a brand new password"}, "repeat": {"a brand new password"}}
		if r := h.do(c, "POST", tc.path, form, tc.headers...); r.code != 403 {
			t.Errorf("%s: %d, want 403", tc.name, r.code)
		}
	}
	expect(t, "the session after the attempts", h.do(c, "GET", "/", nil, "Sec-Fetch-Site", "cross-site"), 200)
	if h.count("SELECT count(*) FROM login_session WHERE revoked_at IS NULL") != 1 ||
		h.count("SELECT count(*) FROM system_event WHERE kind = 'password_changed'") != 0 {
		t.Error("a cross-site request changed something")
	}
}

var revokeForm = regexp.MustCompile(`/settings/sessions/(\d+)/revoke`)

func TestRevoke(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	h.addUser("bob", "another long password")
	phone, laptop, bob := h.browser(), h.browser(), h.browser()
	h.mustLogin(phone, "alice", "correct horse battery", "Phone")
	h.mustLogin(laptop, "alice", "correct horse battery", "Laptop")
	h.mustLogin(bob, "bob", "another long password", "Bob's phone")

	r := h.do(laptop, "GET", "/settings", nil)
	expect(t, "settings", r, 200, "Phone", "Laptop")
	if strings.Contains(r.body, "Bob") || strings.Count(r.body, "this device") != 1 {
		t.Error("the session list shows another account's sessions or marks two as current")
	}
	m := revokeForm.FindStringSubmatch(r.body)
	if m == nil {
		t.Fatal("no revoke form for the phone")
	}
	expect(t, "revoking another account's session", h.do(bob, "POST", m[0], url.Values{}), 404)
	expect(t, "revoking a session that doesn't exist", h.do(laptop, "POST", "/settings/sessions/999/revoke", url.Values{}), 404)

	r = h.do(laptop, "POST", m[0], url.Values{})
	if r.code != 303 || r.header.Get("Location") != "/settings?done=revoked" {
		t.Fatalf("revoke: %d %s", r.code, r.header.Get("Location"))
	}
	r = h.do(laptop, "GET", "/settings?done=revoked", nil)
	expect(t, "settings after revoking", r, 200, "The session was logged out.")
	if strings.Contains(r.body, "Phone") {
		t.Error("the revoked session is still listed")
	}
	if r := h.do(phone, "GET", "/", nil); r.code != 303 || r.header.Get("Location") != "/login" {
		t.Errorf("the revoked phone: %d", r.code)
	}
	expect(t, "bob after alice's revocation", h.do(bob, "GET", "/", nil), 200)

	r = h.do(laptop, "POST", "/logout", url.Values{})
	if r.code != 303 || r.header.Get("Location") != "/login" || !strings.Contains(r.header.Get("Set-Cookie"), "Max-Age=0") {
		t.Errorf("logout: %d %s %q", r.code, r.header.Get("Location"), r.header.Get("Set-Cookie"))
	}
	if h.count("SELECT count(*) FROM login_session WHERE revoked_at IS NULL") != 1 ||
		h.count("SELECT count(*) FROM system_event WHERE kind IN ('session_revoked', 'logout')") != 2 {
		t.Error("revocations aren't stored and recorded")
	}
}

func TestSessionExpiry(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	lastSeen := func() int { return h.count("SELECT last_seen_at / 1000 FROM login_session") }
	start := lastSeen()

	h.clock.add(5 * time.Minute)
	if r := h.do(c, "GET", "/", nil); r.code != 200 || r.header.Get("Set-Cookie") != "" || lastSeen() != start {
		t.Error("a request within 10 minutes wrote the session")
	}
	h.clock.add(5 * time.Minute)
	if r := h.do(c, "GET", "/", nil); r.code != 200 || r.header.Get("Set-Cookie") == "" || lastSeen() != start+600 {
		t.Error("a request after 10 minutes didn't extend the session")
	}
	h.clock.add(89 * 24 * time.Hour)
	expect(t, "after 89 days without use", h.do(c, "GET", "/", nil), 200)
	h.clock.add(sessionTTL + time.Minute)
	if r := h.do(c, "GET", "/", nil); r.code != 303 || r.header.Get("Location") != "/login" {
		t.Errorf("after 90 days without use: %d", r.code)
	}
}

func TestChangePassword(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	phone, laptop := h.browser(), h.browser()
	h.mustLogin(phone, "alice", "correct horse battery", "Phone")
	h.mustLogin(laptop, "alice", "correct horse battery", "Laptop")
	change := func(current, next, repeat string) response {
		return h.do(laptop, "POST", "/settings/password", url.Values{"current": {current}, "new": {next}, "repeat": {repeat}})
	}

	expect(t, "mismatch", change("correct horse battery", "a brand new password", "a brand new passw0rd"), 400, "don&#39;t match")
	expect(t, "too short", change("correct horse battery", "short", "short"), 400, "at least 12 characters")
	expect(t, "wrong current", change("not the password", "a brand new password", "a brand new password"), 401, "current password is wrong")
	r := change("correct horse battery", "a brand new password", "a brand new password")
	if r.code != 303 || r.header.Get("Location") != "/settings?done=password" {
		t.Fatalf("change: %d %s", r.code, r.body)
	}
	expect(t, "the changing session", h.do(laptop, "GET", "/settings?done=password", nil), 200, "Your password was changed")
	if r := h.do(phone, "GET", "/", nil); r.code != 303 {
		t.Error("the other session survived a password change")
	}
	expect(t, "old password", h.login(h.browser(), "alice", "correct horse battery", "Phone"), 401)
	expect(t, "new password", h.login(h.browser(), "alice", "a brand new password", "Phone"), 303)

	for range accountFailures - 1 {
		change("not the password", "a brand new password", "a brand new password")
	}
	expect(t, "wrong current passwords lock the account", change("not the password", "x a brand new password", "x a brand new password"), 429)
	expect(t, "login while locked", h.login(h.browser(), "alice", "a brand new password", "Phone"), 429)
}

func TestRehashOnLogin(t *testing.T) {
	stronger := password.Params{Memory: 128, Time: 2, Threads: 1}
	h := newHarness(t, stronger)
	h.addUser("alice", "correct horse battery") // hashed with cheap
	h.mustLogin(h.browser(), "alice", "correct horse battery", "Phone")
	_, hash, err := h.st.UserByName(context.Background(), "alice")
	if err != nil || password.NeedsRehash(hash, stronger) {
		t.Errorf("the hash wasn't upgraded at login: %v", err)
	}
	h.mustLogin(h.browser(), "alice", "correct horse battery", "Phone")
}

// No page, header, or log line may hold a password, a session token, or a
// hash of either.
func TestSecretsStayOut(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.login(c, "alice", "wrong horse battery", "Phone")
	h.login(c, "correct horse battery", "correct horse battery", "Phone") // the password typed as the username
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	token := h.cookie(c)
	h.do(c, "GET", "/", nil)
	h.do(c, "GET", "/settings", nil)
	h.do(c, "POST", "/settings/password", url.Values{"current": {"wrong horse battery"}, "new": {"a brand new password"}, "repeat": {"a brand new password"}})
	h.do(c, "POST", "/settings/password", url.Values{"current": {"correct horse battery"}, "new": {"a brand new password"}, "repeat": {"a brand new password"}})
	_, phc, _ := h.st.UserByName(context.Background(), "alice")
	h.do(c, "GET", "/settings?done=password", nil)
	h.do(c, "POST", "/logout", url.Values{})
	// A failing database makes the hub log errors; they must not carry input.
	h.st.Close()
	h.login(h.browser(), "alice", "a brand new password", "Phone")
	if !strings.Contains(h.logs.String(), "request failed") {
		t.Error("the failing database wasn't logged, so the log check proves nothing")
	}

	raw, _ := base64.RawURLEncoding.DecodeString(token)
	sum := sha256.Sum256(raw)
	secrets := []string{
		"correct horse battery", "wrong horse battery", "a brand new password",
		token, hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(sum[:]), base64.RawURLEncoding.EncodeToString(sum[:]),
		phc, phc[strings.LastIndex(phc, "$")+1:],
	}
	all := strings.Join(append(h.seen, h.logs.String()), "\n")
	for _, s := range secrets {
		if strings.Contains(all, s) {
			t.Errorf("a page, header, or log line contains %q", s)
		}
	}
	for _, page := range h.seen {
		if strings.Contains(page, "<script>") || strings.Contains(page, " style=") {
			t.Error("a page has inline script or style, which the content security policy blocks")
		}
	}
}

func TestCleanDevice(t *testing.T) {
	for in, want := range map[string]string{
		"  Kitchen   phone ":    "Kitchen phone",
		"tab\there\nnewline":    "tab here newline",
		"":                      "iPhone Safari",
		"\x00\x01":              "iPhone Safari",
		strings.Repeat("å", 50): strings.Repeat("å", 40),
	} {
		if got := cleanDevice(in, "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)"); got != want {
			t.Errorf("cleanDevice(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeviceNames(t *testing.T) {
	for ua, want := range map[string][2]string{
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1": {"iPhone Safari", "iPhone app"},
		"Mozilla/5.0 (Linux; Android 15; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36":                   {"Android", "Android app"},
		"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0":                                                                  {"Laptop", ""},
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36":                         {"Laptop", ""},
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15":                   {"Laptop", ""},
		"curl/8.11.0": {"Browser", ""},
	} {
		if b, a := deviceNames(ua); b != want[0] || a != want[1] {
			t.Errorf("deviceNames(%.40q) = %q, %q; want %q, %q", ua, b, a, want[0], want[1])
		}
	}

	// A desktop browser gets no app name, so app.js leaves the field alone.
	h := newHarness(t, cheap)
	r := h.do(h.browser(), "GET", "/login", nil, "User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0")
	expect(t, "desktop login page", r, 200, `value="Laptop" maxlength`)
	if strings.Contains(r.body, "data-app") {
		t.Error("the desktop login page suggests an app name")
	}
}
