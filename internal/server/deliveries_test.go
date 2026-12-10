package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
)

func TestDeliveriesAPI(t *testing.T) {
	a := newAPIWith(t, true)
	_, c1, _ := deployable(t, a)

	var (
		mu  sync.Mutex
		ids []string
	)
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ids = append(ids, r.Header.Get("X-Ferry-Delivery"))
		mu.Unlock()
	}))
	t.Cleanup(recv.Close)
	n := a.must(201, store.ScopeAdmin, "POST", "/v1/notifications", map[string]any{
		"url": recv.URL + "/hooks/AuditToken1234567890", "format": "generic", "events": []string{"deployment.succeeded"},
	})
	nid := itoa64(n["id"].(float64))

	dep := a.must(202, store.ScopeOperate, "POST", "/v1/projects/demo/servers/production/deploy", map[string]any{"revision": c1})
	if d := a.waitDeployment(dep["id"].(float64)); d["status"] != "succeeded" {
		t.Fatalf("deploy = %v", d)
	}

	var list []any
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		list = a.must(200, store.ScopeAdmin, "GET", "/v1/notifications/"+nid+"/deliveries", nil)["deliveries"].([]any)
		if len(list) == 1 && list[0].(map[string]any)["status"] == "delivered" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(list) != 1 {
		t.Fatalf("deliveries = %v", list)
	}
	first := list[0].(map[string]any)
	if first["status"] != "delivered" || first["attempts"].(float64) != 1 || first["last_status"].(float64) != 200 ||
		first["event"] != "deployment.succeeded" || first["deployment_id"] != dep["id"] || first["delivered_at"] == nil ||
		first["next_attempt_at"] != nil {
		t.Errorf("delivery = %v", first)
	}
	if _, ok := first["payload"]; ok {
		t.Error("the list must not return payloads")
	}
	mu.Lock()
	if len(ids) != 1 || ids[0] != first["delivery_id"] {
		t.Errorf("header ids %v, delivery_id %v", ids, first["delivery_id"])
	}
	mu.Unlock()

	// Admin only.
	a.must(403, store.ScopeOperate, "GET", "/v1/notifications/"+nid+"/deliveries", nil)
	a.must(403, store.ScopeOperate, "POST", "/v1/deliveries/1/redeliver", nil)
	a.must(404, store.ScopeAdmin, "GET", "/v1/notifications/999/deliveries", nil)
	a.must(404, store.ScopeAdmin, "POST", "/v1/deliveries/999/redeliver", nil)
	a.must(422, store.ScopeAdmin, "GET", "/v1/notifications/"+nid+"/deliveries?before=x", nil)

	again := a.must(202, store.ScopeAdmin, "POST", "/v1/deliveries/"+itoa64(first["id"].(float64))+"/redeliver", nil)
	if again["id"] == first["id"] || again["delivery_id"] == first["delivery_id"] || again["status"] != "pending" {
		t.Errorf("redeliver = %v", again)
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(ids)
		mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	page := a.must(200, store.ScopeAdmin, "GET", "/v1/notifications/"+nid+"/deliveries?limit=1", nil)
	if l := page["deliveries"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != again["id"] || page["next_before"] == nil {
		t.Errorf("page 1 = %v", page)
	}
	page = a.must(200, store.ScopeAdmin, "GET", "/v1/notifications/"+nid+"/deliveries?limit=1&before="+itoa64(page["next_before"].(float64)), nil)
	if l := page["deliveries"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != first["id"] {
		t.Errorf("page 2 = %v", page)
	}

	lg := a.must(200, store.ScopeRead, "GET", "/v1/deployments/"+itoa64(dep["id"].(float64))+"/log", nil)
	if data := lg["data"].(string); !strings.Contains(data, "delivered deployment.succeeded") ||
		!strings.Contains(data, "redelivery of deployment.succeeded queued") || strings.Contains(data, "AuditToken1234567890") {
		t.Errorf("log = %s", data)
	}
}
