package deploy

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/gittest"
	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/sshtest"
	"github.com/Xara-AI/ferry/internal/store"
)

type harness struct {
	t       *testing.T
	dataDir string
	st      *store.Store
	mgr     *Manager
	src     *gittest.Repo
	ssh     *sshtest.Server
	home    string // the SSH login's home dir
	docroot string // home/public_html
	project *store.Project
	server  *store.Server
}

func newHarness(t *testing.T, confirmHostKey bool) *harness {
	t.Helper()
	h := &harness{t: t, dataDir: t.TempDir(), home: t.TempDir()}
	h.docroot = filepath.Join(h.home, "public_html")
	var err error
	if h.st, err = store.Open(h.dataDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.st.Close() })
	h.mgr = NewManager(h.st, gitrepo.New(h.dataDir), Options{
		DataDir: h.dataDir, Concurrency: 2, CommandTimeout: 30 * time.Second, TransferWorkers: 2,
	})
	if err := h.mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.mgr.Close(5 * time.Second) })

	h.src = gittest.New(t)
	h.ssh = sshtest.New(t, h.home)

	dk, _ := keys.Generate("ferry:demo")
	h.project = &store.Project{Name: "demo", RepoURL: h.src.URL(), DeployKeyPrivate: dk.Private,
		DeployKeyPublic: dk.Public, WebhookSecret: "whsec_supersecretvalue"}
	if err := h.st.CreateProject(context.Background(), h.project); err != nil {
		t.Fatal(err)
	}
	sk, _ := keys.Generate("ferry:demo/production")
	h.ssh.Authorize(t, sk.Public)
	h.server = &store.Server{
		ProjectID: h.project.ID, Name: "production", Host: h.ssh.Host(), Port: h.ssh.Port(), User: "deploy",
		SSHKeyPrivate: sk.Private, SSHKeyPublic: sk.Public, RemotePath: "public_html", Branch: "main",
		Subdirectory: "app", ExcludePatterns: []string{"tests/"}, Locale: store.DefaultLocale,
	}
	if err := h.st.CreateServer(context.Background(), h.server); err != nil {
		t.Fatal(err)
	}
	if confirmHostKey {
		if err := h.st.ConfirmHostKey(context.Background(), h.server.ID, h.ssh.HostKey()); err != nil {
			t.Fatal(err)
		}
	}

	// Files on the server that git never tracked.
	h.writeRemote("public_html/vendor/autoload.php", "<?php // composer")
	h.writeRemote("public_html/.env", "APP_SECRET=keepme")
	h.writeRemote("public_html/var/cache/x", "cache")
	return h
}

func (h *harness) writeRemote(rel, content string) {
	h.t.Helper()
	p := filepath.Join(h.home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) remote(rel string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(h.docroot, filepath.FromSlash(rel)))
	if err != nil {
		return "", false
	}
	return string(b), true
}

func (h *harness) mustRemote(rel, want string) {
	h.t.Helper()
	got, ok := h.remote(rel)
	if !ok {
		h.t.Errorf("remote %s missing", rel)
	} else if got != want {
		h.t.Errorf("remote %s = %q, want %q", rel, got, want)
	}
}

func (h *harness) mustNotRemote(rel string) {
	h.t.Helper()
	if _, ok := h.remote(rel); ok {
		h.t.Errorf("remote %s exists, want it gone", rel)
	}
}

func (h *harness) untrackedSurvive() {
	h.t.Helper()
	h.mustRemote("vendor/autoload.php", "<?php // composer")
	h.mustRemote(".env", "APP_SECRET=keepme")
	h.mustRemote("var/cache/x", "cache")
}

func (h *harness) reloadServer() *store.Server {
	h.t.Helper()
	s, err := h.st.GetServerByID(context.Background(), h.server.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	h.server = s
	return s
}

func (h *harness) updateServer(fn func(*store.Server)) {
	h.t.Helper()
	s := h.reloadServer()
	fn(s)
	if err := h.st.UpdateServer(context.Background(), s); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) enqueue(rev string) *store.Deployment {
	h.t.Helper()
	d, err := h.mgr.Enqueue(context.Background(), Request{Server: h.reloadServer(), Revision: rev,
		Trigger: TriggerManual, TriggeredBy: "test"})
	if err != nil {
		h.t.Fatal(err)
	}
	return d
}

func (h *harness) wait(id int64) *store.Deployment {
	h.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		d, err := h.st.GetDeployment(context.Background(), id)
		if err != nil {
			h.t.Fatal(err)
		}
		if d.Finished() {
			// Wait for the runner to release the server, too.
			for {
				if running, _ := h.mgr.ServerState(d.ServerID); running != id {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			return d
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("deployment %d did not finish", id)
	return nil
}

func (h *harness) deploy(rev string) *store.Deployment {
	h.t.Helper()
	return h.wait(h.enqueue(rev).ID)
}

func (h *harness) log(id int64) string {
	h.t.Helper()
	b, _, err := ReadLog(h.dataDir, id, 0, 1<<20)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

func (h *harness) files(id int64) (uploads, deletes []string) {
	h.t.Helper()
	fs, err := h.st.ListFiles(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, f := range fs {
		if f.Action == store.ActionUpload {
			uploads = append(uploads, f.Path)
		} else {
			deletes = append(deletes, f.Path)
		}
	}
	sort.Strings(uploads)
	sort.Strings(deletes)
	return uploads, deletes
}

func stepStatus(d *store.Deployment) map[string]string {
	out := map[string]string{}
	for _, s := range d.Steps {
		out[s.Name] = s.Status
	}
	return out
}

func expectSucceeded(t *testing.T, h *harness, d *store.Deployment) {
	t.Helper()
	if d.Status != store.StatusSucceeded {
		t.Fatalf("deployment %d: status %s at %s: %s\nlog:\n%s", d.ID, d.Status, d.FailedStep, d.Error, h.log(d.ID))
	}
}

// TestEndToEnd walks a server through the life the spec describes: first
// deploy, incremental deploy, a transfer that dies halfway then succeeds on
// re-run, an after-command that fails, with untracked server files
// surviving all of it.
func TestEndToEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the mid-transfer failure relies on directory permissions, which root ignores")
	}
	h := newHarness(t, true)
	h.updateServer(func(s *store.Server) {
		s.AfterCommands = []store.Command{{Name: "marker", Run: `printf '%s\n' "$LC_ALL" >> after.log`}}
	})

	// 1. First deploy: no current revision, the whole tree goes up.
	h.src.Write("README.md", "outside the shipped subdirectory")
	h.src.Write("app/index.php", "v1")
	h.src.Write("app/src/A.php", "A")
	h.src.Write("app/src/Old.php", "a file that will be renamed, with enough content for rename detection\n")
	h.src.Write("app/gone.php", "will be deleted")
	h.src.Write("app/locked/x.php", "x1")
	h.src.Write("app/tests/ATest.php", "excluded")
	c1 := h.src.Commit("one")

	d1 := h.deploy("main")
	expectSucceeded(t, h, d1)
	if d1.StartRevision != "" || d1.EndRevision != c1 {
		t.Errorf("d1 revisions = %q..%q", d1.StartRevision, d1.EndRevision)
	}
	h.mustRemote("index.php", "v1")
	h.mustRemote("src/A.php", "A")
	h.mustRemote("gone.php", "will be deleted")
	h.mustNotRemote("tests/ATest.php")
	h.mustNotRemote("README.md")
	h.mustNotRemote("app/index.php")
	h.untrackedSurvive()
	up, del := h.files(d1.ID)
	if !reflect.DeepEqual(up, []string{"gone.php", "index.php", "locked/x.php", "src/A.php", "src/Old.php"}) || len(del) != 0 {
		t.Errorf("d1 files: up %v del %v", up, del)
	}
	if h.reloadServer().CurrentRevision != c1 {
		t.Errorf("current revision = %q, want %s", h.server.CurrentRevision, c1)
	}
	ss := stepStatus(d1)
	for name, want := range map[string]string{StepQueue: "succeeded", StepNotify: "succeeded", StepPreflight: "succeeded",
		StepFetch: "succeeded", StepCheckout: "succeeded", StepBuild: "skipped", StepBefore: "skipped",
		StepTransfer: "succeeded", StepAfter: "succeeded", StepFinish: "succeeded"} {
		if ss[name] != want {
			t.Errorf("d1 step %s = %s, want %s", name, ss[name], want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(h.home, "after.log")); string(b) != "C.UTF-8\n" {
		t.Errorf("after-command locale output = %q", b)
	}
	if entries, _ := os.ReadDir(filepath.Join(h.dataDir, "work")); len(entries) > 1 { // "keys" may exist
		t.Errorf("workspace not cleaned: %v", entries)
	}

	// 2. Incremental deploy: add, modify, delete, rename.
	h.src.Write("app/index.php", "v2")
	h.src.Write("app/new/B.php", "B")
	h.src.Remove("app/gone.php")
	h.src.Move("app/src/Old.php", "app/src/New.php")
	h.src.Write("README.md", "changed outside app/")
	c2 := h.src.Commit("two")

	d2 := h.deploy("main")
	expectSucceeded(t, h, d2)
	if d2.StartRevision != c1 || d2.EndRevision != c2 {
		t.Errorf("d2 revisions = %q..%q", d2.StartRevision, d2.EndRevision)
	}
	h.mustRemote("index.php", "v2")
	h.mustRemote("new/B.php", "B")
	h.mustRemote("src/New.php", "a file that will be renamed, with enough content for rename detection\n")
	h.mustNotRemote("src/Old.php")
	h.mustNotRemote("gone.php")
	h.mustRemote("src/A.php", "A") // untouched by this range
	h.untrackedSurvive()
	up, del = h.files(d2.ID)
	if !reflect.DeepEqual(up, []string{"index.php", "new/B.php", "src/New.php"}) ||
		!reflect.DeepEqual(del, []string{"gone.php", "src/Old.php"}) {
		t.Errorf("d2 files: up %v del %v", up, del)
	}

	// 3. Transfer dies halfway: one target directory is not writable.
	h.src.Write("app/index.php", "v3")
	h.src.Write("app/locked/x.php", "x3")
	h.src.Write("app/zzz.php", "Z")
	h.src.Remove("app/src/A.php")
	c3 := h.src.Commit("three")
	locked := filepath.Join(h.docroot, "locked")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	d3 := h.deploy("main")
	if d3.Status != store.StatusFailed || d3.FailedStep != StepTransfer {
		t.Fatalf("d3 = %s at %q (%s), want failed at transfer", d3.Status, d3.FailedStep, d3.Error)
	}
	if !strings.Contains(d3.Error, "locked/x.php") {
		t.Errorf("d3 error = %q", d3.Error)
	}
	h.mustRemote("locked/x.php", "x1")
	h.mustRemote("src/A.php", "A") // deletes never ran
	if h.reloadServer().CurrentRevision != c2 {
		t.Errorf("current revision advanced on a failed deploy: %s", h.server.CurrentRevision)
	}
	if ss := stepStatus(d3); ss[StepAfter] != "skipped" || ss[StepFinish] != "succeeded" {
		t.Errorf("d3 steps = %v", ss)
	}
	h.untrackedSurvive()

	// The operator fixes the server and re-runs: the same range goes again.
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	d4 := h.deploy("main")
	expectSucceeded(t, h, d4)
	if d4.StartRevision != c2 || d4.EndRevision != c3 {
		t.Errorf("d4 revisions = %q..%q, want the failed range again", d4.StartRevision, d4.EndRevision)
	}
	h.mustRemote("index.php", "v3")
	h.mustRemote("locked/x.php", "x3")
	h.mustRemote("zzz.php", "Z")
	h.mustNotRemote("src/A.php")
	h.untrackedSurvive()
	if h.reloadServer().CurrentRevision != c3 {
		t.Errorf("current revision = %s, want %s", h.server.CurrentRevision, c3)
	}

	// 4. An after-command fails: files are up, but the revision does not
	// advance and later commands do not run.
	h.updateServer(func(s *store.Server) {
		s.AfterCommands = []store.Command{
			{Name: "migrate", Run: "echo migrating; exit 7"},
			{Name: "cache", Run: "touch should-not-exist"},
		}
	})
	h.src.Write("app/index.php", "v4")
	h.src.Commit("four")
	d5 := h.deploy("main")
	if d5.Status != store.StatusFailed || d5.FailedStep != StepAfter || !strings.Contains(d5.Error, "status 7") {
		t.Fatalf("d5 = %s at %q: %s", d5.Status, d5.FailedStep, d5.Error)
	}
	h.mustRemote("index.php", "v4")
	if _, err := os.Stat(filepath.Join(h.home, "should-not-exist")); err == nil {
		t.Error("a command after the failing one ran")
	}
	if h.reloadServer().CurrentRevision != c3 {
		t.Errorf("current revision advanced despite a failed after-command: %s", h.server.CurrentRevision)
	}
	if !strings.Contains(h.log(d5.ID), "migrating") {
		t.Error("after-command output missing from log")
	}
	h.untrackedSurvive()

	// 5. Rollback: deploy an older revision through the same pipeline.
	h.updateServer(func(s *store.Server) { s.AfterCommands = nil })
	d6 := h.deploy(c1)
	expectSucceeded(t, h, d6)
	h.mustRemote("index.php", "v1")
	h.mustRemote("gone.php", "will be deleted")
	h.mustRemote("src/Old.php", "a file that will be renamed, with enough content for rename detection\n")
	h.mustNotRemote("src/New.php")
	h.mustNotRemote("zzz.php")
	h.untrackedSurvive()
}

func TestUnconfirmedHostKeyBlocksDeploy(t *testing.T) {
	h := newHarness(t, false)
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")
	d := h.deploy("main")
	if d.Status != store.StatusFailed || d.FailedStep != StepPreflight || !strings.Contains(d.Error, "host key not confirmed") {
		t.Fatalf("d = %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
	h.mustNotRemote("index.php")
	if h.ssh.AuthAttempts() != 0 {
		t.Error("credentials were sent to an unconfirmed host")
	}
	if h.reloadServer().CurrentRevision != "" {
		t.Error("current revision set by a blocked deploy")
	}
}

func TestChangedHostKeyBlocksDeploy(t *testing.T) {
	h := newHarness(t, false)
	other, _ := keys.Generate("")
	signer, _ := keys.Signer(other.Private)
	if err := h.st.ConfirmHostKey(context.Background(), h.server.ID, keys.FormatPublic(signer.PublicKey())); err != nil {
		t.Fatal(err)
	}
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")
	d := h.deploy("main")
	if d.Status != store.StatusFailed || d.FailedStep != StepPreflight || !strings.Contains(d.Error, "host key changed") {
		t.Fatalf("d = %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
	if h.reloadServer().HostKeySeen != h.ssh.HostKey() {
		t.Error("changed host key not recorded for the operator to review")
	}
}

func TestBuild_OutputsRedactionAndEnv(t *testing.T) {
	h := newHarness(t, true)
	h.project.BuildCommands = []store.Command{
		{Name: "leak", Run: `echo "secret is whsec_supersecretvalue"`},
		{Name: "assets", Run: `mkdir -p app/public/build && echo "built $FERRY_REVISION" > app/public/build/app.js`},
	}
	h.project.BuildOutputPaths = []string{"public/build"}
	if err := h.st.UpdateProject(context.Background(), h.project); err != nil {
		t.Fatal(err)
	}
	h.src.Write("app/index.php", "v1")
	c1 := h.src.Commit("one")
	d := h.deploy("main")
	expectSucceeded(t, h, d)
	h.mustRemote("public/build/app.js", "built "+c1+"\n")
	log := h.log(d.ID)
	if strings.Contains(log, "whsec_supersecretvalue") {
		t.Error("secret leaked into the deployment log")
	}
	if !strings.Contains(log, "secret is ****") {
		t.Errorf("redaction marker missing from log:\n%s", log)
	}

	// Unchanged build outputs are not uploaded again.
	d2 := h.deploy("main")
	expectSucceeded(t, h, d2)
	if up, _ := h.files(d2.ID); len(up) != 0 {
		t.Errorf("d2 uploads = %v, want none", up)
	}
}

// TestBuild_IncrementalOutputs covers the build manifest: only changed
// outputs upload, vanished ones are deleted, untracked server files and
// excluded paths survive, and a deploy that fails after its transfer
// never leaves a manifest that skips a file the server does not have.
func TestBuild_IncrementalOutputs(t *testing.T) {
	h := newHarness(t, true)
	h.project.BuildCommands = []store.Command{
		{Name: "vendor", Run: `rm -rf app/vendor && mkdir -p app/vendor && cp -R app/deps/. app/vendor/`},
	}
	h.project.BuildOutputPaths = []string{"vendor"}
	if err := h.st.UpdateProject(context.Background(), h.project); err != nil {
		t.Fatal(err)
	}
	h.updateServer(func(s *store.Server) { s.ExcludePatterns = []string{"tests/", "*.keep"} })
	h.writeRemote("public_html/vendor/local.keep", "excluded, never touched")

	h.src.Write("app/index.php", "v1")
	h.src.Write("app/deps/a.php", "a1")
	h.src.Write("app/deps/b.php", "b1")
	h.src.Write("app/deps/lib/c.php", "c1")
	h.src.Commit("one")
	d1 := h.deploy("main")
	expectSucceeded(t, h, d1)
	h.mustRemote("vendor/a.php", "a1")
	h.mustRemote("vendor/lib/c.php", "c1")
	if log := h.log(d1.ID); !strings.Contains(log, "3 file(s) to upload in full (no current revision)") {
		t.Errorf("d1 log lacks the full upload line:\n%s", log)
	}
	m, err := h.st.GetBuildManifest(context.Background(), h.server.ID)
	if err != nil || len(m.Files) != 3 || m.DeploymentID != d1.ID {
		t.Fatalf("manifest after d1 = %+v, %v", m, err)
	}

	// Change b, drop a, add d: only those move.
	h.src.Write("app/deps/b.php", "b2")
	h.src.Remove("app/deps/a.php")
	h.src.Write("app/deps/d.php", "d1")
	h.src.Commit("two")
	d2 := h.deploy("main")
	expectSucceeded(t, h, d2)
	up, del := h.files(d2.ID)
	wantUp := []string{"deps/b.php", "deps/d.php", "vendor/b.php", "vendor/d.php"}
	if !reflect.DeepEqual(up, wantUp) || !reflect.DeepEqual(del, []string{"deps/a.php", "vendor/a.php"}) {
		t.Errorf("d2 files: up %v del %v", up, del)
	}
	h.mustNotRemote("vendor/a.php")
	h.mustRemote("vendor/b.php", "b2")
	h.mustRemote("vendor/lib/c.php", "c1")
	h.mustRemote("vendor/autoload.php", "<?php // composer") // untracked: never in a manifest
	h.mustRemote("vendor/local.keep", "excluded, never touched")
	if log := h.log(d2.ID); !strings.Contains(log, "2 file(s) to upload, 1 unchanged (skipped), 1 to delete") {
		t.Errorf("d2 log lacks the build counts:\n%s", log)
	}

	// Nothing changed: nothing moves.
	d3 := h.deploy("main")
	expectSucceeded(t, h, d3)
	if up, del := h.files(d3.ID); len(up)+len(del) != 0 {
		t.Errorf("d3 files: up %v del %v", up, del)
	}

	// full_build_upload ignores the manifest.
	d, err := h.mgr.Enqueue(context.Background(), Request{Server: h.reloadServer(), Trigger: TriggerManual,
		TriggeredBy: "test", FullBuildUpload: true})
	if err != nil {
		t.Fatal(err)
	}
	d4 := h.wait(d.ID)
	expectSucceeded(t, h, d4)
	if !d4.FullBuildUpload {
		t.Error("full_build_upload not stored on the deployment")
	}
	if up, _ := h.files(d4.ID); !reflect.DeepEqual(up, []string{"vendor/b.php", "vendor/d.php", "vendor/lib/c.php"}) {
		t.Errorf("d4 uploads = %v", up)
	}

	// A deploy whose after-command fails has still changed the server.
	h.updateServer(func(s *store.Server) { s.AfterCommands = []store.Command{{Name: "boom", Run: "exit 3"}} })
	h.src.Write("app/deps/b.php", "b3")
	h.src.Remove("app/deps/d.php")
	h.src.Commit("three")
	d5 := h.deploy("main")
	if d5.Status != store.StatusFailed || d5.FailedStep != StepAfter {
		t.Fatalf("d5: %s at %s", d5.Status, d5.FailedStep)
	}
	h.mustRemote("vendor/b.php", "b3")
	h.mustNotRemote("vendor/d.php")

	// Going back to b2 and d1 must upload both again, though the last
	// successful manifest had exactly those contents.
	h.updateServer(func(s *store.Server) { s.AfterCommands = nil })
	h.src.Write("app/deps/b.php", "b2")
	h.src.Write("app/deps/d.php", "d1")
	h.src.Commit("four")
	d6 := h.deploy("main")
	expectSucceeded(t, h, d6)
	h.mustRemote("vendor/b.php", "b2")
	h.mustRemote("vendor/d.php", "d1")

	// Clearing the current revision means a full upload again.
	h.updateServer(func(s *store.Server) { s.CurrentRevision = "" })
	d7 := h.deploy("main")
	expectSucceeded(t, h, d7)
	if up, _ := h.files(d7.ID); !reflect.DeepEqual(up[len(up)-3:], []string{"vendor/b.php", "vendor/d.php", "vendor/lib/c.php"}) {
		t.Errorf("d7 uploads = %v", up)
	}

	// Changing the output paths makes the manifest not apply.
	h.project.BuildOutputPaths = []string{"vendor/lib"}
	if err := h.st.UpdateProject(context.Background(), h.project); err != nil {
		t.Fatal(err)
	}
	d8 := h.deploy("main")
	expectSucceeded(t, h, d8)
	if !strings.Contains(h.log(d8.ID), "(build output paths changed)") {
		t.Errorf("d8 log lacks the reason:\n%s", h.log(d8.ID))
	}
	h.mustRemote("vendor/b.php", "b2") // no longer an output: left alone
}

func TestBuild_FailureAndTimeout(t *testing.T) {
	h := newHarness(t, true)
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")

	h.project.BuildCommands = []store.Command{{Name: "slow", Run: "sleep 10", Timeout: time.Second}}
	_ = h.st.UpdateProject(context.Background(), h.project)
	start := time.Now()
	d := h.deploy("main")
	if d.Status != store.StatusFailed || d.FailedStep != StepBuild || !strings.Contains(d.Error, "timed out") {
		t.Fatalf("d = %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
	if time.Since(start) > 8*time.Second {
		t.Error("build timeout did not kill the command promptly")
	}
	h.mustNotRemote("index.php")

	h.project.BuildCommands = []store.Command{{Name: "broken", Run: "exit 3"}}
	_ = h.st.UpdateProject(context.Background(), h.project)
	d = h.deploy("main")
	if d.FailedStep != StepBuild || !strings.Contains(d.Error, "status 3") {
		t.Fatalf("d = %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
}

func TestOneDeployPerServerAtATime(t *testing.T) {
	h := newHarness(t, true)
	h.updateServer(func(s *store.Server) {
		s.BeforeCommands = []store.Command{{Name: "slow", Run: "sleep 0.4"}}
	})
	h.src.Write("app/index.php", "v1")
	c1 := h.src.Commit("one")

	a := h.enqueue("main")
	b := h.enqueue("main")
	if running, queued := h.mgr.ServerState(h.server.ID); running != a.ID || !reflect.DeepEqual(queued, []int64{b.ID}) {
		t.Errorf("server state = %d %v, want %d [%d]", running, queued, a.ID, b.ID)
	}
	da, db := h.wait(a.ID), h.wait(b.ID)
	expectSucceeded(t, h, da)
	expectSucceeded(t, h, db)
	if db.StartedAt.Before(da.FinishedAt) {
		t.Errorf("second deploy started at %s before the first finished at %s", db.StartedAt, da.FinishedAt)
	}
	if db.StartRevision != c1 {
		t.Errorf("queued deploy should start from the revision the first one set, got %q", db.StartRevision)
	}
}

func TestGlobalConcurrency(t *testing.T) {
	h := newHarness(t, true)
	h.mgr.Close(time.Second)
	h.mgr = NewManager(h.st, gitrepo.New(h.dataDir), Options{DataDir: h.dataDir, Concurrency: 1})
	if err := h.mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.mgr.Close(5 * time.Second) })

	second := *h.server
	second.ID, second.Name = 0, "staging"
	second.BeforeCommands = []store.Command{{Name: "slow", Run: "sleep 0.3"}}
	if err := h.st.CreateServer(context.Background(), &second); err != nil {
		t.Fatal(err)
	}
	h.updateServer(func(s *store.Server) { s.BeforeCommands = second.BeforeCommands })
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")

	a := h.enqueue("main")
	b, err := h.mgr.Enqueue(context.Background(), Request{Server: &second, Trigger: TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	da, db := h.wait(a.ID), h.wait(b.ID)
	if db.StartedAt.Before(da.FinishedAt) {
		t.Error("concurrency 1 allowed two deployments at once")
	}
}

func TestCancel(t *testing.T) {
	h := newHarness(t, true)
	h.updateServer(func(s *store.Server) {
		s.BeforeCommands = []store.Command{
			{Name: "first", Run: "sleep 0.5; touch first-done"},
			{Name: "second", Run: "touch second-done"},
		}
	})
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")

	running := h.enqueue("main")
	queued := h.enqueue("main")

	// Cancel the queued one: it ends at once without running anything.
	if err := h.mgr.Cancel(context.Background(), queued.ID); err != nil {
		t.Fatal(err)
	}
	// Wait until the running one is inside its first before-command.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		d, _ := h.st.GetDeployment(context.Background(), running.ID)
		if stepStatus(d)[StepBefore] == store.StepRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := h.mgr.Cancel(context.Background(), running.ID); err != nil {
		t.Fatal(err)
	}

	dq := h.wait(queued.ID)
	if dq.Status != store.StatusFailed || !dq.Cancelled || dq.FailedStep != StepQueue {
		t.Errorf("queued: %s cancelled=%v at %q", dq.Status, dq.Cancelled, dq.FailedStep)
	}
	dr := h.wait(running.ID)
	if dr.Status != store.StatusFailed || !dr.Cancelled || dr.Error != "cancelled" {
		t.Errorf("running: %s cancelled=%v error %q", dr.Status, dr.Cancelled, dr.Error)
	}
	if _, err := os.Stat(filepath.Join(h.home, "first-done")); err != nil {
		t.Error("cancel interrupted a running command; it must finish")
	}
	if _, err := os.Stat(filepath.Join(h.home, "second-done")); err == nil {
		t.Error("a command ran after cancel")
	}
	h.mustNotRemote("index.php")
	if h.reloadServer().CurrentRevision != "" {
		t.Error("cancelled deploy advanced the current revision")
	}
	if err := h.mgr.Cancel(context.Background(), running.ID); err != ErrFinished {
		t.Errorf("cancel finished: %v", err)
	}
}

func TestPreviewAndBadRevision(t *testing.T) {
	h := newHarness(t, true)
	h.src.Write("app/a.php", "a")
	h.src.Write("app/tests/x.php", "x")
	c1 := h.src.Commit("one")

	plan, err := h.mgr.Preview(context.Background(), h.project, h.reloadServer(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.FullUpload || plan.EndRevision != c1 || !reflect.DeepEqual(plan.Uploads, []string{"a.php"}) {
		t.Errorf("plan = %+v", plan)
	}
	expectSucceeded(t, h, h.deploy("main"))

	h.src.Remove("app/a.php")
	h.src.Write("app/b.php", "b")
	h.src.Commit("two")
	plan, err = h.mgr.Preview(context.Background(), h.project, h.reloadServer(), "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if plan.FullUpload || !reflect.DeepEqual(plan.Uploads, []string{"b.php"}) || !reflect.DeepEqual(plan.Deletes, []string{"a.php"}) {
		t.Errorf("plan = %+v", plan)
	}
	if _, ok := h.remote("b.php"); ok {
		t.Error("preview must not deploy")
	}
	if plan.BuildPending || len(plan.BuildUploads) != 0 || plan.BuildFullUpload {
		t.Errorf("no build outputs declared: plan = %+v", plan)
	}
	h.project.BuildOutputPaths = []string{"vendor"}
	plan, err = h.mgr.Preview(context.Background(), h.project, h.reloadServer(), "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.BuildPending || !plan.BuildFullUpload || plan.BuildFullReason == "" || plan.BuildUploads == nil {
		t.Errorf("build outputs declared: plan = %+v", plan)
	}
	h.project.BuildOutputPaths = nil

	d := h.deploy("no-such-branch")
	if d.Status != store.StatusFailed || d.FailedStep != StepFetch {
		t.Errorf("bad revision: %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}

	// A current revision that is not in the repository (rewritten history)
	// fails at fetch with a hint, before touching the server.
	h.updateServer(func(s *store.Server) { s.CurrentRevision = strings.Repeat("ab", 20) })
	d = h.deploy("main")
	if d.FailedStep != StepFetch || !strings.Contains(d.Error, "by hand") {
		t.Errorf("missing start revision: %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
	h.mustNotRemote("b.php")
}

func TestStartRecoversUnfinished(t *testing.T) {
	h := newHarness(t, true)
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")
	h.mgr.Close(time.Second)

	ctx := context.Background()
	crashed := &store.Deployment{ProjectID: h.project.ID, ServerID: h.server.ID, Trigger: TriggerManual, Revision: "main"}
	if err := h.st.CreateDeployment(ctx, crashed, Steps); err != nil {
		t.Fatal(err)
	}
	crashed.Status, crashed.StartedAt = store.StatusRunning, time.Now()
	_ = h.st.UpdateDeployment(ctx, crashed)
	crashed.Steps[7].Status = store.StepRunning
	_ = h.st.UpdateStep(ctx, crashed.ID, crashed.Steps[7])
	waiting := &store.Deployment{ProjectID: h.project.ID, ServerID: h.server.ID, Trigger: TriggerManual, Revision: "main"}
	if err := h.st.CreateDeployment(ctx, waiting, Steps); err != nil {
		t.Fatal(err)
	}

	h.mgr = NewManager(h.st, gitrepo.New(h.dataDir), Options{DataDir: h.dataDir})
	if err := h.mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.mgr.Close(5 * time.Second) })

	dc, _ := h.st.GetDeployment(ctx, crashed.ID)
	if dc.Status != store.StatusFailed || dc.FailedStep != StepTransfer || !strings.Contains(dc.Error, "restarted") {
		t.Errorf("crashed = %s at %q: %s", dc.Status, dc.FailedStep, dc.Error)
	}
	expectSucceeded(t, h, h.wait(waiting.ID))
}

func TestRetentionPrunesDeploymentsAndLogs(t *testing.T) {
	h := newHarness(t, true)
	h.mgr.Close(time.Second)
	h.mgr = NewManager(h.st, gitrepo.New(h.dataDir), Options{DataDir: h.dataDir, Retention: 2})
	if err := h.mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.mgr.Close(5 * time.Second) })
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")
	first := h.deploy("main")
	h.deploy("main")
	h.deploy("main")
	if _, err := h.st.GetDeployment(context.Background(), first.ID); err == nil {
		t.Error("oldest deployment not pruned")
	}
	if _, err := os.Stat(LogPath(h.dataDir, first.ID)); !os.IsNotExist(err) {
		t.Error("pruned deployment's log file not removed")
	}
}

func TestReadLogOffsets(t *testing.T) {
	dir := t.TempDir()
	AppendLog(dir, 1, "hello world")
	b, next, err := ReadLog(dir, 1, 0, 5)
	if err != nil || string(b) != "hello" || next != 5 {
		t.Fatalf("got %q %d %v", b, next, err)
	}
	b, next, _ = ReadLog(dir, 1, next, 100)
	if string(b) != " world" || next != 11 {
		t.Errorf("got %q %d", b, next)
	}
	b, next, _ = ReadLog(dir, 1, next, 100)
	if len(b) != 0 || next != 11 {
		t.Errorf("at EOF got %q %d", b, next)
	}
	if b, next, err := ReadLog(dir, 99, 0, 10); err != nil || len(b) != 0 || next != 0 {
		t.Errorf("missing log: %q %d %v", b, next, err)
	}
	info, _ := os.Stat(LogPath(dir, 1))
	if info.Mode().Perm() != 0o600 {
		t.Errorf("log mode = %o", info.Mode().Perm())
	}
}

func TestPauseFailsQueuedDeployments(t *testing.T) {
	h := newHarness(t, true)
	h.updateServer(func(s *store.Server) {
		s.BeforeCommands = []store.Command{{Name: "slow", Run: "sleep 0.5"}}
	})
	h.src.Write("app/index.php", "v1")
	c1 := h.src.Commit("one")

	running := h.enqueue("main")
	queued := h.enqueue("main")
	// Wait until the first one is past the queue.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		d, _ := h.st.GetDeployment(context.Background(), running.ID)
		if stepStatus(d)[StepBefore] == store.StepRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p, err := h.st.GetProjectByID(context.Background(), h.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.Paused, p.PausedReason = true, "maintenance"
	if err := h.st.UpdateProject(context.Background(), p); err != nil {
		t.Fatal(err)
	}

	// Past the queue: runs to the end.
	expectSucceeded(t, h, h.wait(running.ID))
	// Still queued when paused: fails as it would leave the queue.
	dq := h.wait(queued.ID)
	if dq.Status != store.StatusFailed || dq.FailedStep != StepQueue || dq.Error != "project paused" || dq.Cancelled {
		t.Fatalf("queued = %s at %q: %q cancelled=%v", dq.Status, dq.FailedStep, dq.Error, dq.Cancelled)
	}
	for name, st := range stepStatus(dq) {
		want := store.StepSkipped
		if name == StepQueue {
			want = store.StepFailed
		}
		if st != want {
			t.Errorf("step %s = %s, want %s", name, st, want)
		}
	}
	if !strings.Contains(h.log(dq.ID), "failed at queue: project paused") {
		t.Errorf("log = %s", h.log(dq.ID))
	}
	if got := h.reloadServer().CurrentRevision; got != c1 {
		t.Errorf("current revision = %q, want %q", got, c1)
	}
}
