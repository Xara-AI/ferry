package transfer

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xara-AI/ferry/internal/store"
)

// localRunner runs commands the way the SSH runner does: sh -c from the
// login's home directory.
func localRunner(home string, log *[]string) Runner {
	return func(ctx context.Context, command string, out io.Writer) (int, error) {
		*log = append(*log, command)
		cmd := exec.CommandContext(ctx, "sh", "-c", command)
		cmd.Dir, cmd.Stdout, cmd.Stderr = home, out, out
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		return 0, err
	}
}

func TestShipArchive(t *testing.T) {
	e := newEnv(t)
	root := filepath.Join(e.remoteHome, "www")
	write(t, root, "index.php", "old")
	write(t, root, "keep.txt", "untracked")
	write(t, e.local, "index.php", "new")
	write(t, e.local, "deep/dir/a b.php", "spaces")
	write(t, e.local, "it's.php", "quote")
	write(t, e.local, "-dash.php", "dash")
	write(t, e.local, "bin/tool", "#!/bin/sh")
	if err := os.Chmod(filepath.Join(e.local, "bin/tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	var cmds []string
	var files []string
	st, err := ShipArchive(context.Background(), e.sc, ArchiveJob{
		LocalRoot: e.local, RemoteRoot: "www", TempDir: t.TempDir(), Run: localRunner(e.remoteHome, &cmds),
		Files:  []string{"index.php", "deep/dir/a b.php", "it's.php", "-dash.php", "bin/tool"},
		OnFile: func(fc store.FileChange) { files = append(files, fc.Path) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Files != 5 || st.Bytes == 0 || len(files) != 5 {
		t.Errorf("stats %+v, files %v", st, files)
	}
	for rel, want := range map[string]string{"index.php": "new", "deep/dir/a b.php": "spaces", "it's.php": "quote",
		"-dash.php": "dash", "keep.txt": "untracked"} {
		if got := read(t, root, rel); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	info, _ := os.Stat(filepath.Join(root, "bin/tool"))
	if info.Mode().Perm() != 0o755 {
		t.Errorf("bin/tool mode = %v", info.Mode())
	}
	info, _ = os.Stat(filepath.Join(root, "index.php"))
	if info.Mode().Perm() != 0o644 {
		t.Errorf("index.php mode = %v", info.Mode())
	}
	if left := tempLeftovers(t, e.remoteHome); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
	if len(cmds) != 3 || !strings.HasPrefix(cmds[0], "cd 'www' && mkdir -m 700 '.ferry-") {
		t.Errorf("commands = %q", cmds)
	}
}

func TestShipArchive_RefusesDirectoryTargetAndCleansUp(t *testing.T) {
	e := newEnv(t)
	root := filepath.Join(e.remoteHome, "www")
	write(t, root, "a.php", "old a")
	write(t, root, "z/inside.php", "z is a directory on the server")
	write(t, e.local, "a.php", "new a")
	write(t, e.local, "z", "now a file")
	var cmds []string
	_, err := ShipArchive(context.Background(), e.sc, ArchiveJob{
		LocalRoot: e.local, RemoteRoot: "www", TempDir: t.TempDir(), Run: localRunner(e.remoteHome, &cmds),
		Files: []string{"a.php", "z"},
	})
	var ae *ArchiveError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %v, want an ArchiveError", err)
	}
	if read(t, root, "z/inside.php") != "z is a directory on the server" {
		t.Error("directory target was touched")
	}
	if left := tempLeftovers(t, e.remoteHome); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func TestShipArchive_CancelBeforeExtraction(t *testing.T) {
	e := newEnv(t)
	root := filepath.Join(e.remoteHome, "www")
	write(t, root, "a.php", "old")
	write(t, e.local, "a.php", "new")
	var cmds []string
	_, err := ShipArchive(context.Background(), e.sc, ArchiveJob{
		LocalRoot: e.local, RemoteRoot: "www", TempDir: t.TempDir(), Run: localRunner(e.remoteHome, &cmds),
		Files: []string{"a.php"}, Cancelled: func() bool { return true },
	})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v, want ErrCancelled", err)
	}
	if read(t, root, "a.php") != "old" {
		t.Error("a cancel before extraction changed a live file")
	}
	if left := tempLeftovers(t, e.remoteHome); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
	if len(cmds) != 1 || !strings.Contains(cmds[0], "rm -rf") {
		t.Errorf("commands = %q, want only the cleanup", cmds)
	}
}

func TestShipArchive_RejectsEscapingPaths(t *testing.T) {
	e := newEnv(t)
	var cmds []string
	for _, p := range []string{"../evil", "/etc/passwd", "a/../../evil"} {
		_, err := ShipArchive(context.Background(), e.sc, ArchiveJob{LocalRoot: e.local, RemoteRoot: "www",
			TempDir: t.TempDir(), Run: localRunner(e.remoteHome, &cmds), Files: []string{p}})
		if err == nil {
			t.Errorf("%s: want error", p)
		}
	}
	if len(cmds) != 0 {
		t.Errorf("commands ran for escaping paths: %q", cmds)
	}
}

func TestSplitArchivable(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.php", "a")
	if err := os.Symlink("a.php", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	reg, other := SplitArchivable(dir, []string{"a.php", "link"})
	if len(reg) != 1 || reg[0] != "a.php" || len(other) != 1 || other[0] != "link" {
		t.Errorf("regular %v, other %v", reg, other)
	}
}
