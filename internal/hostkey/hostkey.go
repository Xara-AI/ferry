// Package hostkey ties the SSH host key policy to stored servers: a
// connection test records whatever key a server presents, an operator
// confirms it by fingerprint, and every deploy connection refuses anything
// but the confirmed key (recording a changed key so the API can show it).
package hostkey

import (
	"context"
	"errors"
	"fmt"

	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/store"
)

// Target builds the SSH target for a stored server.
func Target(srv *store.Server) remote.Target {
	return remote.Target{
		Host: srv.Host, Port: srv.Port, User: srv.User,
		PrivateKey: srv.SSHKeyPrivate, HostKey: srv.HostKey,
	}
}

// TestResult is the outcome of a connection test.
type TestResult struct {
	State       string // remote.HostKey* after the test
	HostKey     string // key the server presented
	Fingerprint string
	// Authenticated is true when the key is confirmed and ferry could log
	// in. Login is never attempted while the key is unconfirmed.
	Authenticated bool
	AuthError     string
	// RemotePathExists is set only when Authenticated.
	RemotePathExists bool
	RemotePathError  string
}

// Test connects to srv, records the presented host key if it is not the
// confirmed one, and, when it is, logs in and checks the remote path.
func Test(ctx context.Context, st *store.Store, srv *store.Server) (*TestResult, error) {
	res, err := remote.Probe(ctx, Target(srv))
	if err != nil {
		return nil, err
	}
	out := &TestResult{HostKey: res.HostKey, Fingerprint: keys.Fingerprint(res.HostKey)}
	seen := ""
	if !res.Confirmed {
		seen = res.HostKey
		if err := st.SetHostKeySeen(ctx, srv.ID, res.HostKey); err != nil {
			return nil, err
		}
	}
	out.State = remote.HostKeyState(srv.HostKey, seen)
	if !res.Confirmed {
		return out, nil
	}
	if res.AuthError != nil {
		out.AuthError = res.AuthError.Error()
		return out, nil
	}
	defer func() { _ = res.Client.Close() }()
	out.Authenticated = true
	sc, err := res.Client.SFTP()
	if err != nil {
		out.RemotePathError = err.Error()
		return out, nil
	}
	info, err := sc.Stat(srv.RemotePath)
	switch {
	case err != nil:
		out.RemotePathError = err.Error()
	case !info.IsDir():
		out.RemotePathError = "remote path is not a directory"
	default:
		out.RemotePathExists = true
	}
	return out, nil
}

// ErrNothingToConfirm is returned when no unconfirmed key has been seen.
var ErrNothingToConfirm = errors.New("no unconfirmed host key to confirm: run a connection test first")

// ErrFingerprintMismatch is returned when the fingerprint given does not
// match the key the server presented.
var ErrFingerprintMismatch = errors.New("fingerprint does not match the host key the server presented")

// Confirm makes the last seen host key the confirmed one, provided the
// operator passed its exact fingerprint.
func Confirm(ctx context.Context, st *store.Store, srv *store.Server, fingerprint string) error {
	if srv.HostKeySeen == "" {
		if srv.HostKey != "" && keys.Fingerprint(srv.HostKey) == fingerprint {
			return nil // already confirmed, idempotent
		}
		return ErrNothingToConfirm
	}
	if keys.Fingerprint(srv.HostKeySeen) != fingerprint {
		return ErrFingerprintMismatch
	}
	if err := st.ConfirmHostKey(ctx, srv.ID, srv.HostKeySeen); err != nil {
		return err
	}
	srv.HostKey, srv.HostKeySeen = srv.HostKeySeen, ""
	return nil
}

// Connect opens an authenticated connection for a deploy. It fails without
// sending credentials when the host key is unconfirmed or changed, and
// records a changed key so the API reports it.
func Connect(ctx context.Context, st *store.Store, srv *store.Server) (*remote.Client, error) {
	if srv.HostKey == "" {
		return nil, fmt.Errorf("host key not confirmed for server %q: test the connection and confirm its fingerprint first", srv.Name)
	}
	c, err := remote.Dial(ctx, Target(srv))
	var hk *remote.HostKeyError
	if errors.As(err, &hk) {
		if rerr := st.SetHostKeySeen(ctx, srv.ID, hk.Presented); rerr != nil {
			return nil, errors.Join(err, rerr)
		}
	}
	return c, err
}
