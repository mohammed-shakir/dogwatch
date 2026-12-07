// Package push sends Web Push messages and keeps the two files the restart
// notice needs outside the encrypted container: the push key and the phones'
// push addresses.
package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/SherClockHolmes/webpush-go"
)

const (
	keyFile     = "vapid.json"
	addressFile = "subscriptions.json"

	// Every message is padded to this size, so its length tells the push
	// service nothing about its text.
	recordSize = 2048
)

var ErrNoKey = errors.New("there is no push key; create it with hub push init")

// Keys is the hub's push key pair and the contact sent with every message.
type Keys struct {
	Subject    string `json:"subject"`
	PublicKey  string `json:"public_key"`
	PrivateKey string `json:"private_key"`
}

// Address is where a phone receives pushes. The address file holds nothing
// else: no names, no accounts, no history.
type Address struct {
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
}

// Message is the payload the service worker shows.
type Message struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	// On the phone, a newer notification with the same tag replaces the one
	// shown.
	Tag string `json:"tag,omitempty"`
	// Where the phone reports that the push arrived.
	Receipt string `json:"receipt,omitempty"`
	// At the push service, a newer message with the same topic replaces one
	// still waiting for a phone that is off. It isn't part of the payload,
	// so the push service reads it: it must say nothing about the home.
	Topic string `json:"-"`
}

// Lifetimes at the push service, for a phone that is off.
const (
	AlertTTL  = 10 * time.Minute
	NoticeTTL = 24 * time.Hour
)

// Init creates the push key pair once. It never replaces a key: phones
// subscribed with the old one would stop receiving pushes.
func Init(dir, subject string) (Keys, error) {
	if u, err := url.Parse(subject); err != nil || u.Scheme != "https" || u.Host == "" {
		return Keys{}, errors.New("the subject is the app's address, such as https://example.org:8443")
	}
	private, public, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return Keys{}, err
	}
	k := Keys{Subject: subject, PublicKey: public, PrivateKey: private}
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return Keys{}, err
	}
	f, err := os.OpenFile(filepath.Join(dir, keyFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return Keys{}, errors.New("a push key already exists; replacing it would cut off every subscribed phone")
	}
	if err != nil {
		return Keys{}, err
	}
	_, err = f.Write(append(b, '\n'))
	err = errors.Join(err, f.Sync(), f.Close())
	return k, err
}

func LoadKeys(dir string) (Keys, error) {
	b, err := os.ReadFile(filepath.Join(dir, keyFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Keys{}, ErrNoKey
	}
	if err != nil {
		return Keys{}, err
	}
	var k Keys
	if err := json.Unmarshal(b, &k); err != nil {
		return Keys{}, fmt.Errorf("reading the push key: %w", err)
	}
	if k.Subject == "" || k.PublicKey == "" || len(k.PrivateKey) == 0 {
		return Keys{}, errors.New("the push key file is incomplete")
	}
	return k, nil
}

// WriteAddresses replaces the address file in one step, so the restart
// notice never reads half a file.
func WriteAddresses(dir string, list []Address) error {
	if list == nil {
		list = []Address{}
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, addressFile+".*") // mode 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(b, '\n'))
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = os.Rename(tmp, filepath.Join(dir, addressFile))
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// ReadAddresses returns the addresses in the file; none if there is no file.
func ReadAddresses(dir string) ([]Address, error) {
	b, err := os.ReadFile(filepath.Join(dir, addressFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Address
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("reading the push addresses: %w", err)
	}
	return list, nil
}

// The push services of the browsers the phones and the laptop use. Only
// their addresses are accepted, so a stored address can't point the hub at
// anything else, inside the home or out.
var pushHosts = []string{"web.push.apple.com", "fcm.googleapis.com", ".push.services.mozilla.com", ".notify.windows.com"}

// CheckAddress validates an address a browser sent and returns it with its
// keys in one encoding.
func CheckAddress(a Address) (Address, error) {
	u, err := url.Parse(a.Endpoint)
	if err != nil || len(a.Endpoint) > 2048 || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return Address{}, errors.New("the push address is not an https address")
	}
	host := u.Hostname()
	known := false
	for _, h := range pushHosts {
		if host == h || (strings.HasPrefix(h, ".") && strings.HasSuffix(host, h)) {
			known = true
		}
	}
	if !known {
		return Address{}, errors.New("the push address is not one of a known push service")
	}
	p256dh, err := decodeKey(a.P256dh)
	if err == nil {
		_, err = ecdh.P256().NewPublicKey(p256dh)
	}
	if err != nil {
		return Address{}, errors.New("the push address has an invalid key")
	}
	auth, err := decodeKey(a.Auth)
	if err != nil || len(auth) != 16 {
		return Address{}, errors.New("the push address has an invalid secret")
	}
	enc := base64.RawURLEncoding.EncodeToString
	return Address{Endpoint: a.Endpoint, P256dh: enc(p256dh), Auth: enc(auth)}, nil
}

func decodeKey(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// Result is the outcome of one attempt.
type Result struct {
	Status int // the push service's HTTP status; 0 if there was no answer
	Took   time.Duration
	Err    error // nil only when the push service accepted the message
}

func (r Result) OK() bool { return r.Err == nil }

// Gone means the phone dropped the subscription; the address is dead.
func (r Result) Gone() bool { return r.Status == http.StatusNotFound || r.Status == http.StatusGone }

// Temporary means trying again later may work: no answer, too many
// requests, or a fault at the push service.
func (r Result) Temporary() bool {
	return r.Err != nil && (r.Status == 0 || r.Status == http.StatusTooManyRequests || r.Status >= 500)
}

type Sender struct {
	keys   Keys
	client *http.Client
	// RetryWait is the first wait between attempts; it doubles up to a minute.
	RetryWait time.Duration
}

// NewSender sends with client, or with a client of its own if nil.
func NewSender(k Keys, client *http.Client) *Sender {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &Sender{keys: k, client: client, RetryWait: 2 * time.Second}
}

// PublicKey is what a browser subscribes with.
func (s *Sender) PublicKey() string { return s.keys.PublicKey }

// Send makes one attempt: urgent, so a locked phone shows it at once.
func (s *Sender) Send(ctx context.Context, a Address, m Message, ttl time.Duration) Result {
	payload, err := json.Marshal(m)
	if err != nil {
		return Result{Err: err}
	}
	start := time.Now()
	res, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
		Endpoint: a.Endpoint,
		Keys:     webpush.Keys{Auth: a.Auth, P256dh: a.P256dh},
	}, &webpush.Options{
		HTTPClient:      s.client,
		RecordSize:      recordSize,
		Subscriber:      s.keys.Subject,
		Topic:           m.Topic,
		TTL:             int(ttl.Seconds()),
		Urgency:         webpush.UrgencyHigh,
		VAPIDPublicKey:  s.keys.PublicKey,
		VAPIDPrivateKey: s.keys.PrivateKey,
	})
	r := Result{Took: time.Since(start), Err: err}
	if err != nil {
		return r
	}
	defer res.Body.Close()
	r.Status = res.StatusCode
	if res.StatusCode/100 != 2 {
		reason, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		r.Err = fmt.Errorf("the push service answered %s %s", res.Status, printable(reason))
	}
	return r
}

// SendUntil tries again while retry approves of a failure, until it is sent
// or ctx ends.
func (s *Sender) SendUntil(ctx context.Context, a Address, m Message, ttl time.Duration, retry func(Result) bool) Result {
	wait := s.RetryWait
	for {
		r := s.Send(ctx, a, m, ttl)
		if r.OK() || !retry(r) {
			return r
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return r
		case <-t.C:
		}
		wait = min(2*wait, time.Minute)
	}
}

// SendAll sends m to every address at once, each tried again as SendUntil
// does. The results are in the order of list.
func (s *Sender) SendAll(ctx context.Context, list []Address, m Message, ttl time.Duration, retry func(Result) bool) []Result {
	out := make([]Result, len(list))
	var wg sync.WaitGroup
	for i, a := range list {
		wg.Go(func() { out[i] = s.SendUntil(ctx, a, m, ttl, retry) })
	}
	wg.Wait()
	return out
}

// printable keeps an error text from a push service on one plain line.
func printable(b []byte) string {
	b = bytes.TrimSpace(b)
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, string(b))
}
