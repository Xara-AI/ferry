// Package transfer ships files to a server over SFTP, in place.
//
// Every upload is written to a temp name in the target's own directory and
// then renamed over the target, so a reader (PHP, a web server) never sees
// a half-written file. Missing directories are created. Deletes run only
// after every upload has succeeded. Nothing outside the given upload and
// delete lists is ever touched, so files the server has that git never
// tracked (vendor/, .env, var/, uploads) survive every deploy.
package transfer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/pkg/sftp"

	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/store"
)

// DefaultWorkers is how many files upload in parallel.
const DefaultWorkers = 4

// ErrCancelled is returned when Cancelled reported true between files.
var ErrCancelled = errors.New("transfer cancelled")

// Job describes one transfer.
type Job struct {
	LocalRoot  string // shipped root on the ferry host: workspace + subdirectory
	RemoteRoot string // server remote_path; relative paths are relative to the login's home

	Uploads []string // relative to both roots, "/"-separated
	Deletes []string

	// BuildOutputs are files or directories (relative to LocalRoot)
	// produced by the build. They are uploaded in full and never deleted.
	BuildOutputs []string
	Exclude      *gitrepo.Excluder // applied to build outputs (git paths are filtered upstream)

	Workers   int                    // 0 = DefaultWorkers
	Log       io.Writer              // one line per file; nil = discard
	Cancelled func() bool            // polled between files; nil = never
	OnFile    func(store.FileChange) // called after each file completes
}

// Result counts what was done.
type Result struct {
	Uploaded int
	Deleted  int
}

// Run executes the job: all uploads, then (only if all succeeded) all
// deletes.
func Run(ctx context.Context, sc *sftp.Client, j Job) (Result, error) {
	t := &transfer{sc: sc, job: j, dirs: map[string]bool{}}
	if t.job.Log == nil {
		t.job.Log = io.Discard
	}
	uploads, err := t.collectUploads()
	if err != nil {
		return Result{}, err
	}
	for _, p := range j.Deletes {
		if _, err := remoteJoin(j.RemoteRoot, p); err != nil {
			return Result{}, err
		}
	}
	if err := t.uploadAll(ctx, uploads); err != nil {
		return t.res, err
	}
	err = t.deleteAll(ctx)
	return t.res, err
}

type transfer struct {
	sc  *sftp.Client
	job Job

	mu    sync.Mutex // guards res, dirs, log writes, OnFile calls
	res   Result
	dirs  map[string]bool
	mkdir sync.Mutex
}

// collectUploads merges git uploads with expanded build outputs, deduped
// and sorted.
func (t *transfer) collectUploads() ([]string, error) {
	set := map[string]bool{}
	for _, p := range t.job.Uploads {
		set[p] = true
	}
	for _, out := range t.job.BuildOutputs {
		rel, err := cleanRel(out)
		if err != nil {
			return nil, fmt.Errorf("build output %q: %w", out, err)
		}
		root := filepath.Join(t.job.LocalRoot, filepath.FromSlash(rel))
		info, err := os.Lstat(root)
		if err != nil {
			return nil, fmt.Errorf("build output %q: %w", out, err)
		}
		if !info.IsDir() {
			if !t.job.Exclude.Excluded(rel) {
				set[rel] = true
			}
			continue
		}
		err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			r, err := filepath.Rel(t.job.LocalRoot, p)
			if err != nil {
				return err
			}
			r = filepath.ToSlash(r)
			if !t.job.Exclude.Excluded(r) {
				set[r] = true
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("build output %q: %w", out, err)
		}
	}
	list := make([]string, 0, len(set))
	for p := range set {
		if _, err := remoteJoin(t.job.RemoteRoot, p); err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	sort.Strings(list)
	return list, nil
}

func (t *transfer) cancelled(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.job.Cancelled != nil && t.job.Cancelled() {
		return ErrCancelled
	}
	return nil
}

func (t *transfer) uploadAll(ctx context.Context, files []string) error {
	workers := t.job.Workers
	if workers <= 0 {
		workers = DefaultWorkers
	}
	jobs := make(chan string)
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
		stop     = make(chan struct{})
	)
	fail := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			close(stop)
		})
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				if err := t.upload(p); err != nil {
					fail(fmt.Errorf("upload %s: %w", p, err))
					return
				}
				t.done(store.FileChange{Action: store.ActionUpload, Path: p}, &t.res.Uploaded)
			}
		}()
	}
dispatch:
	for _, p := range files {
		if err := t.cancelled(ctx); err != nil {
			fail(err)
			break
		}
		select {
		case jobs <- p:
		case <-stop:
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()
	return firstErr
}

func (t *transfer) deleteAll(ctx context.Context) error {
	for _, p := range t.job.Deletes {
		if err := t.cancelled(ctx); err != nil {
			return err
		}
		full, _ := remoteJoin(t.job.RemoteRoot, p)
		err := t.sc.Remove(full)
		switch {
		case err == nil:
			t.done(store.FileChange{Action: store.ActionDelete, Path: p}, &t.res.Deleted)
		case isNotExist(err):
			t.logf("delete %s: already gone\n", p)
		default:
			return fmt.Errorf("delete %s: %w", p, err)
		}
	}
	return nil
}

func (t *transfer) done(fc store.FileChange, counter *int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	*counter++
	_, _ = fmt.Fprintf(t.job.Log, "%s %s\n", fc.Action, fc.Path)
	if t.job.OnFile != nil {
		t.job.OnFile(fc)
	}
}

func (t *transfer) logf(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _ = fmt.Fprintf(t.job.Log, format, args...)
}

// upload ships one file: temp name in the target directory, then rename
// over the target. Symlinks are recreated as symlinks.
func (t *transfer) upload(rel string) error {
	local := filepath.Join(t.job.LocalRoot, filepath.FromSlash(rel))
	remote, _ := remoteJoin(t.job.RemoteRoot, rel)
	if err := t.ensureDir(path.Dir(remote)); err != nil {
		return err
	}
	info, err := os.Lstat(local)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(local)
		if err != nil {
			return err
		}
		if err := t.sc.Remove(remote); err != nil && !isNotExist(err) {
			return err
		}
		return t.sc.Symlink(target, remote)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}

	src, err := os.Open(local)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	tmp := path.Join(path.Dir(remote), ".ferry-"+randHex()+".tmp")
	dst, err := t.sc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_EXCL)
	if err != nil {
		return err
	}
	cleanup := func() { _ = t.sc.Remove(tmp) }
	if _, err := dst.ReadFrom(src); err != nil {
		_ = dst.Close()
		cleanup()
		return err
	}
	if err := dst.Close(); err != nil {
		cleanup()
		return err
	}
	mode := os.FileMode(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	if err := t.sc.Chmod(tmp, mode); err != nil {
		cleanup()
		return err
	}
	if err := t.rename(tmp, remote); err != nil {
		cleanup()
		return err
	}
	return nil
}

// rename moves tmp over target atomically (posix-rename@openssh.com). On a
// server without that extension it falls back to remove + rename, which
// leaves a brief window where the target is missing.
func (t *transfer) rename(tmp, target string) error {
	err := t.sc.PosixRename(tmp, target)
	if err == nil {
		return nil
	}
	var se *sftp.StatusError
	if !errors.As(err, &se) || se.FxCode() != sftp.ErrSSHFxOpUnsupported {
		return err
	}
	if err := t.sc.Remove(target); err != nil && !isNotExist(err) {
		return err
	}
	return t.sc.Rename(tmp, target)
}

func (t *transfer) ensureDir(dir string) error {
	t.mkdir.Lock()
	defer t.mkdir.Unlock()
	if t.dirs[dir] {
		return nil
	}
	if err := t.sc.MkdirAll(dir); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	t.dirs[dir] = true
	return nil
}

// cleanRel validates a relative "/"-separated path that must stay inside
// its root.
func cleanRel(p string) (string, error) {
	if p == "" || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path %q must be relative", p)
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q escapes the deploy root", p)
	}
	return c, nil
}

func remoteJoin(root, rel string) (string, error) {
	c, err := cleanRel(rel)
	if err != nil {
		return "", err
	}
	if root == "" {
		return c, nil
	}
	return path.Join(root, c), nil
}

func isNotExist(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	var se *sftp.StatusError
	return errors.As(err, &se) && se.FxCode() == sftp.ErrSSHFxNoSuchFile
}

func randHex() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
