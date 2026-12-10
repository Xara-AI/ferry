package server

import (
	"strings"
	"testing"

	"github.com/Xara-AI/ferry/internal/gittest"
	"github.com/Xara-AI/ferry/internal/sshtest"
	"github.com/Xara-AI/ferry/internal/store"
)

// deployable sets up project "demo" with server "production" (auto
// deploy on main, host key confirmed) through the API, and returns the
// source repo, its first commit and the project's webhook secret.
func deployable(t *testing.T, a *api) (src *gittest.Repo, c1, secret string) {
	t.Helper()
	src = gittest.New(t)
	src.Write("app/index.php", "v1")
	c1 = src.Commit("one")
	ssh := sshtest.New(t, t.TempDir())
	p := a.must(201, store.ScopeAdmin, "POST", "/v1/projects", map[string]any{"name": "demo", "repo_url": src.URL()})
	srv := a.must(201, store.ScopeAdmin, "POST", "/v1/projects/demo/servers", map[string]any{
		"name": "production", "host": ssh.Host(), "port": ssh.Port(), "user": "deploy",
		"remote_path": "public_html", "branch": "main", "subdirectory": "app", "auto_deploy": true,
	})
	ssh.Authorize(t, srv["ssh_public_key"].(string))
	test := a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/servers/production/test", nil)
	a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/servers/production/host-key/confirm",
		map[string]any{"fingerprint": test["fingerprint"]})
	return src, c1, p["webhook_secret"].(string)
}

func TestProjectPause(t *testing.T) {
	a := newAPI(t)
	src, c1, secret := deployable(t, a)

	p := a.must(200, store.ScopeRead, "GET", "/v1/projects/demo", nil)
	if p["paused"] != false || p["paused_reason"] != "" {
		t.Fatalf("new project: paused=%v reason=%v", p["paused"], p["paused_reason"])
	}
	a.must(422, store.ScopeAdmin, "PATCH", "/v1/projects/demo", map[string]any{"paused_reason": strings.Repeat("x", 201)})
	a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/demo", map[string]any{"paused_reason": strings.Repeat("é", 200)})

	p = a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/demo", map[string]any{"paused": true, "paused_reason": "code freeze"})
	if p["paused"] != true || p["paused_reason"] != "code freeze" {
		t.Fatalf("after pause: %v", p)
	}
	list := a.must(200, store.ScopeRead, "GET", "/v1/projects", nil)
	if lp := list["projects"].([]any)[0].(map[string]any); lp["paused"] != true || lp["paused_reason"] != "code freeze" {
		t.Errorf("list does not show the pause: %v", lp)
	}

	// Manual deploy: 409 with the reason, and no deployment is created.
	code, out := a.call(store.ScopeOperate, "POST", "/v1/projects/demo/servers/production/deploy", map[string]any{})
	if code != 409 || out["error"] != "project is paused" || out["reason"] != "code freeze" {
		t.Errorf("deploy while paused: %d %v", code, out)
	}

	// Webhook: 200, paused, no deployment.
	src.Write("app/index.php", "v2")
	c2 := src.Commit("two")
	code, out = a.hook("demo", "push", map[string]any{"ref": "refs/heads/main", "after": c2}, secret)
	if code != 200 || out["paused"] != true || out["reason"] != "code freeze" || len(out["deployments"].([]any)) != 0 {
		t.Errorf("push while paused: %d %v", code, out)
	}
	if code, out := a.hook("demo", "ping", map[string]any{}, secret); code != 200 || out["message"] != "pong" {
		t.Errorf("ping while paused: %d %v", code, out)
	}

	// Reads, preview and tests keep working.
	prev := a.must(200, store.ScopeOperate, "GET", "/v1/projects/demo/servers/production/preview", nil)
	if prev["end_revision"] != c2 {
		t.Errorf("preview while paused = %v", prev)
	}
	a.must(200, store.ScopeRead, "GET", "/v1/projects/demo/commits", nil)
	a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/test", nil)
	hist := a.must(200, store.ScopeRead, "GET", "/v1/deployments", nil)
	if n := len(hist["deployments"].([]any)); n != 0 {
		t.Errorf("paused project created %d deployment(s)", n)
	}

	// Unpausing clears the reason and replays nothing.
	p = a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/demo", map[string]any{"paused": false})
	if p["paused"] != false || p["paused_reason"] != "" {
		t.Errorf("after unpause: %v", p)
	}
	if hist := a.must(200, store.ScopeRead, "GET", "/v1/deployments", nil); len(hist["deployments"].([]any)) != 0 {
		t.Error("unpausing replayed something")
	}
	dep := a.must(202, store.ScopeOperate, "POST", "/v1/projects/demo/servers/production/deploy", map[string]any{"revision": c1})
	if d := a.waitDeployment(dep["id"].(float64)); d["status"] != "succeeded" {
		t.Errorf("deploy after unpause: %v", d)
	}
}
