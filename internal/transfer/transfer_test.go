package transfer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pkg/sftp"

	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/sshtest"
	"github.com/Xara-AI/ferry/internal/store"
)

type env struct {
	local, remoteHome string
	sc                *sftp.Client
}

func newEnv(t *testing.T) *env {
	t.Helper()
	home := t.TempDir()
	srv := sshtest.New(t, home)
	kp, err := keys.Generate("")
	if err != nil {
		t.Fatal(err)
	}
	srv.Authorize(t, kp.Public)
	c, err := remote.Dial(context.Background(), remote.Target{Host: srv.Host(), Port: srv.Port(), User: "u",
		PrivateKey: kp.Private, HostKey: srv.HostKey()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	sc, err := c.SFTP()
	if err != nil {
		t.Fatal(err)
	}
	return &env{local: t.TempDir(), remoteHome: home, sc: sc}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func exists(root, rel string) bool {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

// tempLeftovers lists any .ferry-*.tmp files under root.
func tempLeftovers(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasPrefix(info.Name(), ".ferry-") {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestRun_UploadsDeletesAndKeepsUntracked(t *testing.T) {
	e := newEnv(t)
	remoteRoot := filepath.Join(e.remoteHome, "public_html")
	write(t, remoteRoot, "index.php", "old")
	write(t, remoteRoot, "gone.php", "to delete")
	write(t, remoteRoot, "vendor/autoload.php", "untracked")
	write(t, remoteRoot, ".env", "SECRET=1")

	write(t, e.local, "index.php", "new")
	write(t, e.local, "src/deep/dir/A.php", "a")
	write(t, e.local, "bin/console", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(e.local, "bin/console"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("index.php", filepath.Join(e.local, "link.php")); err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	var files []store.FileChange
	res, err := Run(context.Background(), e.sc, Job{
		LocalRoot: e.local, RemoteRoot: "public_html",
		Uploads: []string{"index.php", "src/deep/dir/A.php", "bin/console", "link.php"},
		Deletes: []string{"gone.php", "never-existed.php"},
		Log:     &log,
		OnFile:  func(fc store.FileChange) { files = append(files, fc) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Uploaded != 4 || res.Deleted != 1 {
		t.Errorf("res = %+v", res)
	}
	if read(t, remoteRoot, "index.php") != "new" || read(t, remoteRoot, "src/deep/dir/A.php") != "a" {
		t.Error("uploaded content wrong")
	}
	if exists(remoteRoot, "gone.php") {
		t.Error("gone.php not deleted")
	}
	if read(t, remoteRoot, "vendor/autoload.php") != "untracked" || read(t, remoteRoot, ".env") != "SECRET=1" {
		t.Error("untracked server files were touched")
	}
	if info, _ := os.Stat(filepath.Join(remoteRoot, "bin/console")); info.Mode().Perm() != 0o755 {
		t.Errorf("exec bit lost: %v", info.Mode())
	}
	if target, err := os.Readlink(filepath.Join(remoteRoot, "link.php")); err != nil || target != "index.php" {
		t.Errorf("symlink = %q, %v", target, err)
	}
	if left := tempLeftovers(t, remoteRoot); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
	if !strings.Contains(log.String(), "already gone") {
		t.Errorf("log = %q", log.String())
	}
	// Deletes are recorded after uploads.
	if len(files) != 5 || files[4] != (store.FileChange{Action: store.ActionDelete, Path: "gone.php"}) {
		t.Errorf("files = %v", files)
	}
}

func TestRun_FailedUploadSkipsDeletesAndLeavesNoTemp(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newEnv(t)
	remoteRoot := filepath.Join(e.remoteHome, "site")
	write(t, remoteRoot, "locked/x.php", "old")
	write(t, remoteRoot, "delete-me.php", "still here")
	if err := os.Chmod(filepath.Join(remoteRoot, "locked"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(remoteRoot, "locked"), 0o755) })

	uploads := []string{"a.php", "locked/x.php", "z.php"}
	for _, p := range uploads {
		write(t, e.local, p, "new "+p)
	}
	_, err := Run(context.Background(), e.sc, Job{
		LocalRoot: e.local, RemoteRoot: "site", Uploads: uploads, Deletes: []string{"delete-me.php"}, Workers: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "locked/x.php") {
		t.Fatalf("err = %v, want failure on locked/x.php", err)
	}
	if !exists(remoteRoot, "delete-me.php") {
		t.Error("deletes ran although an upload failed")
	}
	if read(t, remoteRoot, "locked/x.php") != "old" {
		t.Error("target modified by failed upload")
	}
	if left := tempLeftovers(t, remoteRoot); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func TestRun_CancelBetweenFiles(t *testing.T) {
	e := newEnv(t)
	var uploads []string
	for _, p := range []string{"a", "b", "c", "d", "e"} {
		write(t, e.local, p, p)
		uploads = append(uploads, p)
	}
	var n atomic.Int32
	res, err := Run(context.Background(), e.sc, Job{
		LocalRoot: e.local, RemoteRoot: "r", Uploads: uploads, Deletes: []string{"x"}, Workers: 1,
		Cancelled: func() bool { return n.Add(1) > 2 },
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v, want ErrCancelled", err)
	}
	if res.Uploaded < 1 || res.Uploaded > 3 || res.Deleted != 0 {
		t.Errorf("res = %+v", res)
	}
}

func TestRun_BuildOutputsUploadedInFull(t *testing.T) {
	e := newEnv(t)
	write(t, e.local, "public/build/app.js", "js")
	write(t, e.local, "public/build/app.css", "css")
	write(t, e.local, "public/build/stats.log", "excluded")
	write(t, e.local, "manifest.json", "{}")
	ex, _ := gitrepo.NewExcluder([]string{"*.log"})
	var files []string
	_, err := Run(context.Background(), e.sc, Job{
		LocalRoot: e.local, RemoteRoot: "www",
		Uploads:      []string{"manifest.json"},
		BuildOutputs: []string{"public/build", "manifest.json"},
		Exclude:      ex,
		OnFile:       func(fc store.FileChange) { files = append(files, fc.Path) },
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	want := []string{"manifest.json", "public/build/app.css", "public/build/app.js"}
	if strings.Join(files, ",") != strings.Join(want, ",") {
		t.Errorf("files = %v, want %v (deduped, excludes applied)", files, want)
	}
	if read(t, filepath.Join(e.remoteHome, "www"), "public/build/app.js") != "js" {
		t.Error("build output not uploaded")
	}
}

func TestRun_RejectsEscapingPaths(t *testing.T) {
	e := newEnv(t)
	for _, j := range []Job{
		{LocalRoot: e.local, RemoteRoot: "r", Uploads: []string{"../evil"}},
		{LocalRoot: e.local, RemoteRoot: "r", Deletes: []string{"a/../../evil"}},
		{LocalRoot: e.local, RemoteRoot: "r", BuildOutputs: []string{"/etc"}},
	} {
		if _, err := Run(context.Background(), e.sc, j); err == nil {
			t.Errorf("job %+v: want error", j)
		}
	}
}
