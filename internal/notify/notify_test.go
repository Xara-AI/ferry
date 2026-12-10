package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
)

// sink is a webhook receiver. status answers every request (0 = 200);
// statuses, when set, answers request i with statuses[i] (then status).
type sink struct {
	mu       sync.Mutex
	bodies   [][]byte
	headers  []http.Header
	status   int
	statuses []int
	extra    http.Header // response headers
	delay    time.Duration
}

func (s *sink) handler(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	code := s.status
	if i := len(s.bodies); i < len(s.statuses) {
		code = s.statuses[i]
	}
	s.bodies = append(s.bodies, b)
	s.headers = append(s.headers, r.Header.Clone())
	for k, v := range s.extra {
		w.Header()[k] = v
	}
	if code != 0 {
		w.WriteHeader(code)
	}
}

func (s *sink) hits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func (s *sink) header(i int) http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headers[i]
}

func (s *sink) body(i int) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[i]
}

func (s *sink) serve(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	return srv.URL
}

type env struct {
	t    *testing.T
	st   *store.Store
	disp *Dispatcher
	d    *store.Deployment

	mu    sync.Mutex
	lines map[int64][]string // deployment log lines written by the worker
}

func setup(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	p := &store.Project{Name: "xara", RepoURL: "x", DeployKeyPrivate: []byte("k"), WebhookSecret: "s"}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	q := &store.Project{Name: "other", RepoURL: "x", DeployKeyPrivate: []byte("k"), WebhookSecret: "s2"}
	if err := st.CreateProject(ctx, q); err != nil {
		t.Fatal(err)
	}
	srv := &store.Server{ProjectID: p.ID, Name: "production", Host: "h", User: "u", SSHKeyPrivate: []byte("k"),
		RemotePath: "public_html", Branch: "main"}
	if err := st.CreateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	d := &store.Deployment{ProjectID: p.ID, ServerID: srv.ID, Trigger: "webhook", TriggeredBy: "github:octo", Revision: "main"}
	if err := st.CreateDeployment(ctx, d, []string{"queue"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	d.ProjectName, d.ServerName, d.Status = "xara", "production", store.StatusSucceeded
	d.StartRevision, d.EndRevision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	d.StartedAt, d.FinishedAt = now.Add(-3*time.Second), now

	e := &env{t: t, st: st, d: d, lines: map[int64][]string{}}
	e.disp = e.newDispatcher()
	return e
}

// newDispatcher builds a dispatcher with a fast retry schedule that writes
// deployment log lines into e.lines.
func (e *env) newDispatcher() *Dispatcher {
	disp := New(e.st, slog.New(slog.DiscardHandler))
	disp.schedule = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond,
		10 * time.Millisecond, 10 * time.Millisecond}
	disp.SetDeploymentLog(func(id int64, line string) {
		e.mu.Lock()
		e.lines[id] = append(e.lines[id], line)
		e.mu.Unlock()
	})
	return disp
}

func (e *env) start() {
	e.disp.Start()
	e.t.Cleanup(e.disp.Close)
}

func (e *env) log() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.lines[e.d.ID], "")
}

func (e *env) add(n *store.Notification) *store.Notification {
	e.t.Helper()
	n.Enabled = true
	if n.Events == nil {
		n.Events = []string{"deployment.started", "deployment.succeeded", "deployment.failed"}
	}
	if err := e.st.CreateNotification(context.Background(), n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// deliveries returns every delivery of a notification, newest first.
func (e *env) deliveries(n *store.Notification) []*store.Delivery {
	e.t.Helper()
	l, err := e.st.ListDeliveries(context.Background(), n.ID, 0, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

// settled waits until no delivery of n is pending any more.
func (e *env) settled(n *store.Notification) []*store.Delivery {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		l := e.deliveries(n)
		pending := false
		for _, d := range l {
			pending = pending || d.Status == store.DeliveryPending
		}
		if !pending && len(l) > 0 {
			return l
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("deliveries of notification %d did not settle: %+v", n.ID, e.deliveries(n))
	return nil
}

func TestNotify_QueuesThenDelivers(t *testing.T) {
	e := setup(t)
	generic, discord, other, startedOnly := &sink{}, &sink{}, &sink{}, &sink{}
	ng := e.add(&store.Notification{URL: generic.serve(t) + "/g", Format: "generic", Events: []string{"deployment.succeeded"}})
	nd := e.add(&store.Notification{ProjectID: e.d.ProjectID, URL: discord.serve(t) + "/d", Format: "discord"})
	e.add(&store.Notification{ProjectID: e.d.ProjectID + 1, URL: other.serve(t), Format: "generic"})
	e.add(&store.Notification{URL: startedOnly.serve(t), Format: "generic", Events: []string{"deployment.started"}})

	var log bytes.Buffer
	if n := e.disp.Notify(context.Background(), "deployment.succeeded", e.d, &log); n != 2 {
		t.Fatalf("queued %d, want 2", n)
	}
	if !strings.Contains(log.String(), "queued 2 notification deliveries (deployment.succeeded)") {
		t.Errorf("log = %q", log.String())
	}
	if generic.hits()+discord.hits() != 0 {
		t.Fatal("Notify sent something itself; it must only queue")
	}

	e.start()
	e.settled(ng)
	e.settled(nd)
	if generic.hits() != 1 || discord.hits() != 1 || other.hits() != 0 || startedOnly.hits() != 0 {
		t.Fatalf("hits: generic %d discord %d other %d startedOnly %d", generic.hits(), discord.hits(), other.hits(), startedOnly.hits())
	}
	var g GenericPayload
	if err := json.Unmarshal(generic.body(0), &g); err != nil {
		t.Fatal(err)
	}
	if g.Event != "deployment.succeeded" || g.Deployment.ID != e.d.ID || g.Deployment.Project != "xara" ||
		g.Deployment.Server != "production" || g.Deployment.Status != "succeeded" || g.Deployment.Trigger != "webhook" ||
		g.Deployment.DurationMS == nil || *g.Deployment.DurationMS != 3000 || g.Deployment.EndRevision != e.d.EndRevision {
		t.Errorf("generic payload = %s", generic.body(0))
	}
	var raw map[string]any
	_ = json.Unmarshal(generic.body(0), &raw)
	dep := raw["deployment"].(map[string]any)
	if dep["triggered_by"] != "github:octo" {
		t.Errorf("triggered_by = %v", dep["triggered_by"])
	}
	for _, k := range []string{"id", "project", "server", "status", "start_revision", "end_revision", "trigger",
		"triggered_by", "started_at", "finished_at", "duration_ms", "failed_step"} {
		if _, ok := dep[k]; !ok {
			t.Errorf("generic payload misses %s", k)
		}
	}
	var dc struct {
		Content         string         `json:"content"`
		AllowedMentions map[string]any `json:"allowed_mentions"`
	}
	_ = json.Unmarshal(discord.body(0), &dc)
	if !strings.HasPrefix(dc.Content, "Deployed **xara** to **production**: aaaaaaa..bbbbbbb in 3s (#") || dc.AllowedMentions == nil {
		t.Errorf("discord = %s", discord.body(0))
	}
	d := e.deliveries(ng)[0]
	if d.Status != store.DeliveryDelivered || d.Attempts != 1 || d.LastStatus != 200 || d.DeliveredAt.IsZero() {
		t.Errorf("delivery = %+v", d)
	}
	if strings.Count(e.log(), "delivered deployment.succeeded") != 2 {
		t.Errorf("deployment log = %q", e.log())
	}
}

func TestNotify_NeverWaitsOnReceivers(t *testing.T) {
	e := setup(t)
	slow := &sink{delay: 2 * time.Second}
	e.add(&store.Notification{URL: slow.serve(t), Format: "generic"})
	e.start()
	start := time.Now()
	e.disp.Notify(context.Background(), "deployment.succeeded", e.d, io.Discard)
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("Notify took %s with a slow receiver", took)
	}
}

func TestDelivery_RetriesThenGivesUp(t *testing.T) {
	e := setup(t)
	down := &sink{status: 502}
	secretURL := down.serve(t) + "/api/webhooks/1/SuperSecretToken"
	n := e.add(&store.Notification{Name: "billing", URL: secretURL, Format: "generic"})
	e.start()
	e.disp.Notify(context.Background(), "deployment.failed", e.d, io.Discard)

	d := e.settled(n)[0]
	if down.hits() != 6 || d.Attempts != 6 || d.Status != store.DeliveryFailed || d.LastStatus != 502 || d.LastError != "HTTP 502" {
		t.Fatalf("hits %d, delivery %+v", down.hits(), d)
	}
	for i := 1; i < 6; i++ {
		if down.header(i).Get(HeaderDelivery) != down.header(0).Get(HeaderDelivery) {
			t.Fatal("the delivery id changed between retries")
		}
		if !bytes.Equal(down.body(i), down.body(0)) {
			t.Fatal("a retry sent different bytes")
		}
	}
	log := e.log()
	if strings.Count(log, "failed: HTTP 502; retrying in") != 5 || !strings.Contains(log, `"billing"`) ||
		!strings.Contains(log, "gave up on deployment.failed after 6 attempts: HTTP 502") {
		t.Errorf("deployment log = %q", log)
	}
	if strings.Contains(log, "SuperSecretToken") {
		t.Error("webhook URL leaked into the deployment log")
	}
}

func TestDelivery_WhatIsRetried(t *testing.T) {
	cases := []struct {
		statuses []int
		hits     int
		status   string
	}{
		{[]int{404}, 1, store.DeliveryFailed},
		{[]int{400}, 1, store.DeliveryFailed},
		{[]int{408, 200}, 2, store.DeliveryDelivered},
		{[]int{429, 200}, 2, store.DeliveryDelivered},
		{[]int{500, 503, 200}, 3, store.DeliveryDelivered},
	}
	for _, c := range cases {
		e := setup(t)
		s := &sink{statuses: c.statuses}
		n := e.add(&store.Notification{URL: s.serve(t), Format: "generic"})
		e.start()
		e.disp.Notify(context.Background(), "deployment.succeeded", e.d, io.Discard)
		d := e.settled(n)[0]
		if s.hits() != c.hits || d.Status != c.status {
			t.Errorf("%v: hits %d status %s, want %d %s", c.statuses, s.hits(), d.Status, c.hits, c.status)
		}
		if c.hits == 1 && !strings.Contains(e.log(), "failed, not retrying: HTTP") {
			t.Errorf("%v: log = %q", c.statuses, e.log())
		}
	}

	// A receiver that does not answer at all is retried too.
	e := setup(t)
	n := e.add(&store.Notification{URL: "http://127.0.0.1:1/x/AnotherSecretToken", Format: "generic"})
	e.start()
	e.disp.Notify(context.Background(), "deployment.succeeded", e.d, io.Discard)
	if d := e.settled(n)[0]; d.Attempts != 6 || d.LastStatus != 0 || !strings.Contains(d.LastError, "request failed") ||
		strings.Contains(d.LastError, "AnotherSecretToken") {
		t.Errorf("unreachable: %+v", d)
	}
}

func TestDelivery_RetryAfterShortensTheWait(t *testing.T) {
	e := setup(t)
	e.disp.schedule = []time.Duration{time.Hour, time.Hour, time.Hour, time.Hour, time.Hour}
	s := &sink{statuses: []int{429, 200}, extra: http.Header{"Retry-After": {"1"}}}
	n := e.add(&store.Notification{URL: s.serve(t), Format: "generic"})
	e.start()
	e.disp.Notify(context.Background(), "deployment.succeeded", e.d, io.Discard)
	if d := e.settled(n)[0]; d.Status != store.DeliveryDelivered || d.Attempts != 2 {
		t.Errorf("delivery = %+v", d)
	}

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"": 0, "7": 7 * time.Second, "-1": 0, "soon": 0,
		"Thu, 01 Jan 2026 12:01:00 GMT": time.Minute, "Thu, 01 Jan 2026 11:00:00 GMT": 0,
	} {
		if got := parseRetryAfter(v, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %s, want %s", v, got, want)
		}
	}
}

func TestDelivery_SurvivesRestart(t *testing.T) {
	e := setup(t)
	s := &sink{}
	n := e.add(&store.Notification{URL: s.serve(t), Format: "generic"})
	// Queued by a process that stopped before sending anything.
	e.disp.Notify(context.Background(), "deployment.succeeded", e.d, io.Discard)

	e.disp = e.newDispatcher()
	e.start()
	if d := e.settled(n)[0]; d.Status != store.DeliveryDelivered || s.hits() != 1 {
		t.Errorf("after restart: %+v, hits %d", d, s.hits())
	}
}

func TestRedeliver(t *testing.T) {
	e := setup(t)
	s := &sink{}
	n := e.add(&store.Notification{URL: s.serve(t), Format: "generic", Secret: "redeliver-signing-secret"})
	e.start()
	e.disp.Notify(context.Background(), "deployment.succeeded", e.d, io.Discard)
	first := e.settled(n)[0]

	again, err := e.disp.Redeliver(context.Background(), first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID == first.ID || again.UID == first.UID || again.DeploymentID != first.DeploymentID {
		t.Errorf("redelivery = %+v, original %+v", again, first)
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.hits() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if s.hits() != 2 || !bytes.Equal(s.body(0), s.body(1)) {
		t.Fatalf("hits %d", s.hits())
	}
	if s.header(1).Get(HeaderDelivery) != again.UID || s.header(1).Get(HeaderSignature) != s.header(0).Get(HeaderSignature) {
		t.Errorf("redelivery headers = %v", s.header(1))
	}
	if _, err := e.disp.Redeliver(context.Background(), 9999); err != store.ErrNotFound {
		t.Errorf("unknown delivery: %v", err)
	}
}

func TestNotify_HeadersAndSignature(t *testing.T) {
	e := setup(t)
	signed, unsigned := &sink{}, &sink{}
	const secret = "receiver-shared-secret-0123"
	ns := e.add(&store.Notification{URL: signed.serve(t), Format: "generic", Secret: secret})
	nu := e.add(&store.Notification{URL: unsigned.serve(t), Format: "discord"})
	e.start()
	e.disp.Notify(context.Background(), "deployment.succeeded", e.d, io.Discard)
	e.settled(ns)
	e.settled(nu)

	h := signed.header(0)
	if h.Get(HeaderEvent) != "deployment.succeeded" || h.Get("User-Agent") != "ferry/dev" {
		t.Errorf("headers = %v", h)
	}
	if h.Get(HeaderDelivery) != e.deliveries(ns)[0].UID || len(h.Get(HeaderDelivery)) != 36 {
		t.Errorf("delivery id = %q", h.Get(HeaderDelivery))
	}
	// The receiver's check: HMAC-SHA256 of the raw body with the secret.
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(signed.body(0))
	if got, want := h.Get(HeaderSignature), "sha256="+hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Errorf("signature = %q, want %q", got, want)
	}
	uh := unsigned.header(0)
	if uh.Get(HeaderSignature) != "" {
		t.Error("a notification without a secret was signed")
	}
	if uh.Get(HeaderEvent) == "" || uh.Get(HeaderDelivery) == "" || uh.Get(HeaderDelivery) == h.Get(HeaderDelivery) {
		t.Errorf("discord deliveries get their own headers too: %v", uh)
	}
}

func TestTest(t *testing.T) {
	e := setup(t)
	s := &sink{}
	n := &store.Notification{URL: s.serve(t), Format: "discord", Enabled: false, Secret: "test-signing-secret-x"}
	if err := e.disp.Test(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if s.hits() != 1 || !strings.Contains(string(s.body(0)), "test notification") {
		t.Errorf("body = %s", s.body(0))
	}
	if h := s.header(0); h.Get(HeaderEvent) != EventTest || h.Get(HeaderSignature) == "" || h.Get(HeaderDelivery) == "" {
		t.Errorf("test headers = %v", h)
	}
	n.URL = "http://127.0.0.1:1/x/SecretPart"
	err := e.disp.Test(context.Background(), n)
	if err == nil || strings.Contains(err.Error(), "SecretPart") {
		t.Errorf("err = %v", err)
	}
}

func TestSummary(t *testing.T) {
	d := &store.Deployment{ID: 3, ProjectName: "p", ServerName: "s", Trigger: "manual", TriggeredBy: "ci", Revision: "main"}
	if got := Summary("deployment.started", d); got != "Deploying **p** to **s**: main (manual by ci, #3)" {
		t.Errorf("started = %q", got)
	}
	d.FailedStep, d.Cancelled = "build", true
	if got := Summary("deployment.failed", d); got != "Deploy of **p** to **s** failed at build: cancelled (#3)" {
		t.Errorf("failed = %q", got)
	}
	if _, err := Payload("slack", "x", d); err == nil {
		t.Error("unknown format accepted")
	}
}
