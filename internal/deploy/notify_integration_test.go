package deploy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/notify"
	"github.com/Xara-AI/ferry/internal/store"
)

// TestNotifications_DeliveredAndFailuresNeverFailDeploy runs a real
// deployment with one working generic webhook and one that always errors.
func TestNotifications_DeliveredAndFailuresNeverFailDeploy(t *testing.T) {
	h := newHarness(t, true)
	h.mgr.Close(time.Second)
	disp := notify.New(h.st, slog.New(slog.DiscardHandler))
	disp.SetDeploymentLog(func(id int64, line string) { AppendLog(h.dataDir, id, line) })
	disp.Start()
	t.Cleanup(disp.Close)
	h.mgr = NewManager(h.st, gitrepo.New(h.dataDir), Options{DataDir: h.dataDir, Notifier: disp})
	if err := h.mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.mgr.Close(5 * time.Second) })

	var (
		mu     sync.Mutex
		events []string
	)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p notify.GenericPayload
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &p)
		mu.Lock()
		events = append(events, p.Event+":"+p.Deployment.Status)
		mu.Unlock()
	}))
	t.Cleanup(good.Close)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(bad.Close)
	all := []string{EventStarted, EventSucceeded, EventFailed}
	for _, n := range []*store.Notification{
		{URL: good.URL + "/hook", Format: "generic", Events: all, Enabled: true},
		{ProjectID: h.project.ID, URL: bad.URL + "/api/webhooks/1/BadHookToken0000", Format: "discord", Events: all, Enabled: true},
	} {
		if err := h.st.CreateNotification(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}

	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")
	d := h.deploy("main")
	expectSucceeded(t, h, d)
	for _, s := range d.Steps {
		if s.Name == StepNotify && s.Message != "queued 2 deliveries" {
			t.Errorf("notify step message = %q", s.Message)
		}
	}

	// Delivery is asynchronous: wait for the worker.
	var got, log string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got = strings.Join(events, ",")
		mu.Unlock()
		log = h.log(d.ID)
		// The outcome line is logged after the receiver answers, so wait
		// for it too, not only for the events.
		if strings.Count(log, "not retrying") == 2 && strings.Count(got, ",") == 1 &&
			strings.Contains(log, "delivered deployment.succeeded") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got != "deployment.started:running,deployment.succeeded:succeeded" {
		t.Errorf("events = %s", got)
	}
	if !strings.Contains(log, "deployment.started failed, not retrying: HTTP 400") ||
		!strings.Contains(log, "delivered deployment.succeeded") {
		t.Errorf("delivery outcomes not logged on the deployment:\n%s", log)
	}
	if strings.Contains(log, "BadHookToken0000") {
		t.Error("webhook URL leaked into the deployment log")
	}
}
