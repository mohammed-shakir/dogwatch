package password

import (
	"strings"
	"testing"
)

var cheap = Params{Memory: 64, Time: 1, Threads: 1}

func TestHashAndVerify(t *testing.T) {
	h, err := Hash("correct horse battery", cheap)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Errorf("hash %q is not in PHC format", h)
	}
	if ok, err := Verify("correct horse battery", h); !ok || err != nil {
		t.Errorf("the right password: %v, %v", ok, err)
	}
	if ok, _ := Verify("correct horse batterY", h); ok {
		t.Error("a wrong password matched")
	}
	h2, _ := Hash("correct horse battery", cheap)
	if h == h2 {
		t.Error("two hashes of one password are equal; the salt isn't random")
	}
}

func TestParamsAndRehash(t *testing.T) {
	h, _ := Hash("correct horse battery", cheap)
	if NeedsRehash(h, cheap) {
		t.Error("a current hash needs a rehash")
	}
	if !NeedsRehash(h, Default) {
		t.Error("a hash with other parameters doesn't need a rehash")
	}
	bad := []string{
		"",
		"plain text",
		"$argon2i$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=16$m=64,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=999999999,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=64,t=0,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=64,t=1,p=1$!!!$a2V5a2V5a2V5a2V5a2V5a2V5",
	}
	for _, b := range bad {
		if _, err := Verify("x", b); err == nil {
			t.Errorf("Verify accepted %q", b)
		}
		if !NeedsRehash(b, cheap) {
			t.Errorf("NeedsRehash(%q) is false", b)
		}
	}
}

func TestCheck(t *testing.T) {
	for pw, ok := range map[string]bool{
		"elevenchars":                false,
		"twelve chars":               true,
		"ålänningår12":               true, // 12 characters, more bytes
		strings.Repeat("x", 1024):    true,
		strings.Repeat("x", 1025):    false,
		strings.Repeat("åäö", 4)[:6]: false,
	} {
		if err := Check(pw); (err == nil) != ok {
			t.Errorf("Check(%d bytes): %v", len(pw), err)
		}
	}
}

func TestRead(t *testing.T) {
	for in, want := range map[string]string{
		"secret phrase\n":         "secret phrase",
		"secret phrase\r\n":       "secret phrase",
		"secret phrase":           "secret phrase",
		"  spaces kept  \nnext\n": "  spaces kept  ",
	} {
		if got, err := Read(strings.NewReader(in)); err != nil || got != want {
			t.Errorf("Read(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "\n"} {
		if _, err := Read(strings.NewReader(in)); err == nil {
			t.Errorf("Read(%q) succeeded", in)
		}
	}
	long, err := Read(strings.NewReader(strings.Repeat("x", 5000)))
	if err != nil || Check(long) == nil {
		t.Errorf("a 5000-byte password passed: %d bytes, %v", len(long), err)
	}
}
