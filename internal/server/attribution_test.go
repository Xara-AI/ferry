package server

import (
	"strings"
	"testing"

	"github.com/Xara-AI/ferry/internal/store"
)

func TestTriggeredBy(t *testing.T) {
	a := newAPI(t)
	src, c1, secret := deployable(t, a)
	path := "/v1/projects/demo/servers/production/deploy"

	for _, bad := range []any{"", "   ", "line\nbreak", "tab\there", strings.Repeat("x", 101), 7} {
		code, out := a.call(store.ScopeOperate, "POST", path, map[string]any{"triggered_by": bad})
		if code != 422 && code != 400 {
			t.Errorf("triggered_by %q: %d %v", bad, code, out)
		}
	}
	if hist := a.must(200, store.ScopeRead, "GET", "/v1/deployments", nil); len(hist["deployments"].([]any)) != 0 {
		t.Fatal("a rejected request created a deployment")
	}

	// Given: stored as given, the token kept next to it.
	name := "Ada Lovelace (ada@example.com) " + strings.Repeat("é", 68)
	dep := a.must(202, store.ScopeOperate, "POST", path, map[string]any{"revision": c1, "triggered_by": name})
	d := a.waitDeployment(dep["id"].(float64))
	if d["triggered_by"] != name || d["token"] != "operate-token" || d["trigger"] != "manual" {
		t.Errorf("with triggered_by: %v", d)
	}
	lg := a.must(200, store.ScopeRead, "GET", "/v1/deployments/"+itoa64(dep["id"].(float64))+"/log", nil)
	if !strings.Contains(lg["data"].(string), "manual deploy of "+c1+" (by "+name+", token operate-token)") {
		t.Errorf("queued line: %s", lg["data"])
	}

	// Absent: unchanged behavior, the token name.
	dep = a.must(202, store.ScopeAdmin, "POST", path, map[string]any{"revision": c1})
	if d := a.waitDeployment(dep["id"].(float64)); d["triggered_by"] != "admin-token" || d["token"] != "admin-token" {
		t.Errorf("without triggered_by: %v", d)
	}

	// Webhooks have no token.
	src.Write("app/index.php", "v2")
	c2 := src.Commit("two")
	_, out := a.hook("demo", "push", map[string]any{"ref": "refs/heads/main", "after": c2, "pusher": map[string]any{"name": "octo"}}, secret)
	ids := out["deployments"].([]any)
	if d := a.waitDeployment(ids[0].(float64)); d["triggered_by"] != "github:octo" || d["token"] != "" {
		t.Errorf("webhook: %v", d)
	}
	list := a.must(200, store.ScopeRead, "GET", "/v1/deployments?limit=10", nil)["deployments"].([]any)
	if last := list[len(list)-1].(map[string]any); last["triggered_by"] != name || last["token"] != "operate-token" {
		t.Errorf("list entry = %v", last)
	}
}
