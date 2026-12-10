package transfer

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/store"
)

// Runner runs one shell command on the server, through the same runner
// (locale, timeout) as before and after commands, from the login's home
// directory. Output goes to out; a non-zero exit is not an error.
type Runner func(ctx context.Context, command string, out io.Writer) (int, error)

// ProbeCommand checks that a server has what an archive transfer uses.
const ProbeCommand = "tar --version && gzip --version && command -v mkdir && command -v mv && command -v rm"

// ArchiveJob ships regular files as one tar.gz.
type ArchiveJob struct {
	LocalRoot  string
	RemoteRoot string
	Files      []string // regular files only, relative to both roots
	TempDir    string   // local directory for the archive file

	Run       Runner
	Log       io.Writer
	Cancelled func() bool
	OnFile    func(store.FileChange) // called for every file once it is in place
}

// ArchiveStats describes a finished archive transfer.
type ArchiveStats struct {
	Files   int
	Bytes   int64 // compressed archive size
	Upload  time.Duration
	Extract time.Duration
	Move    time.Duration
}

// ArchiveError is an archive transfer that failed in a way per-file SFTP
// may still succeed at (no tar on the server, extraction failed...). The
// server holds no half-written live file: at most some files were already
// moved into place whole, which a retry uploads again.
type ArchiveError struct{ Err error }

func (e *ArchiveError) Error() string { return e.Err.Error() }
func (e *ArchiveError) Unwrap() error { return e.Err }

// SplitArchivable separates the uploads an archive can carry (regular
// files) from the rest (symlinks, which go one by one).
func SplitArchivable(localRoot string, uploads []string) (regular, other []string) {
	for _, p := range uploads {
		info, err := os.Lstat(filepath.Join(localRoot, filepath.FromSlash(p)))
		if err == nil && info.Mode().IsRegular() {
			regular = append(regular, p)
		} else {
			other = append(other, p)
		}
	}
	return regular, other
}

// ShipArchive uploads j.Files as one archive:
//
//  1. a tar.gz of exactly those files is built locally and uploaded over
//     SFTP to <root>/.ferry-<id>.tar.gz, with a move script next to it;
//  2. `cd <root> && mkdir -m 700 .ferry-<id>.d && tar -xpzf
//     .ferry-<id>.tar.gz -C .ferry-<id>.d` extracts it beside the live files;
//  3. `cd <root> && sh .ferry-<id>.sh` creates missing directories and
//     renames every extracted file over its target (mv -f within one file
//     system is rename(2), so each file appears whole);
//  4. `cd <root> && rm -rf .ferry-<id>.d .ferry-<id>.tar.gz .ferry-<id>.sh`
//     runs whatever happened.
//
// A cancel before extraction leaves only the temp files, which are
// removed. Failures the per-file path might not share are *ArchiveError.
func ShipArchive(ctx context.Context, sc *sftp.Client, j ArchiveJob) (ArchiveStats, error) {
	st := ArchiveStats{Files: len(j.Files)}
	if j.Log == nil {
		j.Log = io.Discard
	}
	cancelled := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if j.Cancelled != nil && j.Cancelled() {
			return ErrCancelled
		}
		return nil
	}
	files := append([]string(nil), j.Files...)
	sort.Strings(files)
	for i, p := range files {
		c, err := cleanRel(p)
		if err != nil {
			return st, err
		}
		files[i] = c
	}
	root := j.RemoteRoot
	if root == "" {
		root = "."
	}

	local, err := os.CreateTemp(j.TempDir, "ferry-*.tar.gz")
	if err != nil {
		return st, &ArchiveError{fmt.Errorf("build archive: %w", err)}
	}
	defer func() { _ = os.Remove(local.Name()) }()
	if err := writeArchive(local, j.LocalRoot, files); err != nil {
		_ = local.Close()
		return st, &ArchiveError{fmt.Errorf("build archive: %w", err)}
	}
	if st.Bytes, err = local.Seek(0, io.SeekCurrent); err != nil {
		_ = local.Close()
		return st, &ArchiveError{fmt.Errorf("build archive: %w", err)}
	}
	if _, err := local.Seek(0, io.SeekStart); err != nil {
		_ = local.Close()
		return st, &ArchiveError{fmt.Errorf("build archive: %w", err)}
	}
	defer func() { _ = local.Close() }()

	id := ".ferry-" + randHex()
	arc, dir, script := id+".tar.gz", id+".d", id+".sh"
	q := remote.ShellQuote
	run := func(ctx context.Context, what, cmd string) error {
		code, err := j.Run(ctx, "cd "+q(root)+" && "+cmd, j.Log)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit status %d", code)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	}
	if err := sc.MkdirAll(root); err != nil {
		return st, &ArchiveError{fmt.Errorf("mkdir %s: %w", root, err)}
	}
	defer func() {
		// Also after a cancel: the temp files must not stay behind.
		if err := run(context.WithoutCancel(ctx), "remove temp files", "rm -rf "+q(dir)+" "+q(arc)+" "+q(script)); err != nil {
			_, _ = fmt.Fprintf(j.Log, "archive cleanup failed (remove %s* in %s by hand): %v\n", id, root, err)
		}
	}()

	start := time.Now()
	if err := uploadFile(sc, local, path.Join(root, arc)); err != nil {
		return st, &ArchiveError{fmt.Errorf("upload archive: %w", err)}
	}
	if err := uploadBytes(sc, moveScript(dir, files), path.Join(root, script)); err != nil {
		return st, &ArchiveError{fmt.Errorf("upload move script: %w", err)}
	}
	st.Upload = time.Since(start)
	_, _ = fmt.Fprintf(j.Log, "archive uploaded: %s in %s\n", humanBytes(st.Bytes), st.Upload.Round(time.Millisecond))

	if err := cancelled(); err != nil {
		return st, err
	}
	start = time.Now()
	if err := run(ctx, "extract", "mkdir -m 700 "+q(dir)+" && tar -xpzf "+q(arc)+" -C "+q(dir)); err != nil {
		return st, &ArchiveError{err}
	}
	st.Extract = time.Since(start)
	start = time.Now()
	if err := run(ctx, "move into place", "sh "+q(script)); err != nil {
		return st, &ArchiveError{err}
	}
	st.Move = time.Since(start)
	_, _ = fmt.Fprintf(j.Log, "archive extracted in %s, %d file(s) moved into place in %s\n",
		st.Extract.Round(time.Millisecond), len(files), st.Move.Round(time.Millisecond))
	for _, p := range files {
		_, _ = fmt.Fprintf(j.Log, "upload %s\n", p)
		if j.OnFile != nil {
			j.OnFile(store.FileChange{Action: store.ActionUpload, Path: p})
		}
	}
	return st, nil
}

// writeArchive writes a tar.gz of files (regular files, relative paths
// already checked) with mode 0755 for executables and 0644 otherwise.
func writeArchive(w io.Writer, localRoot string, files []string) error {
	bw := bufio.NewWriterSize(w, 1<<20)
	zw, err := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zw)
	for _, p := range files {
		if err := addFile(tw, localRoot, p); err != nil {
			return fmt.Errorf("archive %s: %w", p, err)
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return bw.Flush()
}

func addFile(tw *tar.Writer, localRoot, rel string) error {
	f, err := os.Open(filepath.Join(localRoot, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	mode := int64(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: rel, Mode: mode, Size: info.Size(),
		ModTime: info.ModTime()}); err != nil {
		return err
	}
	n, err := io.Copy(tw, f)
	if err == nil && n != info.Size() {
		err = fs.ErrInvalid
	}
	return err
}

// moveScript renames every extracted file over its target. A target that
// is a directory stops it (mv would move the file into it); per-file SFTP
// refuses that case too.
func moveScript(dir string, files []string) []byte {
	q := remote.ShellQuote
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString("t=" + q(dir) + "\n")
	b.WriteString(`m() { if [ -d "$1" ] && [ ! -L "$1" ]; then echo "ferry: $1 is a directory" >&2; exit 1; fi; mv -f -- "$t/$1" "$1"; }` + "\n")
	dirs := map[string]bool{}
	for _, p := range files {
		if d := path.Dir(p); d != "." && !dirs[d] {
			dirs[d] = true
		}
	}
	sorted := make([]string, 0, len(dirs))
	for d := range dirs {
		sorted = append(sorted, d)
	}
	sort.Strings(sorted)
	for _, d := range sorted {
		b.WriteString("mkdir -p -- " + q(d) + "\n")
	}
	for _, p := range files {
		b.WriteString("m " + q(p) + "\n")
	}
	return []byte(b.String())
}

func uploadFile(sc *sftp.Client, src io.Reader, target string) error {
	dst, err := sc.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_EXCL)
	if err != nil {
		return err
	}
	if _, err := dst.ReadFrom(src); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return sc.Chmod(target, 0o600)
}

func uploadBytes(sc *sftp.Client, data []byte, target string) error {
	return uploadFile(sc, strings.NewReader(string(data)), target)
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
