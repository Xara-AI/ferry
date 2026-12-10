package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xara-AI/ferry/internal/store"
)

// fakeTar puts a tar first on PATH (for the SSH test server's commands)
// that runs body as a shell script, with the real tar in $REAL.
func fakeTar(t *testing.T, body string) {
	t.Helper()
	real, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("no tar on this machine")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nREAL=" + real + "\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "tar"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func countCommands(h *harness, sub string) int {
	n := 0
	for _, c := range h.ssh.Commands() {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func TestArchiveTransfer(t *testing.T) {
	h := newHarness(t, true)
	h.updateServer(func(s *store.Server) { s.TransferMode = store.TransferModeArchive })
	h.src.Write("app/index.php", "v1")
	h.src.Write("app/src/A.php", "A")
	h.src.Write("app/src/B.php", "B")
	h.src.Symlink("app/current.php", "index.php")
	h.src.Commit("one")
	d := h.deploy("main")
	expectSucceeded(t, h, d)
	h.mustRemote("index.php", "v1")
	h.mustRemote("src/B.php", "B")
	if target, err := os.Readlink(filepath.Join(h.docroot, "current.php")); err != nil || target != "index.php" {
		t.Errorf("symlink = %q, %v", target, err)
	}
	h.untrackedSurvive()
	log := h.log(d.ID)
	for _, want := range []string{"transfer mode: archive (forced by transfer_mode archive), 3 file(s) in it, 1 one by one",
		"archive probe: tar and gzip available", "archive uploaded:", "moved into place in"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if up, _ := h.files(d.ID); len(up) != 4 {
		t.Errorf("uploads = %v", up)
	}
	entries, _ := os.ReadDir(h.docroot)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ferry-") {
			t.Errorf("temp left on the server: %s", e.Name())
		}
	}
	if pr := h.reloadServer().ArchiveProbe; !pr.OK || pr.Target == "" {
		t.Errorf("probe not cached: %+v", pr)
	}

	// The probe is cached: a second deploy does not run it again.
	h.src.Write("app/src/A.php", "A2")
	h.src.Commit("two")
	expectSucceeded(t, h, h.deploy("main"))
	h.mustRemote("src/A.php", "A2")
	if n := countCommands(h, "tar --version"); n != 1 {
		t.Errorf("probe ran %d times, want 1", n)
	}

	// transfer_mode files never archives.
	h.updateServer(func(s *store.Server) { s.TransferMode = store.TransferModeFiles })
	h.src.Write("app/src/A.php", "A3")
	h.src.Commit("three")
	d = h.deploy("main")
	expectSucceeded(t, h, d)
	if !strings.Contains(h.log(d.ID), "transfer mode: files (transfer_mode files)") {
		t.Errorf("log:\n%s", h.log(d.ID))
	}
}

func TestArchiveThreshold(t *testing.T) {
	h := newHarness(t, true)
	h.mgr.opts.ArchiveThreshold = 3
	h.src.Write("app/a.php", "a")
	h.src.Write("app/b.php", "b")
	h.src.Write("app/c.php", "c")
	h.src.Commit("one")
	d := h.deploy("main")
	expectSucceeded(t, h, d)
	if !strings.Contains(h.log(d.ID), "transfer mode: archive (3 uploads, threshold 3)") {
		t.Errorf("log:\n%s", h.log(d.ID))
	}
	h.src.Write("app/a.php", "a2")
	h.src.Commit("two")
	d = h.deploy("main")
	expectSucceeded(t, h, d)
	h.mustRemote("a.php", "a2")
	if !strings.Contains(h.log(d.ID), "transfer mode: files (1 upload(s), below the archive threshold of 3)") {
		t.Errorf("log:\n%s", h.log(d.ID))
	}
}

func TestArchiveFallbackWithoutTar(t *testing.T) {
	fakeTar(t, `echo "tar: command not found" >&2; exit 127`)
	h := newHarness(t, true)
	h.updateServer(func(s *store.Server) { s.TransferMode = store.TransferModeArchive })
	h.src.Write("app/a.php", "a")
	h.src.Commit("one")
	d := h.deploy("main")
	expectSucceeded(t, h, d)
	h.mustRemote("a.php", "a")
	if log := h.log(d.ID); !strings.Contains(log, "transfer mode: files (fallback: archive probe failed: exit status 127") {
		t.Errorf("log:\n%s", log)
	}
	if pr := h.reloadServer().ArchiveProbe; pr.OK || pr.Detail == "" {
		t.Errorf("failed probe not cached: %+v", pr)
	}
	// Cached: not probed again within the TTL.
	h.src.Write("app/a.php", "a2")
	h.src.Commit("two")
	expectSucceeded(t, h, h.deploy("main"))
	h.mustRemote("a.php", "a2")
	if n := countCommands(h, "tar --version"); n != 1 {
		t.Errorf("probe ran %d times, want 1", n)
	}
}

func TestArchiveFallbackWhenExtractionFails(t *testing.T) {
	fakeTar(t, `[ "$1" = --version ] && exec "$REAL" --version; echo "tar: disk full" >&2; exit 2`)
	h := newHarness(t, true)
	h.updateServer(func(s *store.Server) { s.TransferMode = store.TransferModeArchive })
	h.src.Write("app/a.php", "a")
	h.src.Write("app/b/c.php", "c")
	h.src.Commit("one")
	d := h.deploy("main")
	expectSucceeded(t, h, d)
	h.mustRemote("a.php", "a")
	h.mustRemote("b/c.php", "c")
	log := h.log(d.ID)
	if !strings.Contains(log, "archive transfer failed, falling back to one SFTP upload per file: extract: exit status 2") ||
		!strings.Contains(log, "tar: disk full") {
		t.Errorf("log:\n%s", log)
	}
	if up, _ := h.files(d.ID); len(up) != 2 {
		t.Errorf("uploads = %v", up)
	}
	entries, _ := os.ReadDir(h.docroot)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ferry-") {
			t.Errorf("temp left on the server: %s", e.Name())
		}
	}
}
