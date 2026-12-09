package gitrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Xara-AI/ferry/internal/gittest"
	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/sshtest"
)

func TestFetchResolveCheckoutDiffTree(t *testing.T) {
	ctx := context.Background()
	src := gittest.New(t)
	src.Write("README.md", "root readme, outside app/\n")
	src.Write("app/index.php", "v1")
	src.Write("app/src/Keep.php", "keep")
	src.Write("app/src/Old.php", "old name, renamed later, long enough content for rename detection\n")
	src.Write("app/gone.php", "deleted later")
	src.Write("app/tests/FooTest.php", "test")
	c1 := src.Commit("first")
	src.Git("tag", "v1")

	dataDir := t.TempDir()
	repos := New(dataDir)
	m := repos.Mirror("demo", src.URL(), nil)
	m.Lock()
	if err := m.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	m.Unlock()

	if sha, err := m.Resolve(ctx, "main"); err != nil || sha != c1 {
		t.Fatalf("Resolve(main) = %q, %v", sha, err)
	}
	if sha, err := m.Resolve(ctx, "v1"); err != nil || sha != c1 {
		t.Fatalf("Resolve(v1) = %q, %v", sha, err)
	}
	if sha, err := m.Resolve(ctx, c1[:8]); err != nil || sha != c1 {
		t.Fatalf("Resolve(short) = %q, %v", sha, err)
	}
	if _, err := m.Resolve(ctx, "nope"); err == nil {
		t.Error("Resolve(nope) should fail")
	}
	if _, err := m.Resolve(ctx, "--upload-pack=x"); err == nil {
		t.Error("option-looking revision must be refused")
	}

	tree, err := m.ListTree(ctx, c1, "app")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(tree)
	want := []string{"gone.php", "index.php", "src/Keep.php", "src/Old.php", "tests/FooTest.php"}
	if !reflect.DeepEqual(tree, want) {
		t.Errorf("tree = %v, want %v", tree, want)
	}

	// Second commit: modify, add, delete, rename, plus a change outside app/.
	src.Write("app/index.php", "v2")
	src.Write("app/new/Added.php", "added")
	src.Remove("app/gone.php")
	src.Move("app/src/Old.php", "app/src/New.php")
	src.Write("README.md", "changed outside app/")
	c2 := src.Commit("second")

	m.Lock()
	if err := m.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	m.Unlock()

	changes, err := m.Diff(ctx, c1, c2, "app")
	if err != nil {
		t.Fatal(err)
	}
	ex, _ := NewExcluder([]string{"tests/"})
	plan := PlanFromChanges(changes, ex)
	sort.Strings(plan.Uploads)
	sort.Strings(plan.Deletes)
	if !reflect.DeepEqual(plan.Uploads, []string{"index.php", "new/Added.php", "src/New.php"}) {
		t.Errorf("uploads = %v (changes %+v)", plan.Uploads, changes)
	}
	if !reflect.DeepEqual(plan.Deletes, []string{"gone.php", "src/Old.php"}) {
		t.Errorf("deletes = %v (changes %+v)", plan.Deletes, changes)
	}
	var sawRename bool
	for _, c := range changes {
		if c.Status == 'R' && c.OldPath == "src/Old.php" && c.Path == "src/New.php" {
			sawRename = true
		}
	}
	if !sawRename {
		t.Errorf("rename not detected: %+v", changes)
	}

	// Diff works backwards too (rollback).
	back, err := m.Diff(ctx, c2, c1, "app")
	if err != nil {
		t.Fatal(err)
	}
	bp := PlanFromChanges(back, nil)
	sort.Strings(bp.Deletes)
	if !reflect.DeepEqual(bp.Deletes, []string{"new/Added.php", "src/New.php"}) {
		t.Errorf("rollback deletes = %v", bp.Deletes)
	}

	work := filepath.Join(dataDir, "work", "1")
	m.Lock()
	if err := m.Checkout(ctx, c1, work); err != nil {
		t.Fatal(err)
	}
	m.Unlock()
	b, err := os.ReadFile(filepath.Join(work, "app", "index.php"))
	if err != nil || string(b) != "v1" {
		t.Errorf("checkout content = %q, %v", b, err)
	}
	m.Lock()
	if err := m.RemoveWorktree(ctx, work); err != nil {
		t.Fatal(err)
	}
	m.Unlock()
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Error("worktree not removed")
	}

	branches, err := m.Branches(ctx)
	if err != nil || len(branches) != 1 || branches[0].Name != "main" || branches[0].Commit != c2 {
		t.Errorf("branches = %+v, %v", branches, err)
	}
	log, err := m.Log(ctx, "main", 10)
	if err != nil || len(log) != 2 || log[0].SHA != c2 || log[0].Subject != "second" || log[1].SHA != c1 {
		t.Errorf("log = %+v, %v", log, err)
	}
}

func TestDiff_WholeRepoAndPathsWithSpaces(t *testing.T) {
	ctx := context.Background()
	src := gittest.New(t)
	src.Write("a b/c d.txt", "x")
	c1 := src.Commit("one")
	src.Write("a b/c d.txt", "y")
	src.Write("ünï.txt", "z")
	c2 := src.Commit("two")

	m := New(t.TempDir()).Mirror("p", src.URL(), nil)
	if err := m.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	ch, err := m.Diff(ctx, c1, c2, "")
	if err != nil {
		t.Fatal(err)
	}
	p := PlanFromChanges(ch, nil)
	sort.Strings(p.Uploads)
	if !reflect.DeepEqual(p.Uploads, []string{"a b/c d.txt", "ünï.txt"}) {
		t.Errorf("uploads = %q", p.Uploads)
	}
}

func TestParseNameStatus_SubdirBoundary(t *testing.T) {
	out := "R100\x00app/a.php\x00lib/a.php\x00R090\x00lib/b.php\x00app/b.php\x00M\x00other/x\x00"
	ch, err := parseNameStatus(out, "app")
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{{Status: 'D', Path: "a.php"}, {Status: 'A', Path: "b.php"}}
	if !reflect.DeepEqual(ch, want) {
		t.Errorf("changes = %+v", ch)
	}
	if _, err := parseNameStatus("M\x00", ""); err == nil {
		t.Error("want error on truncated output")
	}
}

func TestPlan_RenameOntoUploadedPathIsNotDeleted(t *testing.T) {
	// a.php renamed to b.php, and a new a.php added in the same range.
	p := PlanFromChanges([]Change{{Status: 'R', OldPath: "a.php", Path: "b.php"}, {Status: 'A', Path: "a.php"}}, nil)
	if len(p.Deletes) != 0 {
		t.Errorf("deletes = %v, want none", p.Deletes)
	}
}

func TestExcluder(t *testing.T) {
	ex, err := NewExcluder([]string{"tests/", "*.log", ".env", "config/secrets.php", "var/*/cache", "docs/**/*.md", " "})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"tests/FooTest.php":  true,
		"tests":              true,
		"src/tests/x.php":    false, // trailing-slash patterns are anchored
		"app.log":            true,
		"var/log/app.log":    true,
		".env":               true,
		"sub/.env":           true,
		".env.example":       false,
		"config/secrets.php": true,
		"config/other.php":   false,
		"var/prod/cache/a":   true,
		"var/prod/x/cache":   false,
		"docs/a.md":          true,
		"docs/x/y/z.md":      true,
		"docs/x/y/z.txt":     false,
		"index.php":          false,
		"testsuite/a.php":    false,
	}
	for p, want := range cases {
		if got := ex.Excluded(p); got != want {
			t.Errorf("Excluded(%q) = %v, want %v", p, got, want)
		}
	}
	if _, err := NewExcluder([]string{"/"}); err == nil {
		t.Error("pattern matching everything should be refused")
	}
	var none *Excluder
	if none.Excluded("x") {
		t.Error("nil excluder excludes nothing")
	}
}

func TestSanitize(t *testing.T) {
	got := sanitize("fatal: could not read https://user:ghp_secret@github.com/o/r.git")
	if strings.Contains(got, "ghp_secret") || !strings.Contains(got, "https://****@github.com") {
		t.Errorf("sanitize = %q", got)
	}
}

// TestFetch_OverSSHWithDeployKey exercises the real deploy key path: git
// runs ssh with a temp key file against the in-process SSH server, which
// serves git-upload-pack from a local repo.
func TestFetch_OverSSHWithDeployKey(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh client on this host")
	}
	ctx := context.Background()
	src := gittest.New(t)
	src.Write("f.txt", "hello")
	c1 := src.Commit("one")

	srv := sshtest.New(t, t.TempDir())
	kp, err := keys.Generate("ferry:deploy")
	if err != nil {
		t.Fatal(err)
	}
	srv.Authorize(t, kp.Public)

	dataDir := t.TempDir()
	url := "ssh://git@" + srv.Addr() + src.Dir
	repos := New(dataDir)
	m := repos.Mirror("p", url, kp.Private)
	if err := m.LsRemote(ctx); err != nil {
		t.Fatalf("LsRemote: %v", err)
	}
	if err := m.Fetch(ctx); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if sha, err := m.Resolve(ctx, "main"); err != nil || sha != c1 {
		t.Fatalf("Resolve = %q, %v", sha, err)
	}

	// The temp key file is gone after each command.
	entries, _ := os.ReadDir(filepath.Join(dataDir, "work", "keys"))
	if len(entries) != 0 {
		t.Errorf("%d temp key files left behind", len(entries))
	}
	// The git host's key got pinned on first contact.
	kh, err := os.ReadFile(filepath.Join(dataDir, "known_hosts"))
	if err != nil || !strings.Contains(string(kh), srv.HostKey()[len("ssh-ed25519 "):]) {
		t.Errorf("git host key not pinned in known_hosts")
	}

	// A key that is not authorized fails cleanly.
	other, _ := keys.Generate("")
	bad := repos.Mirror("q", url, other.Private)
	if err := bad.LsRemote(ctx); err == nil {
		t.Error("LsRemote with an unauthorized key should fail")
	}
}
