package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
)

type sink struct {
	mu      sync.Mutex
	bodies  [][]byte
	headers []http.Header
	status  int
	hits    int
}

func (s *sink) handler(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hits++
	s.bodies = append(s.bodies, b)
	s.headers = append(s.headers, r.Header.Clone())
	if s.status != 0 {
		w.WriteHeader(s.status)
	}
}

func setup(t *testing.T) (*store.Store, *Dispatcher, *store.Deployment) {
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
	now := time.Now().UTC()
	d := &store.Deployment{ID: 12, ProjectID: p.ID, ProjectName: "xara", ServerName: "production",
		Status: store.StatusSucceeded, Trigger: "webhook", TriggeredBy: "github:octo", Revision: "main",
		StartRevision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", EndRevision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		StartedAt: now.Add(-3 * time.Second), FinishedAt: now}
	disp := New(st, nil)
	disp.retry = 10 * time.Millisecond
	return st, disp, d
}

func addNotification(t *testing.T, st *store.Store, n *store.Notification) {
	t.Helper()
	n.Enabled = true
	if err := st.CreateNotification(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}

func TestNotify_FormatsAndFiltering(t *testing.T) {
	st, disp, d := setup(t)
	generic, discord, other, startedOnly := &sink{}, &sink{}, &sink{}, &sink{}
	for _, s := range []*sink{generic, discord, other, startedOnly} {
		srv := httptest.NewServer(http.HandlerFunc(s.handler))
		t.Cleanup(srv.Close)
		switch s {
		case generic:
			addNotification(t, st, &store.Notification{URL: srv.URL + "/g", Format: "generic", Events: []string{"deployment.succeeded"}})
		case discord:
			addNotification(t, st, &store.Notification{ProjectID: d.ProjectID, URL: srv.URL + "/d", Format: "discord",
				Events: []string{"deployment.started", "deployment.succeeded", "deployment.failed"}})
		case other:
			addNotification(t, st, &store.Notification{ProjectID: d.ProjectID + 1, URL: srv.URL, Format: "generic",
				Events: []string{"deployment.succeeded"}})
		case startedOnly:
			addNotification(t, st, &store.Notification{URL: srv.URL, Format: "generic", Events: []string{"deployment.started"}})
		}
	}

	var log bytes.Buffer
	disp.Notify(context.Background(), "deployment.succeeded", d, &log)

	if generic.hits != 1 || discord.hits != 1 || other.hits != 0 || startedOnly.hits != 0 {
		t.Fatalf("hits: generic %d discord %d other %d startedOnly %d", generic.hits, discord.hits, other.hits, startedOnly.hits)
	}
	var g GenericPayload
	if err := json.Unmarshal(generic.bodies[0], &g); err != nil {
		t.Fatal(err)
	}
	if g.Event != "deployment.succeeded" || g.Deployment.ID != 12 || g.Deployment.Project != "xara" ||
		g.Deployment.Server != "production" || g.Deployment.Status != "succeeded" || g.Deployment.Trigger != "webhook" ||
		g.Deployment.DurationMS == nil || *g.Deployment.DurationMS != 3000 || g.Deployment.EndRevision != d.EndRevision {
		t.Errorf("generic payload = %s", generic.bodies[0])
	}
	var raw map[string]any
	_ = json.Unmarshal(generic.bodies[0], &raw)
	dep := raw["deployment"].(map[string]any)
	for _, k := range []string{"id", "project", "server", "status", "start_revision", "end_revision", "trigger",
		"started_at", "finished_at", "duration_ms", "failed_step"} {
		if _, ok := dep[k]; !ok {
			t.Errorf("generic payload misses %s", k)
		}
	}
	var dc struct {
		Content         string         `json:"content"`
		AllowedMentions map[string]any `json:"allowed_mentions"`
	}
	_ = json.Unmarshal(discord.bodies[0], &dc)
	if dc.Content != "Deployed **xara** to **production**: aaaaaaa..bbbbbbb in 3s (#12)" || dc.AllowedMentions == nil {
		t.Errorf("discord = %s", discord.bodies[0])
	}
	if strings.Count(log.String(), "sent") != 2 {
		t.Errorf("log = %q", log.String())
	}
}

func TestNotify_FailureIsLoggedWithoutURL(t *testing.T) {
	st, disp, d := setup(t)
	bad := &sink{status: 500}
	srv := httptest.NewServer(http.HandlerFunc(bad.handler))
	t.Cleanup(srv.Close)
	secretURL := srv.URL + "/api/webhooks/1/SuperSecretToken"
	addNotification(t, st, &store.Notification{Name: "ops", URL: secretURL, Format: "discord", Events: []string{"deployment.failed"}})
	unreachable := "http://127.0.0.1:1/api/webhooks/2/AnotherSecretToken"
	addNotification(t, st, &store.Notification{URL: unreachable, Format: "generic", Events: []string{"deployment.failed"}})

	d.Status, d.FailedStep, d.Error = store.StatusFailed, "transfer", "upload x: permission denied"
	var log bytes.Buffer
	disp.Notify(context.Background(), "deployment.failed", d, &log)
	if bad.hits != 2 {
		t.Errorf("5xx should be retried once, hits = %d", bad.hits)
	}
	out := log.String()
	if !strings.Contains(out, `"ops"`) || !strings.Contains(out, "HTTP 500") || !strings.Contains(out, "request failed") {
		t.Errorf("log = %q", out)
	}
	if strings.Contains(out, "SuperSecretToken") || strings.Contains(out, "AnotherSecretToken") {
		t.Errorf("webhook URL leaked into the log: %q", out)
	}
}

func TestNotify_NoRetryOn4xx(t *testing.T) {
	st, disp, d := setup(t)
	s := &sink{status: 404}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	addNotification(t, st, &store.Notification{URL: srv.URL, Format: "generic", Events: []string{"deployment.succeeded"}})
	disp.Notify(context.Background(), "deployment.succeeded", d, io.Discard)
	if s.hits != 1 {
		t.Errorf("hits = %d", s.hits)
	}
}

func TestTest(t *testing.T) {
	_, disp, _ := setup(t)
	s := &sink{}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	n := &store.Notification{URL: srv.URL, Format: "discord", Enabled: false}
	if err := disp.Test(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if s.hits != 1 || !strings.Contains(string(s.bodies[0]), "test notification") {
		t.Errorf("body = %s", s.bodies)
	}
	n.URL = "http://127.0.0.1:1/x/SecretPart"
	err := disp.Test(context.Background(), n)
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

func TestNotify_HeadersAndSignature(t *testing.T) {
	st, disp, d := setup(t)
	signed, unsigned, flaky := &sink{}, &sink{}, &sink{status: 502}
	const secret = "receiver-shared-secret-0123"
	for _, c := range []struct {
		s      *sink
		format string
		secret string
	}{{signed, "generic", secret}, {unsigned, "discord", ""}, {flaky, "generic", secret}} {
		srv := httptest.NewServer(http.HandlerFunc(c.s.handler))
		t.Cleanup(srv.Close)
		addNotification(t, st, &store.Notification{URL: srv.URL, Format: c.format, Secret: c.secret,
			Events: []string{"deployment.succeeded"}})
	}
	disp.Notify(context.Background(), "deployment.succeeded", d, io.Discard)

	h := signed.headers[0]
	if h.Get(HeaderEvent) != "deployment.succeeded" || h.Get("User-Agent") != "ferry/dev" {
		t.Errorf("headers = %v", h)
	}
	if len(h.Get(HeaderDelivery)) != 36 {
		t.Errorf("delivery id = %q", h.Get(HeaderDelivery))
	}
	// The receiver's check: HMAC-SHA256 of the raw body with the secret.
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(signed.bodies[0])
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := h.Get(HeaderSignature); got != want {
		t.Errorf("signature = %q, want %q", got, want)
	}

	uh := unsigned.headers[0]
	if uh.Get(HeaderSignature) != "" {
		t.Error("a notification without a secret was signed")
	}
	if uh.Get(HeaderEvent) == "" || uh.Get(HeaderDelivery) == "" {
		t.Errorf("discord deliveries get the headers too: %v", uh)
	}
	if uh.Get(HeaderDelivery) == h.Get(HeaderDelivery) {
		t.Error("two deliveries share an id")
	}

	if flaky.hits != 2 || flaky.headers[0].Get(HeaderDelivery) != flaky.headers[1].Get(HeaderDelivery) {
		t.Errorf("a retry must keep its delivery id: %d hits", flaky.hits)
	}
}
