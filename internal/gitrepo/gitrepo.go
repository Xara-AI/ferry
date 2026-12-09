// Package gitrepo is ferry's git side. ferry shells out to the git binary
// (no go-git): one bare mirror per project under <data_dir>/repos, fetched
// with the project's deploy key, plus per-deploy worktrees, diffs and tree
// listings against that mirror.
//
// The deploy key reaches git through GIT_SSH_COMMAND pointing at a 0600
// temp file that exists only for the duration of one git command.
package gitrepo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// knownHostsSeed pins the published SSH host key of github.com, the git
// host ferry is built around. Other git hosts are pinned on first contact
// (StrictHostKeyChecking=accept-new) and refused if their key changes
// later. Source: https://api.github.com/meta ("ssh_keys").
const knownHostsSeed = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"

// Repos manages the bare mirrors of every project under one data dir.
type Repos struct {
	dataDir string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// New returns a manager for mirrors under <dataDir>/repos. Temp key files
// go to <dataDir>/work/keys.
func New(dataDir string) *Repos {
	return &Repos{dataDir: dataDir, locks: map[string]*sync.Mutex{}}
}

// Mirror returns the handle for one project's mirror. url and deployKey
// may change between calls; Fetch picks up the current ones.
func (r *Repos) Mirror(project, url string, deployKey []byte) *Mirror {
	r.mu.Lock()
	l, ok := r.locks[project]
	if !ok {
		l = &sync.Mutex{}
		r.locks[project] = l
	}
	r.mu.Unlock()
	return &Mirror{
		Dir: filepath.Join(r.dataDir, "repos", project+".git"),
		URL: url, key: deployKey, repos: r, lock: l,
	}
}

// Remove deletes a project's mirror (it is re-creatable).
func (r *Repos) Remove(project string) error {
	return os.RemoveAll(filepath.Join(r.dataDir, "repos", project+".git"))
}

func (r *Repos) knownHosts() (string, error) {
	path := filepath.Join(r.dataDir, "known_hosts")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(r.dataDir, 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, []byte(knownHostsSeed), 0o600); err != nil {
			return "", err
		}
	}
	return path, nil
}

// Mirror is one project's bare mirror.
type Mirror struct {
	Dir string
	URL string

	key   []byte
	repos *Repos
	lock  *sync.Mutex // serializes operations that write the mirror
}

// Lock serializes fetch and worktree changes on this mirror across
// concurrent deploys of the same project. Callers hold it around Fetch and
// Checkout.
func (m *Mirror) Lock() { m.lock.Lock() }

// Unlock releases Lock.
func (m *Mirror) Unlock() { m.lock.Unlock() }

// Fetch creates the mirror on first use (git clone --mirror) and updates
// it otherwise (git fetch --prune). Not safe to call concurrently on one
// project: hold Lock.
func (m *Mirror) Fetch(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(m.Dir, "HEAD")); err == nil {
		if _, err := m.git(ctx, "", "remote", "set-url", "origin", m.URL); err != nil {
			return err
		}
		_, err := m.gitRemote(ctx, "fetch", "--prune", "--tags", "--force", "origin")
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.Dir), 0o700); err != nil {
		return err
	}
	_ = os.RemoveAll(m.Dir) // half-created by an interrupted clone
	tmp := m.Dir + ".tmp"
	_ = os.RemoveAll(tmp)
	if _, err := m.runRemote(ctx, "", "clone", "--mirror", "--quiet", m.URL, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	return os.Rename(tmp, m.Dir)
}

// LsRemote checks that ferry can read the repository with its deploy key,
// without touching the mirror.
func (m *Mirror) LsRemote(ctx context.Context) error {
	_, err := m.runRemote(ctx, "", "ls-remote", "--quiet", "--heads", m.URL)
	return err
}

// Resolve turns a revision (sha, short sha, branch, tag) into a full commit
// sha present in the mirror.
func (m *Mirror) Resolve(ctx context.Context, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("invalid revision %q", rev)
	}
	out, err := m.git(ctx, "", "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("revision %q not found in the repository", rev)
	}
	return strings.TrimSpace(string(out)), nil
}

// Checkout creates a clean worktree of commit sha at dir (which must not
// exist yet). Hold Lock: it writes worktree metadata into the mirror.
func (m *Mirror) Checkout(ctx context.Context, sha, dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	_, err := m.git(ctx, "", "worktree", "add", "--force", "--detach", dir, sha)
	return err
}

// RemoveWorktree deletes a worktree created by Checkout and its metadata.
// Hold Lock.
func (m *Mirror) RemoveWorktree(ctx context.Context, dir string) error {
	_, err := m.git(ctx, "", "worktree", "remove", "--force", dir)
	if rmErr := os.RemoveAll(dir); err == nil {
		err = rmErr
	}
	_, _ = m.git(ctx, "", "worktree", "prune")
	return err
}

// Branch is one branch head.
type Branch struct {
	Name   string
	Commit string
}

// Branches lists the mirror's branches.
func (m *Mirror) Branches(ctx context.Context) ([]Branch, error) {
	out, err := m.git(ctx, "", "for-each-ref", "--format=%(refname:lstrip=2)%00%(objectname)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	var bs []Branch
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, sha, ok := strings.Cut(line, "\x00")
		if ok {
			bs = append(bs, Branch{Name: name, Commit: sha})
		}
	}
	return bs, nil
}

// Commit is one log entry.
type Commit struct {
	SHA     string
	Author  string
	Date    string // ISO 8601, committer date
	Subject string
}

// Log returns up to limit commits reachable from rev, newest first.
func (m *Mirror) Log(ctx context.Context, rev string, limit int) ([]Commit, error) {
	sha, err := m.Resolve(ctx, rev)
	if err != nil {
		return nil, err
	}
	out, err := m.git(ctx, "", "log", "-z", fmt.Sprintf("--max-count=%d", limit),
		"--format=%H%x00%an%x00%cI%x00%s", sha)
	if err != nil {
		return nil, err
	}
	var cs []Commit
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for i := 0; i+3 < len(fields); i += 4 {
		cs = append(cs, Commit{SHA: strings.TrimSpace(fields[i]), Author: fields[i+1], Date: fields[i+2], Subject: fields[i+3]})
	}
	return cs, nil
}

// git runs a local git command against the mirror.
func (m *Mirror) git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return run(ctx, dir, nil, append([]string{"--git-dir", m.Dir}, args...)...)
}

// gitRemote is git with the deploy key wired in.
func (m *Mirror) gitRemote(ctx context.Context, args ...string) ([]byte, error) {
	return m.runRemote(ctx, "", append([]string{"--git-dir", m.Dir}, args...)...)
}

func (m *Mirror) runRemote(ctx context.Context, dir string, args ...string) ([]byte, error) {
	env, cleanup, err := m.sshEnv()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return run(ctx, dir, env, args...)
}

// sshEnv writes the deploy key to a 0600 temp file and returns the env
// pointing git's ssh at it, and a cleanup that deletes the file.
func (m *Mirror) sshEnv() ([]string, func(), error) {
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if len(m.key) == 0 {
		return env, func() {}, nil
	}
	kh, err := m.repos.knownHosts()
	if err != nil {
		return nil, nil, err
	}
	dir := filepath.Join(m.repos.dataDir, "work", "keys")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	keyPath := filepath.Join(dir, "deploy-"+hex.EncodeToString(rnd[:]))
	if err := os.WriteFile(keyPath, m.key, 0o600); err != nil {
		return nil, nil, fmt.Errorf("write temp deploy key: %w", err)
	}
	cleanup := func() { _ = os.Remove(keyPath) }
	sshCmd := strings.Join([]string{
		"ssh", "-i", shq(keyPath),
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		"-o", "BatchMode=yes",
		"-o", "UserKnownHostsFile=" + shq(kh),
		"-o", "StrictHostKeyChecking=accept-new",
		"-F", "/dev/null",
	}, " ")
	return append(env, "GIT_SSH_COMMAND="+sshCmd), cleanup, nil
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// run executes git, returning stdout. Failures carry git's stderr with any
// URL credentials masked.
func run(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git %s: %s", gitVerb(args), sanitize(msg))
	}
	return stdout.Bytes(), nil
}

func gitVerb(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--git-dir" || args[i] == "-c" {
			i++
			continue
		}
		return args[i]
	}
	return ""
}

var urlCreds = regexp.MustCompile(`(://)[^/@\s]+@`)

// sanitize masks credentials embedded in URLs (https://user:token@host).
func sanitize(s string) string { return urlCreds.ReplaceAllString(s, "${1}****@") }
