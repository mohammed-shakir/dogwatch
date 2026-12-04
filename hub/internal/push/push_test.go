package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const subject = "https://hub.example:8443"

func testKeys(t *testing.T) Keys {
	t.Helper()
	k, err := Init(t.TempDir(), subject)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// phone is the browser's side of a subscription: the keys only it holds.
type phone struct {
	key  *ecdh.PrivateKey
	auth []byte
}

func newPhone(t *testing.T) phone {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return phone{key, []byte(rand.Text())[:16]}
}

func (p phone) address(endpoint string) Address {
	enc := base64.RawURLEncoding.EncodeToString
	return Address{Endpoint: endpoint, P256dh: enc(p.key.PublicKey().Bytes()), Auth: enc(p.auth)}
}

// decrypt undoes the aes128gcm encryption of RFC 8291 as the phone does,
// with nothing from the sender but the message itself.
func (p phone) decrypt(body []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, errors.New("too short for the header")
	}
	salt, rs, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	if len(body) < 21+idlen {
		return nil, errors.New("too short for the sender's key")
	}
	senderKey, records := body[21:21+idlen], body[21+idlen:]
	if len(records) > int(rs) {
		return nil, errors.New("more than one record")
	}
	pub, err := ecdh.P256().NewPublicKey(senderKey)
	if err != nil {
		return nil, err
	}
	secret, err := p.key.ECDH(pub)
	if err != nil {
		return nil, err
	}
	info := "WebPush: info\x00" + string(p.key.PublicKey().Bytes()) + string(senderKey)
	ikm, err := hkdf.Key(sha256.New, secret, p.auth, info, 32)
	if err != nil {
		return nil, err
	}
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, records, nil)
	if err != nil {
		return nil, err
	}
	// Padding is zeros after the last record's delimiter, 2.
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		return nil, errors.New("no last-record delimiter")
	}
	return plain[:len(plain)-1], nil
}

// checkVAPID verifies the Authorization header as a push service does: a
// JWT signed with the key it names, for this service, from our contact.
func checkVAPID(header string, k Keys, audience string, now time.Time) error {
	rest, ok := strings.CutPrefix(header, "vapid t=")
	token, key, ok2 := strings.Cut(rest, ", k=")
	if !ok || !ok2 {
		return errors.New("not a vapid header: " + header)
	}
	if key != k.PublicKey {
		return errors.New("the header names another key")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("not a JWT")
	}
	dec := base64.RawURLEncoding.DecodeString
	var head struct{ Alg string }
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	h, _ := dec(parts[0])
	c, _ := dec(parts[1])
	if json.Unmarshal(h, &head) != nil || json.Unmarshal(c, &claims) != nil || head.Alg != "ES256" {
		return errors.New("bad JWT header or claims")
	}
	if claims.Aud != audience || claims.Sub != subject {
		return errors.New("aud " + claims.Aud + ", sub " + claims.Sub)
	}
	if exp := time.Unix(claims.Exp, 0); !exp.After(now) || exp.After(now.Add(24*time.Hour)) {
		return errors.New("exp is outside the next 24 hours")
	}
	pubBytes, _ := dec(key)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pubBytes)
	if err != nil {
		return err
	}
	sig, _ := dec(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return errors.New("the signature doesn't verify")
	}
	return nil
}

// service is a fake push service that answers with the statuses queued in
// it, then 201.
type service struct {
	*httptest.Server
	mu       sync.Mutex
	statuses []int
	requests []*http.Request
	bodies   [][]byte
}

func newService(t *testing.T, statuses ...int) *service {
	s := &service{statuses: statuses}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests, s.bodies = append(s.requests, r), append(s.bodies, b)
		status := http.StatusCreated
		if len(s.statuses) > 0 {
			status, s.statuses = s.statuses[0], s.statuses[1:]
		}
		s.mu.Unlock()
		w.WriteHeader(status)
		if status >= 400 {
			io.WriteString(w, `{"reason":"Test"}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *service) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func newTestSender(t *testing.T, srv *service) (*Sender, Keys) {
	k := testKeys(t)
	s := NewSender(k, srv.Client())
	s.RetryWait = time.Millisecond
	return s, k
}

func TestSendDecrypts(t *testing.T) {
	srv := newService(t)
	s, k := newTestSender(t, srv)
	p := newPhone(t)
	m := Message{Title: "dogwatch", Body: "Barking, living room", URL: "/events/7", Topic: "bark-cam1"}

	r := s.Send(context.Background(), p.address(srv.URL+"/push/abc"), m, NoticeTTL)
	if !r.OK() || r.Status != http.StatusCreated {
		t.Fatalf("Send: %+v", r)
	}
	req, body := srv.requests[0], srv.bodies[0]
	for name, want := range map[string]string{
		"Content-Encoding": "aes128gcm", "TTL": "86400", "Urgency": "high", "Topic": "bark-cam1",
	} {
		if got := req.Header.Get(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if err := checkVAPID(req.Header.Get("Authorization"), k, srv.URL, time.Now()); err != nil {
		t.Errorf("VAPID: %v", err)
	}
	if len(body) != recordSize {
		t.Errorf("the body is %d bytes, want the padded %d", len(body), recordSize)
	}
	if bytes.Contains(body, []byte("Barking")) {
		t.Error("the text is readable on the wire")
	}

	plain, err := p.decrypt(body)
	if err != nil {
		t.Fatalf("the phone can't decrypt the push: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(plain, &got); err != nil {
		t.Fatalf("payload %q: %v", plain, err)
	}
	want := map[string]string{"title": "dogwatch", "body": "Barking, living room", "url": "/events/7"}
	if len(got) != len(want) || got["title"] != want["title"] || got["body"] != want["body"] || got["url"] != want["url"] {
		t.Errorf("decrypted %v, want %v", got, want)
	}

	// Another phone's keys don't open it.
	if _, err := newPhone(t).decrypt(body); err == nil {
		t.Error("another phone decrypted the push")
	}
}

func TestResults(t *testing.T) {
	for _, c := range []struct {
		status          int
		ok, gone, again bool
	}{
		{http.StatusCreated, true, false, false},
		{http.StatusGone, false, true, false},
		{http.StatusNotFound, false, true, false},
		{http.StatusTooManyRequests, false, false, true},
		{http.StatusServiceUnavailable, false, false, true},
		{http.StatusForbidden, false, false, false},
	} {
		srv := newService(t, c.status)
		s, _ := newTestSender(t, srv)
		r := s.Send(context.Background(), newPhone(t).address(srv.URL), Message{}, AlertTTL)
		if r.Status != c.status || r.OK() != c.ok || r.Gone() != c.gone || r.Temporary() != c.again {
			t.Errorf("%d: %+v ok %v gone %v temporary %v", c.status, r, r.OK(), r.Gone(), r.Temporary())
		}
		if !c.ok && !strings.Contains(r.Err.Error(), "Test") {
			t.Errorf("%d: the error lacks the service's reason: %v", c.status, r.Err)
		}
	}

	// No answer at all, as while the Pi's DNS is still starting.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	s := NewSender(testKeys(t), nil)
	if r := s.Send(context.Background(), newPhone(t).address("https://"+addr), Message{}, AlertTTL); r.OK() || r.Status != 0 || !r.Temporary() {
		t.Errorf("a closed port: %+v", r)
	}
}

func TestSendUntil(t *testing.T) {
	srv := newService(t, 503, 429, 201)
	s, _ := newTestSender(t, srv)
	if r := s.SendUntil(context.Background(), newPhone(t).address(srv.URL), Message{}, AlertTTL, Result.Temporary); !r.OK() || srv.count() != 3 {
		t.Errorf("after two temporary failures: %+v, %d attempts", r, srv.count())
	}

	srv = newService(t, 410, 201)
	s, _ = newTestSender(t, srv)
	if r := s.SendUntil(context.Background(), newPhone(t).address(srv.URL), Message{}, AlertTTL, Result.Temporary); !r.Gone() || srv.count() != 1 {
		t.Errorf("a dead address was tried %d times: %+v", srv.count(), r)
	}

	srv = newService(t, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503)
	s, _ = newTestSender(t, srv)
	s.RetryWait = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if r := s.SendUntil(ctx, newPhone(t).address(srv.URL), Message{}, AlertTTL, Result.Temporary); r.OK() || ctx.Err() == nil {
		t.Errorf("SendUntil returned %+v before its deadline", r)
	}

	// SendAll keeps the order of the addresses.
	srv = newService(t)
	s, _ = newTestSender(t, srv)
	list := []Address{newPhone(t).address(srv.URL + "/a"), newPhone(t).address("https://127.0.0.1:1/b"), newPhone(t).address(srv.URL + "/c")}
	got := s.SendAll(context.Background(), list, Message{}, AlertTTL, func(Result) bool { return false })
	if len(got) != 3 || !got[0].OK() || got[1].OK() || !got[2].OK() {
		t.Errorf("SendAll: %+v", got)
	}
}

func TestKeyFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadKeys(dir); !errors.Is(err, ErrNoKey) {
		t.Errorf("no key file: %v", err)
	}
	for _, bad := range []string{"http://hub.example:8443", "hub.example", "https://"} {
		if _, err := Init(dir, bad); err == nil {
			t.Errorf("Init took %q, which isn't the app's https address", bad)
		}
	}
	k, err := Init(dir, subject)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := LoadKeys(dir); err != nil || got != k {
		t.Errorf("LoadKeys: %+v, %v", got, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, keyFile)); fi.Mode().Perm() != 0o600 {
		t.Errorf("the key file has mode %v", fi.Mode().Perm())
	}
	if _, err := Init(dir, subject); err == nil {
		t.Error("Init replaced an existing key")
	}
	if got, _ := LoadKeys(dir); got != k {
		t.Error("the key changed")
	}
}

func TestAddressFile(t *testing.T) {
	dir := t.TempDir()
	if list, err := ReadAddresses(dir); list != nil || err != nil {
		t.Errorf("no file: %v, %v", list, err)
	}
	if err := WriteAddresses(dir, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, addressFile)); strings.TrimSpace(string(b)) != "[]" {
		t.Errorf("an empty list is written as %q", b)
	}
	want := []Address{{"https://web.push.apple.com/a", "k1", "s1"}, {"https://fcm.googleapis.com/b", "k2", "s2"}}
	if err := WriteAddresses(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAddresses(dir)
	if err != nil || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("ReadAddresses: %v, %v", got, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("files left behind: %v", entries)
	}
	if fi, _ := os.Stat(filepath.Join(dir, addressFile)); fi.Mode().Perm() != 0o600 {
		t.Errorf("the address file has mode %v", fi.Mode().Perm())
	}
}

func TestCheckAddress(t *testing.T) {
	p := newPhone(t)
	good := p.address("https://web.push.apple.com/QGuQyavXutnMH3")
	if got, err := CheckAddress(good); err != nil || got != good {
		t.Errorf("an Apple address: %+v, %v", got, err)
	}
	// Padded keys, as some browsers send them, come back in one encoding.
	padded := good
	padded.P256dh, padded.Auth = base64.URLEncoding.EncodeToString(p.key.PublicKey().Bytes()), base64.URLEncoding.EncodeToString(p.auth)
	if got, err := CheckAddress(padded); err != nil || got != good {
		t.Errorf("padded keys: %+v, %v", got, err)
	}
	for _, endpoint := range []string{
		"https://fcm.googleapis.com/fcm/send/x", "https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://wns2-par02p.notify.windows.com/w/?token=x", "https://web.push.apple.com:443/x",
	} {
		if _, err := CheckAddress(p.address(endpoint)); err != nil {
			t.Errorf("%s: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{
		"http://web.push.apple.com/x", "https://web.push.apple.com.evil.example/x", "https://evilweb.push.apple.com/x",
		"https://web.push.apple.com:8443/x", "https://:@web.push.apple.com/x", "https://192.0.2.1/x",
		"https://router.lan/x", "https://web.push.apple.com/" + strings.Repeat("x", 2048), "",
	} {
		if _, err := CheckAddress(p.address(endpoint)); err == nil {
			t.Errorf("%.60s was accepted", endpoint)
		}
	}
	bad := good
	bad.P256dh = base64.RawURLEncoding.EncodeToString(make([]byte, 65))
	if _, err := CheckAddress(bad); err == nil {
		t.Error("a key off the curve was accepted")
	}
	bad = good
	bad.Auth = base64.RawURLEncoding.EncodeToString(make([]byte, 8))
	if _, err := CheckAddress(bad); err == nil {
		t.Error("a short secret was accepted")
	}
}
