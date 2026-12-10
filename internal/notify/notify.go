// Package notify delivers deployment events to outgoing webhooks, in two
// formats: "generic" (a JSON document describing the deployment) and
// "discord" (a one-line summary in {"content": ...}).
//
// Delivery failures are written to the deployment log and never fail the
// deployment. Webhook URLs are secrets: they never appear in log lines or
// errors produced here.
//
// Every delivery carries X-Ferry-Event, X-Ferry-Delivery and a
// User-Agent of ferry/<version>; a notification with a secret also gets
// X-Ferry-Signature-256, the HMAC-SHA256 of the exact body in the format
// GitHub uses for its webhooks ("sha256=<hex>").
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

// Dispatcher sends notifications.
type Dispatcher struct {
	st     *store.Store
	client *http.Client
	logger *slog.Logger
	retry  time.Duration // pause before the single retry
}

// New returns a Dispatcher reading notification settings from st.
func New(st *store.Store, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{st: st, client: &http.Client{Timeout: Timeout}, logger: logger, retry: time.Second}
}

// Notify sends event for d to every enabled notification that applies to
// the project (global ones included) and subscribes to the event. Results
// go to log, one line per notification.
func (n *Dispatcher) Notify(ctx context.Context, event string, d *store.Deployment, log io.Writer) {
	list, err := n.st.NotificationsFor(ctx, d.ProjectID)
	if err != nil {
		_, _ = fmt.Fprintf(log, "notifications: could not load settings: %v\n", err)
		return
	}
	for _, nt := range list {
		if !slices.Contains(nt.Events, event) {
			continue
		}
		if err := n.send(ctx, nt, event, d); err != nil {
			_, _ = fmt.Fprintf(log, "notification %s failed (%s): %v\n", label(nt), event, err)
			n.logger.Warn("notification failed", "notification", nt.ID, "event", event, "deployment", d.ID, "err", err.Error())
			continue
		}
		_, _ = fmt.Fprintf(log, "notification %s sent (%s)\n", label(nt), event)
	}
}

// Test sends a sample event to one notification, regardless of its
// events and enabled flag.
func (n *Dispatcher) Test(ctx context.Context, nt *store.Notification) error {
	now := time.Now().UTC()
	sample := &store.Deployment{
		ID: 0, ProjectName: "example", ServerName: "production", Status: store.StatusSucceeded,
		Trigger: "manual", TriggeredBy: "ferry", Revision: "main",
		StartRevision: "1111111111111111111111111111111111111111", EndRevision: "2222222222222222222222222222222222222222",
		StartedAt: now.Add(-42 * time.Second), FinishedAt: now,
	}
	return n.send(ctx, nt, EventTest, sample)
}

func (n *Dispatcher) send(ctx context.Context, nt *store.Notification, event string, d *store.Deployment) error {
	body, err := Payload(nt.Format, event, d)
	if err != nil {
		return err
	}
	id := NewDeliveryID() // the same for the retry
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return last
			case <-time.After(n.retry):
			}
		}
		retry, err := n.post(ctx, nt, event, id, body)
		if err == nil {
			return nil
		}
		last = err
		if !retry {
			break
		}
	}
	return last
}

// post delivers once. It reports whether a failure is worth retrying.
func (n *Dispatcher) post(ctx context.Context, nt *store.Notification, event, deliveryID string, body []byte) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, nt.URL, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("invalid webhook URL")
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
		return true, fmt.Errorf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return false, nil
	}
	retry := resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
	return retry, fmt.Errorf("webhook answered HTTP %d", resp.StatusCode)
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
			StartedAt: tp(d.StartedAt), FinishedAt: tp(d.FinishedAt), FailedStep: d.FailedStep,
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
