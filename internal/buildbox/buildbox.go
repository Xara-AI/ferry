// Package buildbox runs a deployment's build commands inside a throwaway
// container, so a build sees only its own checkout: not ferry's data dir,
// database, keys, other projects, or ferry's environment.
//
// The container runtime (podman, ideally rootless, or docker) is driven
// through its CLI, the way ferry drives git. One container per deployment:
// started at the beginning of the build step with the checkout
// bind-mounted at /build and a private /tmp, every build command runs in
// it with "exec", and it is force-removed at the end of the step, success
// or failure, which kills anything still running inside.
package buildbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Mount point of the checkout inside the container, and its working
// directory.
const Workdir = "/build"

// Label marks every container ferry starts, so leftovers of a crashed
// process can be found and removed.
const Label = "ferry.build"

// keepAlive is the container's main process: it idles until the
// container is removed. Plain sh, so any image with a shell works.
const keepAlive = `trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done`

// StartTimeout bounds starting a container, image pull included.
const StartTimeout = 10 * time.Minute

// Config is the runtime and the limits every build container gets.
type Config struct {
	Runtime      string  // podman | docker
	DefaultImage string  // image for projects without their own
	CPUs         float64 // --cpus
	Memory       string  // --memory (and --memory-swap: no swap beyond it)
	Logger       *slog.Logger
}

// Box starts build containers. Its startup check runs once, in the
// background; until it passes, builds wait for it, and if it fails every
// build fails with its error.
type Box struct {
	cfg Config
	uid int
	gid int

	once  sync.Once
	ready chan struct{}
	err   error // set before ready is closed
}

// New returns a Box. Call Check (or StartCheck) before builds.
func New(cfg Config) *Box {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Box{cfg: cfg, uid: os.Getuid(), gid: os.Getgid(), ready: make(chan struct{})}
}

// Runtime returns the configured runtime name.
func (b *Box) Runtime() string { return b.cfg.Runtime }

// DefaultImage returns the image used for projects without their own.
func (b *Box) DefaultImage() string { return b.cfg.DefaultImage }

// StartCheck runs Check in the background.
func (b *Box) StartCheck() { go func() { _ = b.Check(context.Background()) }() }

// Check verifies, once, that the runtime is installed and can start a
// container from the default image with the configured limits, and
// removes containers left behind by a previous process. Later calls
// return the first result.
func (b *Box) Check(ctx context.Context) error {
	b.once.Do(func() {
		b.err = b.check(ctx)
		if b.err != nil {
			b.cfg.Logger.Error("build isolation unavailable: deployments of projects with build commands will fail "+
				"at the build step until this is fixed and ferry is restarted",
				"runtime", b.cfg.Runtime, "err", b.err.Error())
		} else {
			b.cfg.Logger.Info("build isolation ready", "runtime", b.cfg.Runtime, "image", b.cfg.DefaultImage)
		}
		close(b.ready)
	})
	return b.err
}

// Status reports the check's outcome: done is false while it runs.
func (b *Box) Status() (done bool, err error) {
	select {
	case <-b.ready:
		return true, b.err
	default:
		return false, nil
	}
}

// Ready waits for the check and returns its error.
func (b *Box) Ready(ctx context.Context) error {
	select {
	case <-b.ready:
		return b.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Box) check(ctx context.Context) error {
	if _, err := exec.LookPath(b.cfg.Runtime); err != nil {
		return fmt.Errorf("%s is not installed (or not on PATH): %w", b.cfg.Runtime, err)
	}
	if out, err := b.cli(ctx, time.Minute, nil, "version"); err != nil {
		return fmt.Errorf("%s version failed: %w: %s", b.cfg.Runtime, err, tail(out))
	}
	b.removeLeftovers(ctx)
	args := append([]string{"run", "--rm", "--network", "none"}, b.limitArgs()...)
	args = append(args, "--entrypoint", "sh", b.cfg.DefaultImage, "-c", "true")
	if out, err := b.cli(ctx, StartTimeout, nil, args...); err != nil {
		return fmt.Errorf("%s cannot start a container from %s with the configured limits: %w: %s",
			b.cfg.Runtime, b.cfg.DefaultImage, err, tail(out))
	}
	return nil
}

// removeLeftovers force-removes build containers of a previous process.
func (b *Box) removeLeftovers(ctx context.Context) {
	out, err := b.cli(ctx, time.Minute, nil, "ps", "-a", "-q", "--filter", "label="+Label)
	if err != nil {
		return
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return
	}
	_, _ = b.cli(ctx, time.Minute, nil, append([]string{"rm", "-f"}, ids...)...)
	b.cfg.Logger.Info("removed leftover build containers", "count", len(ids))
}

// Spec describes one deployment's build container.
type Spec struct {
	DeploymentID int64
	Image        string   // "" = the default image
	Workspace    string   // host path of the checkout, mounted at /build
	Env          []string // KEY=VALUE, the only variables passed in
}

// limitArgs are the resource limits and hardening every container gets.
func (b *Box) limitArgs() []string {
	cpus := strconv.FormatFloat(b.cfg.CPUs, 'f', -1, 64)
	return []string{
		"--cpus", cpus,
		"--memory", b.cfg.Memory, "--memory-swap", b.cfg.Memory,
		"--pids-limit", "4096",
		"--security-opt", "no-new-privileges",
	}
}

// RunArgs is the full "run" command line for spec, under name.
func (b *Box) RunArgs(spec Spec, name string) []string {
	image := spec.Image
	if image == "" {
		image = b.cfg.DefaultImage
	}
	args := []string{"run", "-d", "--name", name,
		"--label", Label + "=1", "--label", "ferry.deployment=" + strconv.FormatInt(spec.DeploymentID, 10)}
	args = append(args, b.limitArgs()...)
	args = append(args,
		"--tmpfs", "/tmp:rw,exec,mode=1777",
		"--volume", spec.Workspace+":"+Workdir+":rw",
		"--workdir", Workdir,
	)
	if b.cfg.Runtime == "docker" {
		// The docker daemon runs as root: run as ferry's user so the files
		// the build writes stay ferry's to upload and clean up. Rootless
		// podman maps container root to ferry's user by itself.
		args = append(args, "--user", strconv.Itoa(b.uid)+":"+strconv.Itoa(b.gid), "--env", "HOME=/tmp")
	}
	for _, e := range spec.Env {
		args = append(args, "--env", e)
	}
	return append(args, "--entrypoint", "sh", image, "-c", keepAlive)
}

// ExecArgs is the "exec" command line running command in container name.
func ExecArgs(name, command string) []string {
	return []string{"exec", "--workdir", Workdir, name, "sh", "-c", command}
}

// Session is one running build container.
type Session struct {
	b    *Box
	name string
}

// Start waits for the startup check, then starts the build container for
// spec. Pull progress and runtime errors go to log.
func (b *Box) Start(ctx context.Context, spec Spec, log io.Writer) (*Session, error) {
	if err := b.Ready(ctx); err != nil {
		return nil, fmt.Errorf("build isolation unavailable: %w", err)
	}
	name := "ferry-build-" + strconv.FormatInt(spec.DeploymentID, 10) + "-" + randomSuffix()
	s := &Session{b: b, name: name}
	if _, err := b.cli(ctx, StartTimeout, log, b.RunArgs(spec, name)...); err != nil {
		s.Close() // a half-created container must not linger
		return nil, fmt.Errorf("start build container: %w", err)
	}
	return s, nil
}

// Name returns the container's name.
func (s *Session) Name() string { return s.name }

// Run runs command in the container with sh -c, streaming its output to
// log, and returns its exit status. On timeout or cancellation the exec
// client is killed and an error returned; the caller then Closes the
// session, which kills what the command left running.
func (s *Session) Run(ctx context.Context, command string, timeout time.Duration, log io.Writer) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.b.cfg.Runtime, ExecArgs(s.name, command)...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return -1, fmt.Errorf("timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() >= 0 {
			return ee.ExitCode(), nil
		}
		return -1, err
	}
	return 0, nil
}

// Close force-removes the container and everything running in it. It
// does not depend on the caller's context, so it also runs after a
// cancel or a timeout.
func (s *Session) Close() {
	_, _ = s.b.cli(context.Background(), time.Minute, nil, "rm", "-f", s.name)
}

// cli runs the runtime with args. With log set, its output streams there;
// otherwise it is returned.
func (b *Box) cli(ctx context.Context, timeout time.Duration, log io.Writer, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, b.cfg.Runtime, args...)
	cmd.WaitDelay = 5 * time.Second
	var buf bytes.Buffer
	if log != nil {
		cmd.Stdout, cmd.Stderr = io.Discard, log // stdout of run -d is the container id
	} else {
		cmd.Stdout, cmd.Stderr = &buf, &buf
	}
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return buf.Bytes(), fmt.Errorf("timed out after %s", timeout)
	}
	return buf.Bytes(), err
}

func randomSuffix() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// tail keeps the end of a command's output for an error message.
func tail(out []byte) string {
	s := strings.TrimSpace(string(out))
	if len(s) > 600 {
		s = "..." + s[len(s)-600:]
	}
	return s
}
