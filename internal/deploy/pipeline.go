package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xara-AI/ferry/internal/buildbox"
	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/hostkey"
	"github.com/Xara-AI/ferry/internal/redact"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/store"
	"github.com/Xara-AI/ferry/internal/transfer"
)

// errCancelled marks a step that stopped because cancel was requested.
var errCancelled = errors.New("cancelled")

// errSkipped marks an optional step with nothing to do.
var errSkipped = errors.New("skipped")

// pipeline is one deployment's run.
type pipeline struct {
	m   *Manager
	job *job

	d       *store.Deployment
	project *store.Project
	server  *store.Server
	secrets []string

	logFile *os.File
	log     *redact.Writer

	mirror    *gitrepo.Mirror
	endSHA    string
	workspace string // worktree root

	built map[string]store.ManifestFile // build outputs as scanned by transfer; nil if none declared
}

func (p *pipeline) cancelled() bool { return p.job.cancel.Load() }

// execute runs every step and records the outcome. It never returns an
// error: everything ends up on the deployment record and in its log.
func (p *pipeline) execute(ctx context.Context) {
	st := p.m.st
	d, err := st.GetDeployment(ctx, p.job.id)
	if err != nil {
		p.m.opts.Logger.Error("deploy: load deployment", "deployment", p.job.id, "err", err)
		return
	}
	p.d = d
	if c, _ := st.CancelRequested(ctx, d.ID); c {
		p.job.cancel.Store(true)
	}

	if p.logFile, err = openLog(p.m.opts.DataDir, d.ID); err != nil {
		p.m.opts.Logger.Error("deploy: open log", "deployment", d.ID, "err", err)
		return
	}
	defer func() { _ = p.logFile.Close() }()
	if p.secrets, err = st.SecretValues(ctx); err != nil {
		p.m.opts.Logger.Error("deploy: load secrets", "deployment", d.ID, "err", err)
		return
	}
	p.log = redact.NewWriter(p.logFile, p.secrets)
	defer func() { _ = p.log.Flush() }()

	// Settings may have changed while queued: load them fresh.
	failure := p.load(ctx)
	if failure == nil && p.project.Paused {
		p.failPaused(ctx)
		return
	}

	now := time.Now()
	d.Status, d.StartedAt = store.StatusRunning, now
	p.finishStep(ctx, StepQueue, nil, fmt.Sprintf("waited %s", now.Sub(d.QueuedAt).Round(time.Millisecond)))
	if failure == nil {
		d.StartRevision = p.server.CurrentRevision
	}
	if err := st.UpdateDeployment(ctx, d); err != nil {
		p.m.opts.Logger.Error("deploy: update deployment", "deployment", d.ID, "err", err)
	}
	p.m.opts.Logger.Info("deploy: started", "deployment", d.ID, "project", d.ProjectName, "server", d.ServerName,
		"revision", d.Revision)

	steps := []struct {
		name string
		fn   func(context.Context) (string, error)
	}{
		{StepNotify, p.notifyStarted},
		{StepPreflight, p.preflight},
		{StepFetch, p.fetch},
		{StepCheckout, p.checkout},
		{StepBuild, p.build},
		{StepBefore, func(ctx context.Context) (string, error) { return p.remoteCommands(ctx, p.server.BeforeCommands) }},
		{StepTransfer, p.transfer},
		{StepAfter, func(ctx context.Context) (string, error) { return p.remoteCommands(ctx, p.server.AfterCommands) }},
	}
	failedStep := ""
	if failure != nil {
		failedStep = StepNotify
	}
	for _, s := range steps {
		if failure != nil {
			p.skipStep(ctx, s.name)
			continue
		}
		if p.cancelled() {
			failure, failedStep = errCancelled, s.name
			p.logf("\n==> [%s] cancelled before %s\n", stamp(time.Now()), s.name)
			p.skipStep(ctx, s.name)
			continue
		}
		p.startStep(ctx, s.name)
		msg, err := s.fn(ctx)
		if err != nil && !errors.Is(err, errSkipped) {
			if errors.Is(err, transfer.ErrCancelled) {
				err = errCancelled
			}
			failure, failedStep = err, s.name
		}
		p.finishStep(ctx, s.name, err, msg)
	}
	p.finish(ctx, failure, failedStep)
}

// load reads the project and server as they are now.
func (p *pipeline) load(ctx context.Context) error {
	var err error
	if p.project, err = p.m.st.GetProjectByID(ctx, p.d.ProjectID); err != nil {
		return fmt.Errorf("load project: %w", err)
	}
	if p.server, err = p.m.st.GetServerByID(ctx, p.d.ServerID); err != nil {
		return fmt.Errorf("load server: %w", err)
	}
	p.mirror = p.m.repos.Mirror(p.project.Name, p.project.RepoURL, p.project.DeployKeyPrivate)
	return nil
}

// failPaused ends a deployment whose project was paused while it waited:
// it fails at the queue step and nothing else runs. Like a cancel while
// queued, it sends no notification, since deployment.started never went
// out.
func (p *pipeline) failPaused(ctx context.Context) {
	d, now := p.d, time.Now()
	for i := range d.Steps {
		s := &d.Steps[i]
		if s.Name == StepQueue {
			s.Status, s.FinishedAt, s.Message = store.StepFailed, now, ErrProjectPaused.Error()
		} else {
			s.Status = store.StepSkipped
		}
		_ = p.m.st.UpdateStep(context.WithoutCancel(ctx), d.ID, *s)
	}
	d.Status, d.FinishedAt, d.FailedStep, d.Error = store.StatusFailed, now, StepQueue, ErrProjectPaused.Error()
	if err := p.m.st.UpdateDeployment(context.WithoutCancel(ctx), d); err != nil {
		p.m.opts.Logger.Error("deploy: update deployment", "deployment", d.ID, "err", err)
	}
	p.logf("\n==> [%s] failed at queue: %s\n", stamp(now), d.Error)
	if removed, err := p.m.st.PruneDeployments(context.WithoutCancel(ctx), d.ServerID, p.m.opts.Retention); err == nil {
		RemoveLogs(p.m.opts.DataDir, removed)
	}
	p.m.opts.Logger.Info("deploy: project paused, queued deployment dropped", "deployment", d.ID,
		"project", d.ProjectName, "server", d.ServerName)
}

func (p *pipeline) notifyStarted(ctx context.Context) (string, error) {
	if p.m.opts.Notifier == nil {
		return "no notifier configured", nil
	}
	n := p.m.opts.Notifier.Notify(ctx, EventStarted, p.snapshot(), p.log)
	return fmt.Sprintf("queued %d deliveries", n), nil
}

// preflight checks everything it can without touching the server: the
// repository is readable with the deploy key, the transfer strategy is
// known, SSH works and the host key is the confirmed one. Revisions are
// checked by fetch, which is the first point they can be.
func (p *pipeline) preflight(ctx context.Context) (string, error) {
	if p.server.TransferStrategy != store.TransferIncremental {
		return "", fmt.Errorf("transfer strategy %q is not supported", p.server.TransferStrategy)
	}
	p.logf("checking repository access: %s\n", p.project.RepoURL)
	if err := p.mirror.LsRemote(ctx); err != nil {
		return "", fmt.Errorf("repository not reachable: %w", err)
	}
	p.logf("checking SSH connection: %s@%s:%d\n", p.server.User, p.server.Host, p.server.Port)
	c, err := hostkey.Connect(ctx, p.m.st, p.server)
	if err != nil {
		return "", err
	}
	_ = c.Close()
	return "repository and server reachable, host key confirmed", nil
}

func (p *pipeline) fetch(ctx context.Context) (string, error) {
	p.mirror.Lock()
	defer p.mirror.Unlock()
	p.logf("git fetch\n")
	if err := p.mirror.Fetch(ctx); err != nil {
		return "", err
	}
	sha, err := p.mirror.Resolve(ctx, p.d.Revision)
	if err != nil {
		return "", err
	}
	p.endSHA = sha
	p.d.EndRevision = sha
	if err := p.m.st.UpdateDeployment(ctx, p.d); err != nil {
		return "", err
	}
	if start := p.d.StartRevision; start != "" {
		if _, err := p.mirror.Resolve(ctx, start); err != nil {
			return "", fmt.Errorf("start revision %s (the server's current revision) is not in the repository; "+
				"if history was rewritten, set the server's current revision by hand", start)
		}
		p.logf("deploying %s..%s\n", short(start), short(sha))
		return fmt.Sprintf("%s..%s", short(start), short(sha)), nil
	}
	p.logf("deploying %s (no current revision: full upload)\n", short(sha))
	return fmt.Sprintf("full upload of %s", short(sha)), nil
}

func (p *pipeline) checkout(ctx context.Context) (string, error) {
	p.workspace = filepath.Join(workRoot(p.m.opts.DataDir), strconv.FormatInt(p.d.ID, 10))
	p.mirror.Lock()
	defer p.mirror.Unlock()
	if _, err := os.Stat(p.workspace); err == nil {
		_ = p.mirror.RemoveWorktree(ctx, p.workspace)
	}
	if err := p.mirror.Checkout(ctx, p.endSHA, p.workspace); err != nil {
		return "", err
	}
	return "worktree at " + short(p.endSHA), nil
}

func (p *pipeline) build(ctx context.Context) (string, error) {
	cmds := p.project.BuildCommands
	if len(cmds) == 0 {
		return "no build commands", errSkipped
	}
	if p.m.opts.Builder != nil {
		return p.buildIsolated(ctx, cmds)
	}
	if p.project.BuildImage != "" {
		p.logf("build_image %s ignored: builds.isolation is none, commands run on the ferry host\n", p.project.BuildImage)
	}
	for i, c := range cmds {
		if i > 0 && p.cancelled() {
			return "", errCancelled
		}
		timeout := p.timeout(c)
		p.logf("\n--- [%s] %s: %s\n", stamp(time.Now()), c.Name, c.Run)
		code, err := p.runLocal(ctx, c.Run, timeout)
		if err != nil {
			return "", fmt.Errorf("build command %q: %w", c.Name, err)
		}
		if code != 0 {
			return "", fmt.Errorf("build command %q exited with status %d", c.Name, code)
		}
	}
	return fmt.Sprintf("%d command(s) ran", len(cmds)), nil
}

// buildIsolated runs every build command in one throwaway container that
// sees only the checkout (at /build) and a private /tmp. The container is
// removed when the step ends, whatever happened, which also kills
// anything a timed-out or cancelled command left running.
func (p *pipeline) buildIsolated(ctx context.Context, cmds []store.Command) (string, error) {
	b := p.m.opts.Builder
	image := p.project.BuildImage
	if image == "" {
		image = b.DefaultImage()
	}
	p.logf("starting build container (%s, image %s)\n", b.Runtime(), image)
	sess, err := b.Start(ctx, buildbox.Spec{DeploymentID: p.d.ID, Image: image, Workspace: p.workspace,
		Env: p.buildEnv()}, p.log)
	if err != nil {
		return "", err
	}
	defer func() {
		sess.Close()
		p.logf("build container removed\n")
	}()
	for i, c := range cmds {
		if i > 0 && p.cancelled() {
			return "", errCancelled
		}
		timeout := p.timeout(c)
		p.logf("\n--- [%s] %s: %s\n", stamp(time.Now()), c.Name, c.Run)
		code, err := sess.Run(ctx, c.Run, timeout, p.log)
		if err != nil {
			return "", fmt.Errorf("build command %q: %w", c.Name, err)
		}
		if code != 0 {
			return "", fmt.Errorf("build command %q exited with status %d", c.Name, code)
		}
	}
	return fmt.Sprintf("%d command(s) ran in a %s container (%s)", len(cmds), b.Runtime(), image), nil
}

// buildEnv is what build commands learn about their deployment.
func (p *pipeline) buildEnv() []string {
	return []string{
		"FERRY_PROJECT=" + p.project.Name,
		"FERRY_SERVER=" + p.server.Name,
		"FERRY_DEPLOYMENT_ID=" + strconv.FormatInt(p.d.ID, 10),
		"FERRY_REVISION=" + p.endSHA,
		"FERRY_PREVIOUS_REVISION=" + p.d.StartRevision,
	}
}

// runLocal runs a build command with sh -c in the workspace.
func (p *pipeline) runLocal(ctx context.Context, command string, timeout time.Duration) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", command)
	cmd.Dir = p.workspace
	cmd.Env = append(os.Environ(), p.buildEnv()...)
	cmd.Stdout, cmd.Stderr = p.log, p.log
	cmd.WaitDelay = 5 * time.Second
	setProcessGroup(cmd)
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return -1, fmt.Errorf("timed out after %s", timeout)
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

func (p *pipeline) remoteCommands(ctx context.Context, cmds []store.Command) (string, error) {
	if len(cmds) == 0 {
		return "no commands", errSkipped
	}
	c, err := hostkey.Connect(ctx, p.m.st, p.server)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	for i, cmd := range cmds {
		if i > 0 && p.cancelled() {
			return "", errCancelled
		}
		p.logf("\n--- [%s] %s: %s\n", stamp(time.Now()), cmd.Name, cmd.Run)
		code, err := c.Run(ctx, cmd.Run, p.server.Locale, p.timeout(cmd), p.log)
		if err != nil {
			return "", fmt.Errorf("command %q: %w", cmd.Name, err)
		}
		if code != 0 {
			return "", fmt.Errorf("command %q exited with status %d", cmd.Name, code)
		}
	}
	return fmt.Sprintf("%d command(s) ran", len(cmds)), nil
}

func (p *pipeline) transfer(ctx context.Context) (string, error) {
	plan, err := planFor(ctx, p.mirror, p.server, p.d.StartRevision, p.endSHA)
	if err != nil {
		return "", err
	}
	ex, _ := gitrepo.NewExcluder(p.server.ExcludePatterns) // validated in planFor
	localRoot := filepath.Join(p.workspace, filepath.FromSlash(cleanSubdir(p.server.Subdirectory)))
	if info, err := os.Stat(localRoot); err != nil || !info.IsDir() {
		return "", fmt.Errorf("subdirectory %q does not exist at %s", p.server.Subdirectory, short(p.endSHA))
	}
	bp, manifest, err := p.planBuildOutputs(ctx, localRoot, ex)
	if err != nil {
		return "", err
	}
	uploads, deletes := mergePlans(plan, bp, p.built)
	p.logf("git: %d file(s) to upload, %d to delete\n", len(plan.Uploads), len(plan.Deletes))
	switch {
	case len(p.project.BuildOutputPaths) == 0:
		p.logf("build outputs: none declared\n")
	case bp.Full:
		p.logf("build outputs (%s): %d file(s) to upload in full (%s), nothing deleted\n",
			strings.Join(p.project.BuildOutputPaths, ", "), len(bp.Uploads), bp.FullReason)
	default:
		p.logf("build outputs (%s): %d file(s) to upload, %d unchanged (skipped), %d to delete\n",
			strings.Join(p.project.BuildOutputPaths, ", "), len(bp.Uploads), bp.Unchanged, len(bp.Deletes))
	}

	c, err := hostkey.Connect(ctx, p.m.st, p.server)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	sc, err := c.SFTP()
	if err != nil {
		return "", err
	}

	// From here the server changes. The manifest must never claim a file
	// this transfer may leave half done: forget it, or mark what is about
	// to change as unknown.
	if manifest == nil {
		err = p.m.st.DeleteBuildManifest(ctx, p.server.ID)
	} else {
		err = p.m.st.PutBuildManifest(ctx, p.server.ID, pendingManifest(manifest, touchedPaths(manifest, p.built, uploads, deletes)))
	}
	if err != nil {
		return "", fmt.Errorf("update build manifest: %w", err)
	}

	var (
		mu    sync.Mutex
		files []store.FileChange
	)
	record := func(fc store.FileChange) {
		mu.Lock()
		files = append(files, fc)
		mu.Unlock()
	}
	remaining, archived := uploads, 0
	var terr error
	if use, why := p.archiveWanted(len(uploads)); !use {
		p.logf("transfer mode: files (%s)\n", why)
	} else if ok, reason := p.archiveCapable(ctx, c); !ok {
		p.logf("transfer mode: files (fallback: %s)\n", reason)
	} else if regular, other := transfer.SplitArchivable(localRoot, uploads); len(regular) == 0 {
		p.logf("transfer mode: files (nothing an archive can carry)\n")
	} else {
		p.logf("transfer mode: archive (%s), %d file(s) in it, %d one by one\n", why, len(regular), len(other))
		_, aerr := transfer.ShipArchive(ctx, sc, transfer.ArchiveJob{
			LocalRoot: localRoot, RemoteRoot: p.server.RemotePath, Files: regular,
			TempDir: workRoot(p.m.opts.DataDir), Run: p.remoteRunner(c), Log: p.log,
			Cancelled: p.cancelled, OnFile: record,
		})
		var ae *transfer.ArchiveError
		switch {
		case aerr == nil:
			remaining, archived = other, len(regular)
		case errors.As(aerr, &ae):
			p.logf("archive transfer failed, falling back to one SFTP upload per file: %v\n", aerr)
		default:
			terr = aerr
		}
	}
	var res transfer.Result
	if terr == nil {
		res, terr = transfer.Run(ctx, sc, transfer.Job{
			LocalRoot: localRoot, RemoteRoot: p.server.RemotePath,
			Uploads: remaining, Deletes: deletes,
			Workers: p.m.opts.TransferWorkers, Log: p.log, Cancelled: p.cancelled,
			OnFile: record,
		})
	}
	res.Uploaded += archived
	// Record what was shipped even when the transfer failed halfway.
	if err := p.m.st.AddFiles(ctx, p.d.ID, files); err != nil && terr == nil {
		terr = err
	}
	msg := fmt.Sprintf("%d uploaded, %d deleted", res.Uploaded, res.Deleted)
	if len(p.project.BuildOutputPaths) > 0 {
		msg += fmt.Sprintf(" (build outputs: %d to upload, %d unchanged, %d to delete)",
			len(bp.Uploads), bp.Unchanged, len(bp.Deletes))
	}
	if terr != nil {
		p.logf("transfer stopped: %s\n", msg)
	}
	return msg, terr
}

// archiveWanted applies the server's transfer_mode and the threshold.
func (p *pipeline) archiveWanted(n int) (bool, string) {
	threshold := p.m.opts.ArchiveThreshold
	switch {
	case n == 0:
		return false, "nothing to upload"
	case p.server.TransferMode == store.TransferModeFiles:
		return false, "transfer_mode files"
	case p.server.TransferMode == store.TransferModeArchive:
		return true, "forced by transfer_mode archive"
	case threshold <= 0:
		return false, "archives disabled: transfer.archive_threshold is 0"
	case n < threshold:
		return false, fmt.Sprintf("%d upload(s), below the archive threshold of %d", n, threshold)
	}
	return true, fmt.Sprintf("%d uploads, threshold %d", n, threshold)
}

// archiveProbeTTL is how long a failed probe is believed; a working one
// is believed until the server's user, host or port changes.
const archiveProbeTTL = 24 * time.Hour

// archiveCapable reports whether the server can extract archives, from
// the cached probe or a fresh one.
func (p *pipeline) archiveCapable(ctx context.Context, c *remote.Client) (bool, string) {
	target := fmt.Sprintf("%s@%s:%d", p.server.User, p.server.Host, p.server.Port)
	cached := p.server.ArchiveProbe
	if cached.Target == target && (cached.OK || time.Since(cached.CheckedAt) < archiveProbeTTL) {
		if cached.OK {
			return true, ""
		}
		return false, "archive probe failed " + cached.CheckedAt.Format(time.RFC3339) + ": " + cached.Detail
	}
	var out strings.Builder
	code, err := c.Run(ctx, transfer.ProbeCommand, p.server.Locale, 30*time.Second, &out)
	probe := store.ArchiveProbe{Target: target, OK: err == nil && code == 0, CheckedAt: time.Now()}
	switch {
	case err != nil:
		probe.Detail = err.Error()
	case code != 0:
		probe.Detail = fmt.Sprintf("exit status %d: %s", code, lastLine(redact.String(out.String(), p.secrets)))
	}
	if ctx.Err() != nil {
		return false, "probe interrupted"
	}
	if err := p.m.st.SetArchiveProbe(ctx, p.server.ID, probe); err != nil {
		p.logf("archive probe: not cached: %v\n", err)
	}
	p.server.ArchiveProbe = probe
	if !probe.OK {
		return false, "archive probe failed: " + probe.Detail
	}
	p.logf("archive probe: tar and gzip available\n")
	return true, ""
}

// remoteRunner runs archive commands like before/after commands: the
// server's locale and the default command timeout.
func (p *pipeline) remoteRunner(c *remote.Client) transfer.Runner {
	return func(ctx context.Context, command string, out io.Writer) (int, error) {
		return c.Run(ctx, command, p.server.Locale, p.m.opts.CommandTimeout, out)
	}
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// planBuildOutputs scans what the build produced and compares it with the
// server's manifest. It returns the manifest it used (nil: full upload).
func (p *pipeline) planBuildOutputs(ctx context.Context, localRoot string, ex *gitrepo.Excluder) (buildPlan, *store.BuildManifest, error) {
	outputs := p.project.BuildOutputPaths
	if len(outputs) == 0 {
		return buildPlan{}, nil, nil
	}
	built, err := scanBuildOutputs(localRoot, outputs, ex)
	if err != nil {
		return buildPlan{}, nil, err
	}
	p.built = built
	manifest, reason, err := usableManifest(ctx, p.m.st, p.project, p.server.ID, p.d.StartRevision, p.d.FullBuildUpload)
	if err != nil {
		return buildPlan{}, nil, err
	}
	tracked := func(string) bool { return false }
	if manifest != nil {
		files, err := p.mirror.ListTree(ctx, p.endSHA, p.server.Subdirectory)
		if err != nil {
			return buildPlan{}, nil, err
		}
		set := make(map[string]bool, len(files))
		for _, f := range files {
			set[f] = true
		}
		tracked = func(path string) bool { return set[path] }
	}
	return planBuild(built, manifest, reason, ex, tracked), manifest, nil
}

// usableManifest returns the server's build manifest if this deployment
// may trust it, else nil and the reason for a full upload of the outputs.
func usableManifest(ctx context.Context, st *store.Store, project *store.Project, serverID int64, start string,
	full bool) (*store.BuildManifest, string, error) {
	if full {
		return nil, "full_build_upload requested", nil
	}
	if start == "" {
		return nil, "no current revision", nil
	}
	m, err := st.GetBuildManifest(ctx, serverID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "no build manifest for this server yet", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read build manifest: %w", err)
	}
	if !sameOutputs(m.OutputPaths, project.BuildOutputPaths) {
		return nil, "build output paths changed", nil
	}
	return m, "", nil
}

// mergePlans combines git's plan with the build outputs': uploads are the
// union; a path the build produced is never deleted because git dropped
// it (the built file is what the server should have).
func mergePlans(plan gitrepo.Plan, bp buildPlan, built map[string]store.ManifestFile) (uploads, deletes []string) {
	seen := map[string]bool{}
	for _, l := range [][]string{plan.Uploads, bp.Uploads} {
		for _, f := range l {
			if !seen[f] {
				seen[f] = true
				uploads = append(uploads, f)
			}
		}
	}
	sort.Strings(uploads)
	for _, f := range plan.Deletes {
		if _, ok := built[f]; !ok {
			deletes = append(deletes, f)
		}
	}
	deletes = append(deletes, bp.Deletes...)
	return uploads, deletes
}

// touchedPaths lists the paths a transfer changes that the manifest must
// stop vouching for: every upload or delete that is a build output (built
// now, or listed in the manifest). Plain git files stay out of it.
func touchedPaths(m *store.BuildManifest, built map[string]store.ManifestFile, uploads, deletes []string) []string {
	listed := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		listed[f.Path] = true
	}
	var out []string
	for _, l := range [][]string{uploads, deletes} {
		for _, f := range l {
			if _, ok := built[f]; ok || listed[f] {
				out = append(out, f)
			}
		}
	}
	return out
}

// finish records the outcome: on success the server's current revision
// advances to the deployed commit; the workspace is always removed;
// notifications go out; old deployments beyond retention are pruned.
func (p *pipeline) finish(ctx context.Context, failure error, failedStep string) {
	st := p.m.st
	p.startStep(ctx, StepFinish)
	d := p.d
	if p.workspace != "" && p.mirror != nil {
		p.mirror.Lock()
		if err := p.mirror.RemoveWorktree(context.WithoutCancel(ctx), p.workspace); err != nil {
			p.logf("workspace cleanup: %v\n", err)
		}
		p.mirror.Unlock()
	}

	event := EventSucceeded
	if failure == nil {
		if err := st.SetCurrentRevision(ctx, d.ServerID, p.endSHA); err != nil {
			failure, failedStep = fmt.Errorf("record current revision: %w", err), StepFinish
		}
	}
	if failure == nil {
		p.writeManifest(context.WithoutCancel(ctx))
	}
	d.FinishedAt = time.Now()
	if failure == nil {
		d.Status = store.StatusSucceeded
		p.logf("\n==> [%s] succeeded: server %s is now at %s\n", stamp(d.FinishedAt), d.ServerName, short(p.endSHA))
	} else {
		event = EventFailed
		d.Status, d.FailedStep = store.StatusFailed, failedStep
		d.Error = redact.String(failure.Error(), p.secrets)
		if errors.Is(failure, errCancelled) {
			d.Cancelled, d.Error = true, "cancelled"
		}
		p.logf("\n==> [%s] failed at %s: %s\n", stamp(d.FinishedAt), failedStep, d.Error)
	}
	if err := st.UpdateDeployment(context.WithoutCancel(ctx), d); err != nil {
		p.m.opts.Logger.Error("deploy: update deployment", "deployment", d.ID, "err", err)
	}
	if p.m.opts.Notifier != nil {
		p.m.opts.Notifier.Notify(context.WithoutCancel(ctx), event, p.snapshot(), p.log)
	}
	if removed, err := st.PruneDeployments(context.WithoutCancel(ctx), d.ServerID, p.m.opts.Retention); err == nil {
		RemoveLogs(p.m.opts.DataDir, removed)
	}
	p.finishStep(context.WithoutCancel(ctx), StepFinish, nil, d.Status)
	p.m.opts.Logger.Info("deploy: finished", "deployment", d.ID, "status", d.Status, "failed_step", d.FailedStep,
		"duration_ms", d.FinishedAt.Sub(d.StartedAt).Milliseconds())
}

// writeManifest records the build outputs this successful deployment
// shipped, so the next one uploads only what changed. Without declared
// outputs the server has no manifest. A failure here is logged, not
// fatal: the manifest left behind is the pending one, which is safe.
func (p *pipeline) writeManifest(ctx context.Context) {
	var err error
	if p.built == nil {
		err = p.m.st.DeleteBuildManifest(ctx, p.server.ID)
	} else {
		err = p.m.st.PutBuildManifest(ctx, p.server.ID, manifestOf(p.d.ID, p.project.BuildOutputPaths, p.built))
		if err == nil {
			p.logf("build manifest: %d file(s) recorded\n", len(p.built))
		}
	}
	if err != nil {
		p.logf("build manifest: %v (the next deploy uploads more than it needs to)\n", err)
	}
}

func (p *pipeline) snapshot() *store.Deployment {
	c := *p.d
	c.Steps = append([]store.Step(nil), p.d.Steps...)
	return &c
}

func (p *pipeline) timeout(c store.Command) time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return p.m.opts.CommandTimeout
}

func (p *pipeline) step(name string) *store.Step {
	for i := range p.d.Steps {
		if p.d.Steps[i].Name == name {
			return &p.d.Steps[i]
		}
	}
	return nil
}

func (p *pipeline) startStep(ctx context.Context, name string) {
	s := p.step(name)
	s.Status, s.StartedAt = store.StepRunning, time.Now()
	_ = p.m.st.UpdateStep(ctx, p.d.ID, *s)
	p.logf("\n==> [%s] %s\n", stamp(s.StartedAt), name)
}

func (p *pipeline) finishStep(ctx context.Context, name string, err error, msg string) {
	s := p.step(name)
	s.FinishedAt = time.Now()
	if s.StartedAt.IsZero() {
		s.StartedAt = s.FinishedAt
	}
	switch {
	case err == nil:
		s.Status = store.StepSucceeded
	case errors.Is(err, errSkipped):
		s.Status = store.StepSkipped
	default:
		s.Status = store.StepFailed
		msg = redact.String(err.Error(), p.secrets)
		p.logf("error: %s\n", msg)
	}
	s.Message = msg
	_ = p.log.Flush()
	_ = p.m.st.UpdateStep(context.WithoutCancel(ctx), p.d.ID, *s)
}

func (p *pipeline) skipStep(ctx context.Context, name string) {
	s := p.step(name)
	s.Status = store.StepSkipped
	_ = p.m.st.UpdateStep(context.WithoutCancel(ctx), p.d.ID, *s)
}

func (p *pipeline) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(p.log, format, args...)
}

// Plan is what a deployment of one server to one commit would change.
type Plan struct {
	StartRevision string
	EndRevision   string
	FullUpload    bool
	Uploads       []string
	Deletes       []string
	BuildOutputs  []string // the project's build output paths

	// Build outputs are only known after a build, which a preview never
	// runs: with declared outputs BuildPending is true and BuildUploads and
	// BuildDeletes stay empty. BuildFullUpload says whether the next
	// deploy will upload them in full (and why) or against the manifest.
	BuildPending    bool
	BuildUploads    []string
	BuildDeletes    []string
	BuildFullUpload bool
	BuildFullReason string
	BuildManifest   int // files in the server's manifest, 0 without one
}

// planFor computes uploads and deletes for start..end under the server's
// subdirectory and excludes. No start revision means a full upload.
func planFor(ctx context.Context, m *gitrepo.Mirror, srv *store.Server, start, end string) (gitrepo.Plan, error) {
	ex, err := gitrepo.NewExcluder(srv.ExcludePatterns)
	if err != nil {
		return gitrepo.Plan{}, err
	}
	if start == "" {
		files, err := m.ListTree(ctx, end, srv.Subdirectory)
		if err != nil {
			return gitrepo.Plan{}, err
		}
		var plan gitrepo.Plan
		for _, f := range files {
			if !ex.Excluded(f) {
				plan.Uploads = append(plan.Uploads, f)
			}
		}
		return plan, nil
	}
	changes, err := m.Diff(ctx, start, end, srv.Subdirectory)
	if err != nil {
		return gitrepo.Plan{}, err
	}
	return gitrepo.PlanFromChanges(changes, ex), nil
}

// Preview fetches the project's repository and reports what deploying
// revision to srv would change, without deploying.
func (m *Manager) Preview(ctx context.Context, project *store.Project, srv *store.Server, revision string,
	fullBuild bool) (*Plan, error) {
	if revision == "" {
		revision = srv.Branch
	}
	mirror := m.repos.Mirror(project.Name, project.RepoURL, project.DeployKeyPrivate)
	mirror.Lock()
	defer mirror.Unlock()
	if err := mirror.Fetch(ctx); err != nil {
		return nil, err
	}
	end, err := mirror.Resolve(ctx, revision)
	if err != nil {
		return nil, err
	}
	start := srv.CurrentRevision
	if start != "" {
		if _, err := mirror.Resolve(ctx, start); err != nil {
			return nil, fmt.Errorf("current revision %s is not in the repository", start)
		}
	}
	plan, err := planFor(ctx, mirror, srv, start, end)
	if err != nil {
		return nil, err
	}
	out := &Plan{StartRevision: start, EndRevision: end, FullUpload: start == "",
		Uploads: plan.Uploads, Deletes: plan.Deletes, BuildOutputs: project.BuildOutputPaths,
		BuildUploads: []string{}, BuildDeletes: []string{}}
	if len(project.BuildOutputPaths) > 0 {
		out.BuildPending = true
		manifest, reason, err := usableManifest(ctx, m.st, project, srv.ID, start, fullBuild)
		if err != nil {
			return nil, err
		}
		out.BuildFullUpload, out.BuildFullReason = manifest == nil, reason
		if manifest != nil {
			out.BuildManifest = len(manifest.Files)
		}
	}
	if out.Uploads == nil {
		out.Uploads = []string{}
	}
	if out.Deletes == nil {
		out.Deletes = []string{}
	}
	if out.BuildOutputs == nil {
		out.BuildOutputs = []string{}
	}
	return out, nil
}

// Repos exposes the mirror manager (for the API's branch and commit
// pickers).
func (m *Manager) Repos() *gitrepo.Repos { return m.repos }

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func cleanSubdir(s string) string {
	s = strings.Trim(filepath.ToSlash(filepath.Clean("/"+strings.TrimSpace(s))), "/")
	if s == "." {
		return ""
	}
	return s
}
