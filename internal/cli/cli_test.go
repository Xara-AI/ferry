package cli

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/config"
	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/gittest"
	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/server"
	"github.com/Xara-AI/ferry/internal/sshtest"
	"github.com/Xara-AI/ferry/internal/store"
)

func writeConfig(t *testing.T, dataDir string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ferry.yaml")
	if err := os.WriteFile(path, []byte("data_dir: "+dataDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestToken_CreateListRevoke(t *testing.T) {
	dataDir := t.TempDir()
	cfg := writeConfig(t, dataDir)

	code, stdout, stderr := run(t, "token", "create", "--name", "ci", "--scope", "operate", "--config", cfg)
	if code != 0 {
		t.Fatalf("create: %d %s", code, stderr)
	}
	token := strings.TrimSpace(stdout)
	if !strings.HasPrefix(token, "ferry_") || len(token) < 40 {
		t.Errorf("token shape unexpected (len %d)", len(token))
	}
	if code, _, stderr := run(t, "token", "create", "--name", "ci", "--scope", "admin", "--config", cfg); code != 1 || !strings.Contains(stderr, "already exists") {
		t.Errorf("duplicate: %d %s", code, stderr)
	}
	if code, _, _ := run(t, "token", "create", "--name", "x", "--scope", "root", "--config", cfg); code != 1 {
		t.Error("bad scope accepted")
	}

	code, stdout, _ = run(t, "token", "list", "--config", cfg)
	if code != 0 || !strings.Contains(stdout, "ci") || !strings.Contains(stdout, "operate") || strings.Contains(stdout, token) {
		t.Errorf("list: %d %q", code, stdout)
	}

	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := st.LookupToken(context.Background(), store.HashToken(token)); err != nil || tok.Scope != "operate" {
		t.Errorf("stored token = %+v, %v", tok, err)
	}
	_ = st.Close()

	if code, _, _ := run(t, "token", "revoke", "ci", "--config", cfg); code != 0 {
		t.Error("revoke failed")
	}
	if code, _, stderr := run(t, "token", "revoke", "ci", "--config", cfg); code != 1 || !strings.Contains(stderr, "no token") {
		t.Errorf("revoke missing: %d %s", code, stderr)
	}
}

func TestRemoteCommands_NeedEnv(t *testing.T) {
	t.Setenv("FERRY_URL", "")
	t.Setenv("FERRY_TOKEN", "")
	code, _, stderr := run(t, "list")
	if code != 1 || !strings.Contains(stderr, "FERRY_URL") {
		t.Errorf("%d %s", code, stderr)
	}
}

// TestDeployListLog runs the API in-process and drives it with the CLI.
func TestDeployListLog(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr := deploy.NewManager(st, gitrepo.New(dataDir), deploy.Options{DataDir: dataDir})
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close(5 * time.Second) })
	cfg := config.Default()
	cfg.DataDir = dataDir
	api := httptest.NewServer(server.New(cfg, nil, st, mgr, nil).Handler())
	t.Cleanup(api.Close)

	src := gittest.New(t)
	src.Write("index.php", "hello")
	src.Commit("one")
	ssh := sshtest.New(t, t.TempDir())
	dk, _ := keys.Generate("")
	p := &store.Project{Name: "demo", RepoURL: src.URL(), DeployKeyPrivate: dk.Private, DeployKeyPublic: dk.Public, WebhookSecret: "whsec_cli_test"}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	sk, _ := keys.Generate("")
	ssh.Authorize(t, sk.Public)
	srv := &store.Server{ProjectID: p.ID, Name: "prod", Host: ssh.Host(), Port: ssh.Port(), User: "u",
		SSHKeyPrivate: sk.Private, SSHKeyPublic: sk.Public, RemotePath: "www", Branch: "main", HostKey: ssh.HostKey()}
	if err := st.CreateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	tok := store.NewSecret("ferry_")
	if _, err := st.CreateToken(ctx, "cli", store.ScopeOperate, store.HashToken(tok)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FERRY_URL", api.URL)
	t.Setenv("FERRY_TOKEN", tok)

	code, stdout, stderr := run(t, "deploy", "demo", "prod", "--follow")
	if code != 0 {
		t.Fatalf("deploy: %d %s\n%s", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "succeeded") || !strings.Contains(stdout, "upload index.php") {
		t.Errorf("followed log = %q", stdout)
	}
	code, stdout, _ = run(t, "list", "--project", "demo")
	if code != 0 || !strings.Contains(stdout, "succeeded") || !strings.Contains(stdout, "prod") {
		t.Errorf("list: %d %q", code, stdout)
	}
	code, stdout, _ = run(t, "log", "1")
	if code != 0 || !strings.Contains(stdout, "==> ") {
		t.Errorf("log: %d %q", code, stdout)
	}
	code, _, stderr = run(t, "deploy", "demo", "nope")
	if code != 1 || !strings.Contains(stderr, "server not found") {
		t.Errorf("deploy to missing server: %d %s", code, stderr)
	}
	code, _, stderr = run(t, "deploy", "demo", "prod", "--revision", "no-such-ref", "--follow")
	if code != 1 || !strings.Contains(stderr, "failed at fetch") {
		t.Errorf("bad revision: %d %s", code, stderr)
	}
}

func TestServe_InvalidAddrFailsFast(t *testing.T) {
	cfg := writeConfig(t, t.TempDir())
	code, _, stderr := run(t, "serve", "--addr", "not-an-address:99999999", "--config", cfg)
	if code != 1 || stderr == "" {
		t.Errorf("%d %q", code, stderr)
	}
}
