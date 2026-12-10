// Package deploy runs deployments: a FIFO scheduler that allows one
// deployment per server at a time under a global concurrency cap, and the
// pipeline each deployment goes through (queue, notify, preflight, fetch,
// checkout, build, before commands, transfer, after commands, finish).
package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Xara-AI/ferry/internal/buildbox"
	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/store"
)

// Step names, in pipeline order.
const (
	StepQueue     = "queue"
	StepNotify    = "notify"
	StepPreflight = "preflight"
	StepFetch     = "fetch"
	StepCheckout  = "checkout"
	StepBuild     = "build"
	StepBefore    = "before_commands"
	StepTransfer  = "transfer"
	StepAfter     = "after_commands"
	StepFinish    = "finish"
)

// Steps is the ordered list of pipeline steps every deployment records.
var Steps = []string{StepQueue, StepNotify, StepPreflight, StepFetch, StepCheckout, StepBuild,
	StepBefore, StepTransfer, StepAfter, StepFinish}

// Notification events.
const (
	EventStarted   = "deployment.started"
	EventSucceeded = "deployment.succeeded"
	EventFailed    = "deployment.failed"
)

// Triggers.
const (
	TriggerManual  = "manual"
	TriggerWebhook = "webhook"
)

// DefaultCommandTimeout applies to build and SSH commands without their
// own timeout.
const DefaultCommandTimeout = 10 * time.Minute

// Notifier queues deployment events for delivery and returns how many
// deliveries it queued. It must not wait on receivers: delivery happens in
// the background, and its problems never fail the deployment.
type Notifier interface {
	Notify(ctx context.Context, event string, d *store.Deployment, log io.Writer) int
}

// Options configure a Manager.
type Options struct {
	DataDir     string
	Concurrency int // deployments running at once; default 2
	Retention   int // finished deployments kept per server; default 200
	Logger      *slog.Logger
	Notifier    Notifier // nil = no notifications
	// Builder runs build commands in a throwaway container. nil = on the
	// ferry host with sh -c (builds.isolation: none).
	Builder *buildbox.Box
	// CommandTimeout overrides DefaultCommandTimeout (tests).
	CommandTimeout time.Duration
	// TransferWorkers overrides the parallel upload count (tests).
	TransferWorkers int
	// ArchiveThreshold is transfer.archive_threshold: servers in
	// transfer_mode auto ship this many uploads or more as one archive.
	// 0 disables that.
	ArchiveThreshold int
}

// Manager owns the deployment queue.
type Manager struct {
	opts  Options
	st    *store.Store
	repos *gitrepo.Repos

	ctx    context.Context // base context of running pipelines
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	pending []*job
	running map[int64]*job // deployment ID -> job
	busy    map[int64]int64
	closed  bool
}

type job struct {
	id       int64
	serverID int64
	cancel   atomic.Bool
}

// ErrClosed is returned by Enqueue after Close.
var ErrClosed = errors.New("ferry is shutting down")

// ErrProjectPaused is the error a queued deployment fails with when its
// project was paused before it left the queue.
var ErrProjectPaused = errors.New("project paused")

// ErrFinished is returned by Cancel for a deployment that already ended.
var ErrFinished = errors.New("deployment already finished")

// NewManager builds a manager. Call Start before enqueueing.
func NewManager(st *store.Store, repos *gitrepo.Repos, opts Options) *Manager {
	if opts.Concurrency <= 0 {
		opts.Concurrency = 2
	}
	if opts.Retention <= 0 {
		opts.Retention = 200
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.CommandTimeout <= 0 {
		opts.CommandTimeout = DefaultCommandTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		opts: opts, st: st, repos: repos, ctx: ctx, cancel: cancel,
		running: map[int64]*job{}, busy: map[int64]int64{},
	}
}

// Start recovers from a previous process: deployments that were running
// are marked failed (their state is unknown), queued ones are queued again.
func (m *Manager) Start(ctx context.Context) error {
	if err := os.MkdirAll(logDir(m.opts.DataDir), 0o700); err != nil {
		return err
	}
	_ = os.RemoveAll(workRoot(m.opts.DataDir)) // temp, wiped on start
	ids, err := m.st.UnfinishedDeployments(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		d, err := m.st.GetDeployment(ctx, id)
		if err != nil {
			return err
		}
		if d.Status == store.StatusRunning {
			m.failInterrupted(ctx, d)
			continue
		}
		m.mu.Lock()
		m.pending = append(m.pending, &job{id: d.ID, serverID: d.ServerID})
		m.mu.Unlock()
	}
	m.schedule()
	return nil
}

func (m *Manager) failInterrupted(ctx context.Context, d *store.Deployment) {
	now := time.Now()
	failed := ""
	for _, s := range d.Steps {
		switch s.Status {
		case store.StepRunning:
			s.Status, s.FinishedAt, s.Message = store.StepFailed, now, "interrupted"
			failed = s.Name
		case store.StepPending:
			s.Status = store.StepSkipped
		default:
			continue
		}
		_ = m.st.UpdateStep(ctx, d.ID, s)
	}
	d.Status, d.FinishedAt, d.FailedStep = store.StatusFailed, now, failed
	d.Error = "ferry restarted while this deployment was running; the server may hold a partial transfer, deploy again"
	_ = m.st.UpdateDeployment(ctx, d)
	AppendLog(m.opts.DataDir, d.ID, "\n==> "+d.Error+"\n")
}

// Request asks for one deployment.
type Request struct {
	Server      *store.Server
	Revision    string // "" = the server's branch
	Trigger     string
	TriggeredBy string // who it is for
	Token       string // API token that asked for it, "" for webhooks
	// FullBuildUpload ignores the server's build manifest for this one
	// deployment.
	FullBuildUpload bool
}

// Enqueue records a queued deployment and schedules it.
func (m *Manager) Enqueue(ctx context.Context, r Request) (*store.Deployment, error) {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	rev := r.Revision
	if rev == "" {
		rev = r.Server.Branch
	}
	d := &store.Deployment{
		ProjectID: r.Server.ProjectID, ServerID: r.Server.ID,
		Trigger: r.Trigger, TriggeredBy: r.TriggeredBy, Token: r.Token, Revision: rev,
		StartRevision: r.Server.CurrentRevision, FullBuildUpload: r.FullBuildUpload,
	}
	if err := m.st.CreateDeployment(ctx, d, Steps); err != nil {
		return nil, err
	}
	// The queue step runs from enqueue until a slot is free.
	d.Steps[0].Status, d.Steps[0].StartedAt = store.StepRunning, d.QueuedAt
	if err := m.st.UpdateStep(ctx, d.ID, d.Steps[0]); err != nil {
		return nil, err
	}
	AppendLog(m.opts.DataDir, d.ID, fmt.Sprintf("==> [%s] queued: %s deploy of %s (%s)\n",
		stamp(d.QueuedAt), d.Trigger, rev, triggeredBy(d)))
	if d.FullBuildUpload {
		AppendLog(m.opts.DataDir, d.ID, "full build upload requested: the build manifest is ignored\n")
	}

	m.mu.Lock()
	m.pending = append(m.pending, &job{id: d.ID, serverID: d.ServerID})
	m.mu.Unlock()
	m.schedule()
	return d, nil
}

// schedule starts every pending job whose server is free, oldest first,
// while global slots remain.
func (m *Manager) schedule() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	kept := m.pending[:0]
	for _, j := range m.pending {
		_, serverBusy := m.busy[j.serverID]
		if serverBusy || len(m.running) >= m.opts.Concurrency {
			kept = append(kept, j)
			continue
		}
		m.busy[j.serverID] = j.id
		m.running[j.id] = j
		m.wg.Add(1)
		go m.run(j)
	}
	for i := len(kept); i < len(m.pending); i++ {
		m.pending[i] = nil
	}
	m.pending = kept
}

func (m *Manager) run(j *job) {
	defer func() {
		m.mu.Lock()
		delete(m.running, j.id)
		delete(m.busy, j.serverID)
		m.mu.Unlock()
		m.wg.Done()
		m.schedule()
	}()
	defer func() {
		if r := recover(); r != nil {
			m.opts.Logger.Error("deploy: pipeline panic", "deployment", j.id, "panic", fmt.Sprint(r))
		}
	}()
	p := &pipeline{m: m, job: j}
	p.execute(m.ctx)
}

// Cancel requests cancellation. A queued deployment ends immediately; a
// running one stops at the next step boundary or between files.
func (m *Manager) Cancel(ctx context.Context, id int64) error {
	ok, err := m.st.RequestCancel(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return ErrFinished
	}
	m.mu.Lock()
	if j, running := m.running[id]; running {
		j.cancel.Store(true)
		m.mu.Unlock()
		return nil
	}
	var queued *job
	for i, j := range m.pending {
		if j.id == id {
			queued = j
			m.pending = append(m.pending[:i], m.pending[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	if queued == nil {
		// Not in memory (should not happen); the store flag is set and
		// the deployment will stop if it ever starts.
		return nil
	}
	d, err := m.st.GetDeployment(ctx, id)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, s := range d.Steps {
		if s.Name == StepQueue {
			s.Status, s.FinishedAt, s.Message = store.StepFailed, now, "cancelled while queued"
		} else {
			s.Status = store.StepSkipped
		}
		_ = m.st.UpdateStep(ctx, id, s)
	}
	d.Status, d.FinishedAt, d.FailedStep, d.Error = store.StatusFailed, now, StepQueue, "cancelled while queued"
	AppendLog(m.opts.DataDir, id, fmt.Sprintf("==> [%s] cancelled while queued\n", stamp(now)))
	return m.st.UpdateDeployment(ctx, d)
}

// ServerState reports the deployment running on a server (0 if idle) and
// the ones queued behind it.
func (m *Manager) ServerState(serverID int64) (running int64, queued []int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	running = m.busy[serverID]
	for _, j := range m.pending {
		if j.serverID == serverID {
			queued = append(queued, j.id)
		}
	}
	return running, queued
}

// Active reports whether any deployment is queued or running.
func (m *Manager) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.running) > 0 || len(m.pending) > 0
}

// Close stops scheduling, gives running deployments grace to finish, then
// cancels them (killing running commands). Queued deployments stay queued
// in the database and resume on the next Start.
func (m *Manager) Close(grace time.Duration) {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		m.cancel()
		<-done
	}
	m.cancel()
}

// Wait blocks until nothing is queued or running (tests).
func (m *Manager) Wait() {
	for m.Active() {
		time.Sleep(10 * time.Millisecond)
	}
}

func triggeredBy(d *store.Deployment) string {
	by := "unknown"
	if d.TriggeredBy != "" {
		by = "by " + d.TriggeredBy
	}
	if d.Token != "" && d.Token != d.TriggeredBy {
		by += ", token " + d.Token
	}
	return by
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
