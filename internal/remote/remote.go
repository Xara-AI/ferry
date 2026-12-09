// Package remote is ferry's SSH side: dialing a server with strict host key
// checking, probing a server's host key for confirmation, running commands
// and opening SFTP.
//
// Host key policy (non-negotiable, see CLAUDE.md): a connection only
// proceeds when the server presents exactly the confirmed host key. With
// no confirmed key, or a different one, Dial fails with a *HostKeyError
// before authenticating. Probe is the only way to learn a new key, and it
// never authenticates to a server whose key is not confirmed.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/Xara-AI/ferry/internal/keys"
)

// DefaultDialTimeout bounds the TCP connect and SSH handshake.
const DefaultDialTimeout = 30 * time.Second

// Target is everything needed to reach one server.
type Target struct {
	Host       string
	Port       int
	User       string
	PrivateKey []byte // OpenSSH PEM
	HostKey    string // confirmed host key, authorized_keys format; "" = none confirmed
}

func (t Target) addr() string {
	port := t.Port
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(t.Host, strconv.Itoa(port))
}

// HostKeyError is returned when the server's host key is not the confirmed
// one. Presented is the key it showed (authorized_keys format).
type HostKeyError struct {
	Presented string
	Confirmed string
}

// Changed reports whether a confirmed key existed and the server now shows
// a different one.
func (e *HostKeyError) Changed() bool { return e.Confirmed != "" }

func (e *HostKeyError) Error() string {
	if e.Changed() {
		return fmt.Sprintf("host key changed: confirmed %s, server presented %s; deploys are blocked until the new key is confirmed",
			keys.Fingerprint(e.Confirmed), keys.Fingerprint(e.Presented))
	}
	return fmt.Sprintf("host key %s is not confirmed; confirm it before deploying", keys.Fingerprint(e.Presented))
}

// Client is an authenticated SSH connection.
type Client struct {
	ssh *ssh.Client

	mu   sync.Mutex
	sftp *sftp.Client
}

// Dial connects and authenticates, refusing any host key other than
// t.HostKey.
func Dial(ctx context.Context, t Target) (*Client, error) {
	signer, err := keys.Signer(t.PrivateKey)
	if err != nil {
		return nil, err
	}
	cb := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		presented := keys.FormatPublic(key)
		if t.HostKey == "" || !keys.SameKey(presented, t.HostKey) {
			return &HostKeyError{Presented: presented, Confirmed: t.HostKey}
		}
		return nil
	}
	c, err := dial(ctx, t, signer, cb)
	if err != nil {
		return nil, err
	}
	return &Client{ssh: c}, nil
}

// errProbeStop aborts a probe handshake once the host key is captured.
var errProbeStop = errors.New("probe: host key captured")

// ProbeResult is what a connection test learned.
type ProbeResult struct {
	HostKey   string // presented host key, authorized_keys format
	Confirmed bool   // presented key equals the confirmed one
	// AuthError is set when the key is confirmed but login failed (for
	// example, ferry's public key is not in authorized_keys yet). Login is
	// not attempted at all while the key is unconfirmed.
	AuthError error
	// Client is the authenticated connection when Confirmed and AuthError
	// is nil. The caller must Close it.
	Client *Client
}

// Probe connects to learn the server's host key. If the key matches the
// confirmed one it also logs in and returns the client; otherwise it stops
// right after the key exchange, before sending any credentials.
func Probe(ctx context.Context, t Target) (*ProbeResult, error) {
	signer, err := keys.Signer(t.PrivateKey)
	if err != nil {
		return nil, err
	}
	res := &ProbeResult{}
	cb := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		res.HostKey = keys.FormatPublic(key)
		res.Confirmed = t.HostKey != "" && keys.SameKey(res.HostKey, t.HostKey)
		if !res.Confirmed {
			return errProbeStop
		}
		return nil
	}
	c, err := dial(ctx, t, signer, cb)
	switch {
	case res.HostKey == "":
		// Never got as far as a key exchange: unreachable, not SSH, ...
		return nil, err
	case !res.Confirmed:
		return res, nil
	case err != nil:
		res.AuthError = err
		return res, nil
	}
	res.Client = &Client{ssh: c}
	return res, nil
}

func dial(ctx context.Context, t Target, signer ssh.Signer, cb ssh.HostKeyCallback) (*ssh.Client, error) {
	deadline := time.Now().Add(DefaultDialTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	var d net.Dialer
	dctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	nc, err := d.DialContext(dctx, "tcp", t.addr())
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", t.addr(), err)
	}
	_ = nc.SetDeadline(deadline)
	cfg := &ssh.ClientConfig{
		User:            t.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: cb,
		// Ask for ed25519 first, so a server with several host keys
		// presents the same one every time.
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256},
	}
	conn, chans, reqs, err := ssh.NewClientConn(nc, t.addr(), cfg)
	if err != nil {
		_ = nc.Close()
		var hk *HostKeyError
		if errors.As(err, &hk) {
			return nil, hk
		}
		return nil, fmt.Errorf("ssh %s@%s: %w", t.User, t.addr(), err)
	}
	_ = nc.SetDeadline(time.Time{})
	return ssh.NewClient(conn, chans, reqs), nil
}

// Close closes the SFTP session (if any) and the SSH connection.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.sftp != nil {
		_ = c.sftp.Close()
		c.sftp = nil
	}
	c.mu.Unlock()
	return c.ssh.Close()
}

// SFTP returns the connection's SFTP client, opening it on first use.
func (c *Client) SFTP() (*sftp.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sftp != nil {
		return c.sftp, nil
	}
	s, err := sftp.NewClient(c.ssh)
	if err != nil {
		return nil, fmt.Errorf("open sftp: %w", err)
	}
	c.sftp = s
	return s, nil
}

// ErrTimeout is returned by Run when a command exceeds its timeout.
var ErrTimeout = errors.New("command timed out")

// Run executes command on the server through the login shell, with
// LC_ALL and LANG exported as locale first (unless locale is ""), streaming
// stdout and stderr interleaved into out. It returns the exit code; a
// non-zero code is not an error. timeout 0 means no timeout. ctx
// cancellation kills the command.
func (c *Client) Run(ctx context.Context, command, locale string, timeout time.Duration, out io.Writer) (int, error) {
	sess, err := c.ssh.NewSession()
	if err != nil {
		return -1, fmt.Errorf("open session: %w", err)
	}
	defer func() { _ = sess.Close() }()

	w := &lockedWriter{w: out}
	sess.Stdout, sess.Stderr = w, w

	if err := sess.Start(WithLocale(command, locale)); err != nil {
		return -1, fmt.Errorf("start command: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()

	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	select {
	case err := <-done:
		return exitCode(err)
	case <-timer:
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		return -1, fmt.Errorf("%w after %s", ErrTimeout, timeout)
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		return -1, ctx.Err()
	}
}

// WithLocale prefixes command with an export of LC_ALL and LANG. Servers
// often refuse SSH "env" requests (AcceptEnv), so the shell does it.
func WithLocale(command, locale string) string {
	if locale == "" {
		return command
	}
	q := ShellQuote(locale)
	return "export LC_ALL=" + q + " LANG=" + q + "; " + command
}

// ShellQuote single-quotes s for a POSIX shell.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func exitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		return ee.ExitStatus(), nil
	}
	var missing *ssh.ExitMissingError
	if errors.As(err, &missing) {
		return -1, errors.New("command ended without an exit status (connection dropped?)")
	}
	return -1, err
}

// lockedWriter serializes writes: the SSH session copies stdout and stderr
// from separate goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Host key states, as reported by the API.
const (
	HostKeyUnknown   = "unknown"   // never connected
	HostKeyPending   = "pending"   // a key was seen, none confirmed yet
	HostKeyConfirmed = "confirmed" // deploys allowed
	HostKeyChanged   = "changed"   // the server presented a different key than the confirmed one
)

// HostKeyState derives a server's host key state from its confirmed key and
// the last unconfirmed key it presented.
func HostKeyState(confirmed, seen string) string {
	switch {
	case confirmed == "" && seen == "":
		return HostKeyUnknown
	case confirmed == "":
		return HostKeyPending
	case seen != "" && !keys.SameKey(confirmed, seen):
		return HostKeyChanged
	}
	return HostKeyConfirmed
}
