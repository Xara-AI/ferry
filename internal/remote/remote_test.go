package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/sshtest"
)

func setup(t *testing.T) (*sshtest.Server, Target) {
	t.Helper()
	srv := sshtest.New(t, t.TempDir())
	kp, err := keys.Generate("ferry:test")
	if err != nil {
		t.Fatal(err)
	}
	srv.Authorize(t, kp.Public)
	return srv, Target{Host: srv.Host(), Port: srv.Port(), User: "deploy", PrivateKey: kp.Private}
}

func otherHostKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := ssh.NewPublicKey(pub)
	return keys.FormatPublic(k)
}

func TestDial_RefusesUnconfirmedHostKey(t *testing.T) {
	srv, tgt := setup(t)
	_, err := Dial(context.Background(), tgt)
	var hk *HostKeyError
	if !errors.As(err, &hk) {
		t.Fatalf("err = %v, want HostKeyError", err)
	}
	if hk.Changed() || hk.Presented != srv.HostKey() {
		t.Errorf("hk = %+v", hk)
	}
	if srv.AuthAttempts() != 0 {
		t.Error("credentials were offered to an unconfirmed host")
	}
}

func TestDial_RefusesChangedHostKey(t *testing.T) {
	srv, tgt := setup(t)
	tgt.HostKey = otherHostKey(t)
	_, err := Dial(context.Background(), tgt)
	var hk *HostKeyError
	if !errors.As(err, &hk) || !hk.Changed() {
		t.Fatalf("err = %v, want changed HostKeyError", err)
	}
	if !strings.Contains(err.Error(), "changed") {
		t.Errorf("message = %q", err.Error())
	}
	if srv.AuthAttempts() != 0 {
		t.Error("credentials were offered to a host with a changed key")
	}
}

func TestProbe_UnconfirmedCapturesKeyWithoutAuth(t *testing.T) {
	srv, tgt := setup(t)
	res, err := Probe(context.Background(), tgt)
	if err != nil {
		t.Fatal(err)
	}
	if res.HostKey != srv.HostKey() || res.Confirmed || res.Client != nil {
		t.Errorf("res = %+v", res)
	}
	if srv.AuthAttempts() != 0 {
		t.Error("probe authenticated to an unconfirmed host")
	}
}

func TestProbe_ConfirmedLogsIn(t *testing.T) {
	srv, tgt := setup(t)
	tgt.HostKey = srv.HostKey()
	res, err := Probe(context.Background(), tgt)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Confirmed || res.AuthError != nil || res.Client == nil {
		t.Fatalf("res = %+v", res)
	}
	_ = res.Client.Close()
}

func TestProbe_ConfirmedButKeyNotAuthorized(t *testing.T) {
	srv, tgt := setup(t)
	other, _ := keys.Generate("")
	tgt.PrivateKey = other.Private
	tgt.HostKey = srv.HostKey()
	res, err := Probe(context.Background(), tgt)
	if err != nil {
		t.Fatal(err)
	}
	if res.AuthError == nil || res.Client != nil {
		t.Errorf("want auth error, got %+v", res)
	}
}

func TestProbe_Unreachable(t *testing.T) {
	_, tgt := setup(t)
	tgt.Port = 1
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Probe(ctx, tgt); err == nil {
		t.Error("want error for unreachable host")
	}
}

func TestRun(t *testing.T) {
	srv, tgt := setup(t)
	tgt.HostKey = srv.HostKey()
	c, err := Dial(context.Background(), tgt)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	var out bytes.Buffer
	code, err := c.Run(context.Background(), "echo out; echo err >&2; exit 3", "", 0, &out)
	if err != nil || code != 3 {
		t.Fatalf("code = %d err = %v", code, err)
	}
	if !strings.Contains(out.String(), "out") || !strings.Contains(out.String(), "err") {
		t.Errorf("output = %q", out.String())
	}

	out.Reset()
	if code, err := c.Run(context.Background(), `printf '%s %s' "$LC_ALL" "$LANG"`, "C.UTF-8", 0, &out); err != nil || code != 0 {
		t.Fatalf("code = %d err = %v", code, err)
	}
	if out.String() != "C.UTF-8 C.UTF-8" {
		t.Errorf("locale output = %q", out.String())
	}

	start := time.Now()
	_, err = c.Run(context.Background(), "sleep 10", "", 200*time.Millisecond, &out)
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("timeout did not return promptly")
	}
}

func TestSFTP(t *testing.T) {
	srv, tgt := setup(t)
	tgt.HostKey = srv.HostKey()
	c, err := Dial(context.Background(), tgt)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	s, err := c.SFTP()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MkdirAll("a/b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat("a/b"); err != nil {
		t.Error(err)
	}
}

func TestHostKeyState(t *testing.T) {
	a, b := otherHostKey(t), otherHostKey(t)
	cases := []struct {
		confirmed, seen, want string
	}{
		{"", "", HostKeyUnknown},
		{"", a, HostKeyPending},
		{a, "", HostKeyConfirmed},
		{a, a, HostKeyConfirmed},
		{a, b, HostKeyChanged},
	}
	for _, c := range cases {
		if got := HostKeyState(c.confirmed, c.seen); got != c.want {
			t.Errorf("HostKeyState(confirmed=%v, seen=%v) = %s, want %s", c.confirmed != "", c.seen != "", got, c.want)
		}
	}
}

func TestWithLocale(t *testing.T) {
	if got := WithLocale("ls", ""); got != "ls" {
		t.Errorf("got %q", got)
	}
	if got := WithLocale("ls", "C.UTF-8"); got != "export LC_ALL='C.UTF-8' LANG='C.UTF-8'; ls" {
		t.Errorf("got %q", got)
	}
	if got := ShellQuote("it's"); got != `'it'\''s'` {
		t.Errorf("got %q", got)
	}
}
