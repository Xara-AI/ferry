package hostkey

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/sshtest"
	"github.com/Xara-AI/ferry/internal/store"
)

type fixture struct {
	st  *store.Store
	ssh *sshtest.Server
	srv *store.Server
}

func newFixture(t *testing.T, hostKey ssh.Signer) *fixture {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "public_html"), 0o755); err != nil {
		t.Fatal(err)
	}
	var sv *sshtest.Server
	if hostKey != nil {
		sv = sshtest.NewWithHostKey(t, root, hostKey)
	} else {
		sv = sshtest.New(t, root)
	}
	pk, _ := keys.Generate("ferry:p")
	p := &store.Project{Name: "p", RepoURL: "x", DeployKeyPrivate: pk.Private, DeployKeyPublic: pk.Public, WebhookSecret: "s"}
	if err := st.CreateProject(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	sk, _ := keys.Generate("ferry:p/prod")
	sv.Authorize(t, sk.Public)
	srv := &store.Server{ProjectID: p.ID, Name: "prod", Host: sv.Host(), Port: sv.Port(), User: "u",
		SSHKeyPrivate: sk.Private, SSHKeyPublic: sk.Public, RemotePath: "public_html", Branch: "main"}
	if err := st.CreateServer(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
	return &fixture{st: st, ssh: sv, srv: srv}
}

func (f *fixture) reload(t *testing.T) *store.Server {
	t.Helper()
	s, err := f.st.GetServerByID(context.Background(), f.srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFlow_TestConfirmConnect(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, nil)

	// Before any test: deploy connections are refused outright.
	if _, err := Connect(ctx, f.st, f.srv); err == nil {
		t.Fatal("connect without a confirmed key must fail")
	}

	res, err := Test(ctx, f.st, f.srv)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != remote.HostKeyPending || res.Authenticated || res.Fingerprint != keys.Fingerprint(f.ssh.HostKey()) {
		t.Fatalf("first test = %+v", res)
	}
	if f.ssh.AuthAttempts() != 0 {
		t.Error("test logged in before the host key was confirmed")
	}

	srv := f.reload(t)
	if err := Confirm(ctx, f.st, srv, "SHA256:wrong"); !errors.Is(err, ErrFingerprintMismatch) {
		t.Errorf("wrong fingerprint: %v", err)
	}
	if err := Confirm(ctx, f.st, srv, res.Fingerprint); err != nil {
		t.Fatal(err)
	}
	srv = f.reload(t)
	if remote.HostKeyState(srv.HostKey, srv.HostKeySeen) != remote.HostKeyConfirmed {
		t.Fatal("not confirmed after Confirm")
	}
	if err := Confirm(ctx, f.st, srv, res.Fingerprint); err != nil {
		t.Errorf("re-confirm should be idempotent: %v", err)
	}

	res, err = Test(ctx, f.st, srv)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Authenticated || !res.RemotePathExists || res.State != remote.HostKeyConfirmed {
		t.Fatalf("second test = %+v", res)
	}

	c, err := Connect(ctx, f.st, srv)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

func TestConnect_ChangedHostKeyBlocksAndIsRecorded(t *testing.T) {
	ctx := context.Background()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	f := newFixture(t, signer)

	// Pretend a different key was confirmed earlier: the server "changed".
	_, oldPriv, _ := ed25519.GenerateKey(rand.Reader)
	oldSigner, _ := ssh.NewSignerFromKey(oldPriv)
	old := keys.FormatPublic(oldSigner.PublicKey())
	if err := f.st.ConfirmHostKey(ctx, f.srv.ID, old); err != nil {
		t.Fatal(err)
	}
	srv := f.reload(t)

	_, err := Connect(ctx, f.st, srv)
	var hk *remote.HostKeyError
	if !errors.As(err, &hk) || !hk.Changed() {
		t.Fatalf("err = %v, want changed host key", err)
	}
	if f.ssh.AuthAttempts() != 0 {
		t.Error("credentials sent to a host with a changed key")
	}
	srv = f.reload(t)
	if remote.HostKeyState(srv.HostKey, srv.HostKeySeen) != remote.HostKeyChanged {
		t.Fatalf("state = %s, want changed", remote.HostKeyState(srv.HostKey, srv.HostKeySeen))
	}
	if srv.HostKey != old {
		t.Error("confirmed key must not change until re-confirmed")
	}

	// Re-confirming the new key unblocks deploys.
	if err := Confirm(ctx, f.st, srv, keys.Fingerprint(f.ssh.HostKey())); err != nil {
		t.Fatal(err)
	}
	c, err := Connect(ctx, f.st, f.reload(t))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

func TestConfirm_NothingSeen(t *testing.T) {
	f := newFixture(t, nil)
	if err := Confirm(context.Background(), f.st, f.srv, "SHA256:x"); !errors.Is(err, ErrNothingToConfirm) {
		t.Errorf("err = %v", err)
	}
}
