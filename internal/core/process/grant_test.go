package process

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestGrantScript(t *testing.T) {
	s := GrantScript("/usr/sbin/setcap", "/usr/local/bin/sing-box")
	for _, want := range []string{
		"cap_net_admin,cap_net_raw=ep",
		"'/usr/sbin/setcap' cap_net_admin,cap_net_raw=ep '/usr/local/bin/sing-box'",
		"echo ratbox-grant-ok",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q:\n%s", want, s)
		}
	}
}

func TestSetCapsWipesPasswordOnEarlyFailure(t *testing.T) {
	t.Setenv("PATH", "")
	password := []byte("synthetic-password")
	if err := RunSetCapsSudo("unused", password); err == nil {
		t.Fatal("missing tools unexpectedly succeeded")
	}
	if !bytes.Equal(password, make([]byte, len(password))) {
		t.Fatal("password was not wiped after an early error")
	}
}

func TestSudoPolicyFailureIsNotWrongPassword(t *testing.T) {
	if IsAuthError(errors.New("user is not in the sudoers file")) {
		t.Fatal("sudo policy failure must not trigger password retries")
	}
}

func TestShQuote(t *testing.T) {
	// "a b'c" must become 'a b'\''c' (POSIX single-quote escaping)
	want := "'a b'\\''c'"
	if got := shQuote("a b'c"); got != want {
		t.Errorf("shQuote = %q, want %q", got, want)
	}
}
