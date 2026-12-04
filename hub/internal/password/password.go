// Package password hashes login passwords with Argon2id and stores them in
// the PHC string format, so the parameters can change later.
package password

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

type Params struct {
	Memory  uint32 // KiB
	Time    uint32 // passes
	Threads uint8
}

// Default takes about 0.3 s on the Pi under the hub's half-CPU cap. A second
// lane only adds time under that cap.
var Default = Params{Memory: 48 * 1024, Time: 2, Threads: 1}

const (
	MinLength = 12   // characters
	MaxLength = 1024 // bytes
	saltLen   = 16
	keyLen    = 32
)

var (
	ErrMalformed = errors.New("password: malformed hash")
	b64          = base64.RawStdEncoding
)

// Check applies the rules for a new password.
func Check(pw string) error {
	if utf8.RuneCountInString(pw) < MinLength {
		return fmt.Errorf("the password needs at least %d characters", MinLength)
	}
	if len(pw) > MaxLength {
		return fmt.Errorf("the password is longer than %d bytes", MaxLength)
	}
	return nil
}

// Read takes a password from the first line of r, as typed at a prompt.
func Read(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxLength+3))
	if err != nil {
		return "", err
	}
	line, _, _ := bytes.Cut(b, []byte("\n"))
	if len(line) == 0 {
		return "", errors.New("no password on standard input")
	}
	return string(bytes.TrimSuffix(line, []byte("\r"))), nil
}

func Hash(pw string, p Params) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, p.Time, p.Memory, p.Threads, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.Memory, p.Time, p.Threads, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// Verify reports whether pw matches the hash, in constant time.
func Verify(pw, phc string) (bool, error) {
	p, salt, key, err := parse(phc)
	if err != nil {
		return false, err
	}
	got := argon2.IDKey([]byte(pw), salt, p.Time, p.Memory, p.Threads, uint32(len(key)))
	return subtle.ConstantTimeCompare(got, key) == 1, nil
}

// NeedsRehash reports whether a hash was made with other parameters.
func NeedsRehash(phc string, p Params) bool {
	got, _, _, err := parse(phc)
	return err != nil || got != p
}

func parse(phc string) (p Params, salt, key []byte, err error) {
	f := strings.Split(phc, "$")
	if len(f) != 6 || f[0] != "" || f[1] != "argon2id" || f[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return p, nil, nil, ErrMalformed
	}
	if _, err := fmt.Sscanf(f[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &p.Threads); err != nil {
		return p, nil, nil, ErrMalformed
	}
	// Bounds keep a damaged row from asking for gigabytes.
	if p.Threads == 0 || p.Time == 0 || p.Time > 10 || p.Memory < 8*uint32(p.Threads) || p.Memory > 256*1024 {
		return p, nil, nil, ErrMalformed
	}
	if salt, err = b64.DecodeString(f[4]); err != nil || len(salt) < 8 {
		return p, nil, nil, ErrMalformed
	}
	if key, err = b64.DecodeString(f[5]); err != nil || len(key) < 16 {
		return p, nil, nil, ErrMalformed
	}
	return p, salt, key, nil
}
