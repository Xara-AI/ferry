// Package notify delivers deployment events to outgoing webhooks, in two
// formats: "generic" (a JSON document describing the deployment) and
// "discord" (a one-line summary in {"content": ...}).
//
// Delivery is durable and asynchronous. Emitting an event stores one
// delivery per matching notification (payload rendered once, so every
// attempt sends identical bytes) and returns at once; a background worker
// sends due deliveries and retries failures on a schedule (30s, 2m, 10m,
// 30m, 1h, then gives up). Outcomes are written to the deployment log as
// they happen; a deployment never waits on a receiver and never fails
// because of one. Webhook URLs are secrets: they never appear in log lines
// or errors produced here.
//
// Every delivery carries X-Ferry-Event, X-Ferry-Delivery (stable across
// retries) and a User-Agent of ferry/<version>; a notification with a
// secret also gets X-Ferry-Signature-256, the HMAC-SHA256 of the exact body
// in the format GitHub uses for its webhooks ("sha256=<hex>").
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
	"github.com/Xara-AI/ferry/internal/version"
)

// EventTest is sent by the test endpoint.
const EventTest = "notification.test"

// Timeout bounds one delivery attempt.
const Timeout = 10 * time.Second

// Request headers set on every delivery.
const (
	HeaderEvent     = "X-Ferry-Event"
	HeaderDelivery  = "X-Ferry-Delivery"
	HeaderSignature = "X-Ferry-Signature-256"
)

// DefaultSchedule is the wait after each failed attempt; when it runs out
// the delivery is given up (len+1 attempts in total, about 1h45m).
var DefaultSchedule = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour}

// KeepDelivered is how long delivered deliveries are kept at most; they
// also go earlier, with their deployment.
const KeepDelivered = 30 * 24 * time.Hour

const (
	workers = 4                       // deliveries sent at once
	lease   = Timeout + 5*time.Second // a picked delivery is not due again for this long
	batch   = 32
)

// Sign returns the X-Ferry-Signature-256 value for body: "sha256=" and the
// hex HMAC-SHA256 of body keyed with secret.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// NewDeliveryID returns a random identifier in UUID v4 form.
func NewDeliveryID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Dispatcher queues notification deliveries and, once started, sends them.
type Dispatcher struct {
	st       *store.Store
	client   *http.Client
	logger   *slog.Logger
	schedule []time.Duration
	idle     time.Duration // longest sleep between looks at the queue
	depLog   func(deploymentID int64, line string)

	wake   chan struct{}
	sem    chan struct{}
	wg     sync.WaitGroup // sends in flight
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// New returns a Dispatcher reading notification settings from st.
func New(st *store.Store, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		st: st, client: &http.Client{Timeout: Timeout}, logger: logger,
		schedule: DefaultSchedule, idle: time.Minute,
		depLog: func(int64, string) {},
		wake:   make(chan struct{}, 1), sem: make(chan struct{}, workers),
	}
}

// SetDeploymentLog sets where delivery outcomes are written: fn appends a
// line to a deployment's log. Call before Start.
func (n *Dispatcher) SetDeploymentLog(fn func(deploymentID int64, line string)) { n.depLog = fn }

// Notify queues event for d to every enabled notification that applies to
// the project (global ones included) and subscribes to the event, and
// returns how many deliveries it queued. It never sends anything itself.
func (n *Dispatcher) Notify(ctx context.Context, event string, d *store.Deployment, log io.Writer) int {
	list, err := n.st.NotificationsFor(ctx, d.ProjectID)
	if err != nil {
		_, _ = fmt.Fprintf(log, "notifications: could not load settings: %v\n", err)
		return 0
	}
	queued := 0
	for _, nt := range list {
		if !slices.Contains(nt.Events, event) {
			continue
		}
		body, err := Payload(nt.Format, event, d)
		if err == nil {
			err = n.st.CreateDelivery(ctx, &store.Delivery{UID: NewDeliveryID(), NotificationID: nt.ID,
				DeploymentID: d.ID, Event: event, Payload: body})
		}
		if err != nil {
			_, _ = fmt.Fprintf(log, "notification %s: could not queue %s: %v\n", label(nt), event, err)
			continue
		}
		queued++
	}
	if queued > 0 {
		_, _ = fmt.Fprintf(log, "queued %d notification deliver%s (%s)\n", queued, plural(queued, "y", "ies"), event)
		n.poke()
	}
	return queued
}

// Redeliver queues the stored payload of delivery id again, as a new
// delivery with a new delivery id, due now.
func (n *Dispatcher) Redeliver(ctx context.Context, id int64) (*store.Delivery, error) {
	old, err := n.st.GetDelivery(ctx, id)
	if err != nil {
		return nil, err
	}
	d := &store.Delivery{UID: NewDeliveryID(), NotificationID: old.NotificationID, DeploymentID: old.DeploymentID,
		Event: old.Event, Payload: old.Payload}
	if err := n.st.CreateDelivery(ctx, d); err != nil {
		return nil, err
	}
	n.depLog(d.DeploymentID, fmt.Sprintf("notification #%d: redelivery of %s queued (delivery %d, was %d)\n",
		d.NotificationID, d.Event, d.ID, old.ID))
	n.poke()
	return d, nil
}

// Test sends a sample event to one notification right away, once,
// regardless of its events and enabled flag. Nothing is stored.
func (n *Dispatcher) Test(ctx context.Context, nt *store.Notification) error {
	now := time.Now().UTC()
	sample := &store.Deployment{
		ID: 0, ProjectName: "example", ServerName: "production", Status: store.StatusSucceeded,
		Trigger: "manual", TriggeredBy: "ferry", Revision: "main",
		StartRevision: "1111111111111111111111111111111111111111", EndRevision: "2222222222222222222222222222222222222222",
		StartedAt: now.Add(-42 * time.Second), FinishedAt: now,
	}
	body, err := Payload(nt.Format, EventTest, sample)
	if err != nil {
		return err
	}
	return n.post(ctx, nt, EventTest, NewDeliveryID(), body).err
}

// Start runs the delivery worker until Close. Deliveries left pending by
// a previous process are due at once.
func (n *Dispatcher) Start() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.cancel, n.done = cancel, make(chan struct{})
	go n.loop(ctx)
}

// Close stops picking up deliveries and waits for the ones in flight
// (each bounded by Timeout). Pending ones stay queued for the next Start.
func (n *Dispatcher) Close() {
	n.mu.Lock()
	cancel, done := n.cancel, n.done
	n.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (n *Dispatcher) poke() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

func (n *Dispatcher) loop(ctx context.Context) {
	defer close(n.done)
	defer n.wg.Wait()
	var pruned time.Time
	for {
		if time.Since(pruned) >= time.Hour {
			if c, err := n.st.PruneDeliveries(ctx, time.Now().Add(-KeepDelivered)); err == nil && c > 0 {
				n.logger.Info("notify: pruned old deliveries", "count", c)
			}
			pruned = time.Now()
		}
		n.dispatchDue(ctx)
		wait := n.idle
		if next, ok, err := n.st.NextDeliveryAt(ctx); err == nil && ok {
			wait = min(wait, max(time.Until(next), 0))
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-n.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

// dispatchDue leases every due delivery (so it is not due again while in
// flight, nor right after a crash) and sends it on the worker pool.
func (n *Dispatcher) dispatchDue(ctx context.Context) {
	for ctx.Err() == nil {
		due, err := n.st.DueDeliveries(ctx, time.Now(), batch)
		if err != nil {
			if ctx.Err() == nil {
				n.logger.Error("notify: read queue", "err", err)
			}
			return
		}
		for _, d := range due {
			select {
			case n.sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			d.NextAttemptAt = time.Now().Add(lease)
			if err := n.st.UpdateDelivery(ctx, d); err != nil {
				<-n.sem
				continue
			}
			n.wg.Add(1)
			go func(d *store.Delivery) {
				defer n.wg.Done()
				defer func() { <-n.sem }()
				n.attempt(d)
				n.poke()
			}(d)
		}
		if len(due) < batch {
			return
		}
	}
}

// attempt sends one delivery once and records the outcome.
func (n *Dispatcher) attempt(d *store.Delivery) {
	ctx := context.Background()
	nt, err := n.st.GetNotification(ctx, d.NotificationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return // deleted with its notification
		}
		d.LastError = err.Error()
		_ = n.st.UpdateDelivery(ctx, d) // stays pending, due when the lease ends
		return
	}
	res := n.post(ctx, nt, d.Event, d.UID, d.Payload)
	now := time.Now()
	d.Attempts++
	d.LastStatus, d.LastError = res.status, ""
	var line string
	switch {
	case res.err == nil:
		d.Status, d.DeliveredAt, d.NextAttemptAt = store.DeliveryDelivered, now, time.Time{}
		line = fmt.Sprintf("notification %s: delivered %s\n", label(nt), d.Event)
	case !res.retry:
		d.LastError = res.err.Error()
		d.Status, d.NextAttemptAt = store.DeliveryFailed, time.Time{}
		line = fmt.Sprintf("notification %s: %s failed, not retrying: %v\n", label(nt), d.Event, res.err)
	case d.Attempts > len(n.schedule):
		d.LastError = res.err.Error()
		d.Status, d.NextAttemptAt = store.DeliveryFailed, time.Time{}
		line = fmt.Sprintf("notification %s: gave up on %s after %d attempts: %v\n", label(nt), d.Event, d.Attempts, res.err)
	default:
		d.LastError = res.err.Error()
		wait := n.schedule[d.Attempts-1]
		if res.retryAfter > 0 && res.retryAfter < wait {
			wait = res.retryAfter
		}
		d.NextAttemptAt = now.Add(wait)
		line = fmt.Sprintf("notification %s: %s attempt %d failed: %v; retrying in %s\n",
			label(nt), d.Event, d.Attempts, res.err, wait)
	}
	if err := n.st.UpdateDelivery(ctx, d); err != nil && !errors.Is(err, store.ErrNotFound) {
		n.logger.Error("notify: record delivery", "delivery", d.ID, "err", err)
	}
	if res.err != nil {
		n.logger.Warn("notification delivery failed", "notification", nt.ID, "delivery", d.ID, "event", d.Event,
			"deployment", d.DeploymentID, "attempt", d.Attempts, "final", d.Status == store.DeliveryFailed, "err", res.err.Error())
	}
	n.depLog(d.DeploymentID, line)
}

type result struct {
	status     int // HTTP status, 0 when there was no response
	retry      bool
	retryAfter time.Duration // from Retry-After on 429/503, 0 = none
	err        error
}

// post delivers once. A 2xx is success; network errors, 408, 429 and 5xx
// are worth retrying; anything else is permanent.
func (n *Dispatcher) post(ctx context.Context, nt *store.Notification, event, deliveryID string, body []byte) result {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, nt.URL, bytes.NewReader(body))
	if err != nil {
		return result{err: errors.New("invalid webhook URL")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ferry/"+version.Version)
	req.Header.Set(HeaderEvent, event)
	req.Header.Set(HeaderDelivery, deliveryID)
	if nt.Secret != "" {
		req.Header.Set(HeaderSignature, Sign(nt.Secret, body))
	}
	resp, err := n.client.Do(req)
	if err != nil {
		// *url.Error embeds the URL, which is a secret: keep only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return result{retry: true, err: fmt.Errorf("request failed: %v", err)}
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	code := resp.StatusCode
	if code >= 200 && code < 300 {
		return result{status: code}
	}
	r := result{status: code, err: fmt.Errorf("HTTP %d", code),
		retry: code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests}
	if code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable {
		r.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return r
}

// parseRetryAfter reads delay-seconds or an HTTP date; 0 when absent or
// unusable.
func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func label(nt *store.Notification) string {
	if nt.Name != "" {
		return fmt.Sprintf("%q (#%d, %s)", nt.Name, nt.ID, nt.Format)
	}
	return fmt.Sprintf("#%d (%s)", nt.ID, nt.Format)
}

// GenericDeployment is the "deployment" object of a generic payload.
type GenericDeployment struct {
	ID            int64      `json:"id"`
	Project       string     `json:"project"`
	Server        string     `json:"server"`
	Status        string     `json:"status"`
	StartRevision string     `json:"start_revision"`
	EndRevision   string     `json:"end_revision"`
	Trigger       string     `json:"trigger"`
	TriggeredBy   string     `json:"triggered_by"`
	StartedAt     *time.Time `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	DurationMS    *int64     `json:"duration_ms"`
	FailedStep    string     `json:"failed_step"`
}

// GenericPayload is the body sent to "generic" notifications.
type GenericPayload struct {
	Event      string            `json:"event"`
	Deployment GenericDeployment `json:"deployment"`
}

// Payload renders the request body for a format.
func Payload(format, event string, d *store.Deployment) ([]byte, error) {
	switch format {
	case "generic":
		g := GenericPayload{Event: event, Deployment: GenericDeployment{
			ID: d.ID, Project: d.ProjectName, Server: d.ServerName, Status: d.Status,
			StartRevision: d.StartRevision, EndRevision: d.EndRevision, Trigger: d.Trigger,
			TriggeredBy: d.TriggeredBy, StartedAt: tp(d.StartedAt), FinishedAt: tp(d.FinishedAt), FailedStep: d.FailedStep,
		}}
		if !d.StartedAt.IsZero() && !d.FinishedAt.IsZero() {
			ms := d.FinishedAt.Sub(d.StartedAt).Milliseconds()
			g.Deployment.DurationMS = &ms
		}
		return json.Marshal(g)
	case "discord":
		return json.Marshal(map[string]any{
			"content": Summary(event, d),
			// Commit messages and errors end up in the text: never ping.
			"allowed_mentions": map[string]any{"parse": []string{}},
		})
	}
	return nil, fmt.Errorf("unknown notification format %q", format)
}

// Summary is the one-line text used for chat formats.
func Summary(event string, d *store.Deployment) string {
	where := fmt.Sprintf("**%s** to **%s**", d.ProjectName, d.ServerName)
	by := d.Trigger
	if d.TriggeredBy != "" {
		by += " by " + d.TriggeredBy
	}
	rng := short(d.EndRevision)
	if rng == "" {
		rng = d.Revision
	}
	if d.StartRevision != "" && d.EndRevision != "" {
		rng = short(d.StartRevision) + ".." + short(d.EndRevision)
	}
	switch event {
	case "deployment.started":
		return fmt.Sprintf("Deploying %s: %s (%s, #%d)", where, rng, by, d.ID)
	case "deployment.succeeded":
		return fmt.Sprintf("Deployed %s: %s in %s (#%d)", where, rng, duration(d), d.ID)
	case "deployment.failed":
		reason := d.Error
		if d.Cancelled {
			reason = "cancelled"
		}
		if len(reason) > 300 {
			reason = reason[:300] + "..."
		}
		return fmt.Sprintf("Deploy of %s failed at %s: %s (#%d)", where, d.FailedStep, reason, d.ID)
	case EventTest:
		return fmt.Sprintf("ferry test notification: this webhook works (sample: deployed %s: %s)", where, rng)
	}
	return fmt.Sprintf("%s: %s (#%d)", event, where, d.ID)
}

func duration(d *store.Deployment) string {
	if d.StartedAt.IsZero() || d.FinishedAt.IsZero() {
		return "?"
	}
	return d.FinishedAt.Sub(d.StartedAt).Round(time.Second).String()
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func tp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
