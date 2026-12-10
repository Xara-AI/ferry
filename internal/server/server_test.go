package server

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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/config"
	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/gittest"
	"github.com/Xara-AI/ferry/internal/notify"
	"github.com/Xara-AI/ferry/internal/sshtest"
	"github.com/Xara-AI/ferry/internal/store"
)

type api struct {
	t      *testing.T
	srv    *httptest.Server
	st     *store.Store
	mgr    *deploy.Manager
	tokens map[string]string // scope -> token
	bodies []string          // every response body seen
}

func newAPI(t *testing.T) *api { return newAPIWith(t, false) }

// newAPIWith builds the API; withNotify wires a started notification
// dispatcher into the pipeline and the API, as ferry serve does.
func newAPIWith(t *testing.T, withNotify bool) *api {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	opts := deploy.Options{DataDir: dataDir}
	var notifier Notifier
	if withNotify {
		disp := notify.New(st, slog.New(slog.DiscardHandler))
		disp.SetDeploymentLog(func(id int64, line string) { deploy.AppendLog(dataDir, id, line) })
		disp.Start()
		t.Cleanup(disp.Close)
		opts.Notifier, notifier = disp, disp
	}
	mgr := deploy.NewManager(st, gitrepo.New(dataDir), opts)
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close(5 * time.Second) })
	cfg := config.Default()
	cfg.DataDir, cfg.PublicURL = dataDir, "https://ferry.example.com"
	a := &api{t: t, st: st, mgr: mgr, tokens: map[string]string{}}
	a.srv = httptest.NewServer(New(cfg, nil, st, mgr, notifier).Handler())
	t.Cleanup(a.srv.Close)
	for _, scope := range []string{store.ScopeRead, store.ScopeOperate, store.ScopeAdmin} {
		tok := store.NewSecret("ferry_")
		if _, err := st.CreateToken(context.Background(), scope+"-token", scope, store.HashToken(tok)); err != nil {
			t.Fatal(err)
		}
		a.tokens[scope] = tok
	}
	t.Cleanup(func() {
		for _, b := range a.bodies {
			if strings.Contains(b, "PRIVATE KEY") || strings.Contains(b, "b3BlbnNzaC1rZXktdjE") {
				t.Errorf("a response contained private key material: %.200s", b)
			}
		}
	})
	return a
}

// call sends a request with the token of scope ("" = none) and decodes the
// JSON response into a map.
func (a *api) call(scope, method, path string, body any) (int, map[string]any) {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		if s, ok := body.(string); ok {
			rd = strings.NewReader(s)
		} else {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
	}
	req, _ := http.NewRequest(method, a.srv.URL+path, rd)
	if scope != "" {
		req.Header.Set("Authorization", "Bearer "+a.tokens[scope])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	a.bodies = append(a.bodies, string(raw))
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (a *api) must(want int, scope, method, path string, body any) map[string]any {
	a.t.Helper()
	code, out := a.call(scope, method, path, body)
	if code != want {
		a.t.Fatalf("%s %s = %d, want %d: %v", method, path, code, want, out)
	}
	return out
}

func (a *api) hook(project, event string, payload any, secret string) (int, map[string]any) {
	a.t.Helper()
	body, _ := json.Marshal(payload)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req, _ := http.NewRequest(http.MethodPost, a.srv.URL+"/v1/hooks/github/"+project, bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (a *api) waitDeployment(id float64) map[string]any {
	a.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	path := "/v1/deployments/" + itoa64(id)
	for time.Now().Before(deadline) {
		d := a.must(200, store.ScopeRead, "GET", path, nil)
		if d["status"] == "succeeded" || d["status"] == "failed" {
			for a.mgr.Active() {
				time.Sleep(5 * time.Millisecond)
			}
			return d
		}
		time.Sleep(20 * time.Millisecond)
	}
	a.t.Fatalf("deployment %v did not finish", id)
	return nil
}

func itoa64(f float64) string { return strconv.FormatInt(int64(f), 10) }

func TestHealthzAndAuth(t *testing.T) {
	a := newAPI(t)
	a.must(200, "", "GET", "/healthz", nil)
	a.must(401, "", "GET", "/v1/projects", nil)
	code, out := a.call("", "GET", "/v1/version", nil)
	if code != 401 || out["error"] == "" {
		t.Errorf("no token: %d %v", code, out)
	}
	req, _ := http.NewRequest("GET", a.srv.URL+"/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer ferry_wrong")
	resp, _ := http.DefaultClient.Do(req)
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("wrong token: %d", resp.StatusCode)
	}
	a.must(200, store.ScopeRead, "GET", "/v1/version", nil)
	a.must(200, store.ScopeRead, "GET", "/v1/projects", nil)
	a.must(403, store.ScopeRead, "POST", "/v1/projects", map[string]any{"name": "x", "repo_url": "y"})
	a.must(403, store.ScopeOperate, "POST", "/v1/projects", map[string]any{"name": "x", "repo_url": "y"})
	a.must(404, store.ScopeRead, "GET", "/v1/nope", nil)
}

func TestProjectsAndValidation(t *testing.T) {
	a := newAPI(t)
	out := a.must(422, store.ScopeAdmin, "POST", "/v1/projects", map[string]any{"name": "Bad Name"})
	fields, _ := out["fields"].(map[string]any)
	if fields["name"] == nil || fields["repo_url"] == nil {
		t.Errorf("fields = %v", out)
	}
	a.must(400, store.ScopeAdmin, "POST", "/v1/projects", `{"name":"x","repo_url":"y","typo":1}`)
	a.must(400, store.ScopeAdmin, "POST", "/v1/projects", `not json`)

	p := a.must(201, store.ScopeAdmin, "POST", "/v1/projects", map[string]any{
		"name": "xara", "repo_url": "git@github.com:o/r.git",
		"build_commands": []map[string]any{{"name": "deps", "run": "composer install", "timeout": 300}},
	})
	secret, _ := p["webhook_secret"].(string)
	if len(secret) < 32 {
		t.Fatalf("create should show the generated webhook secret once, got %q", secret)
	}
	if !strings.HasPrefix(p["deploy_public_key"].(string), "ssh-ed25519 ") {
		t.Errorf("deploy key = %v", p["deploy_public_key"])
	}
	if p["webhook_url"] != "https://ferry.example.com/v1/hooks/github/xara" {
		t.Errorf("webhook_url = %v", p["webhook_url"])
	}
	a.must(409, store.ScopeAdmin, "POST", "/v1/projects", map[string]any{"name": "xara", "repo_url": "x"})

	got := a.must(200, store.ScopeRead, "GET", "/v1/projects/xara", nil)
	if got["webhook_secret"] != "****" {
		t.Errorf("GET must mask the webhook secret, got %v", got["webhook_secret"])
	}
	for _, b := range a.bodies[len(a.bodies)-1:] {
		if strings.Contains(b, secret) {
			t.Error("secret visible after creation")
		}
	}

	upd := a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/xara", map[string]any{
		"build_commands": []any{}, "build_output_paths": []string{"public/build"},
	})
	if cmds := upd["build_commands"].([]any); len(cmds) != 0 {
		t.Errorf("build commands not replaced: %v", cmds)
	}
	a.must(422, store.ScopeAdmin, "PATCH", "/v1/projects/xara", map[string]any{"build_output_paths": []string{"../etc"}})
	a.must(422, store.ScopeAdmin, "PATCH", "/v1/projects/xara", map[string]any{"webhook_secret": "short"})

	oldKey := upd["deploy_public_key"]
	rot := a.must(200, store.ScopeAdmin, "POST", "/v1/projects/xara/deploy-key/rotate", nil)
	if rot["deploy_public_key"] == oldKey {
		t.Error("deploy key not rotated")
	}
	rs := a.must(200, store.ScopeAdmin, "POST", "/v1/projects/xara/webhook-secret/rotate", nil)
	if s2, _ := rs["webhook_secret"].(string); len(s2) < 32 || s2 == secret {
		t.Errorf("rotated secret = %q", s2)
	}

	list := a.must(200, store.ScopeRead, "GET", "/v1/projects", nil)
	if len(list["projects"].([]any)) != 1 {
		t.Errorf("list = %v", list)
	}
	a.must(204, store.ScopeAdmin, "DELETE", "/v1/projects/xara", nil)
	a.must(404, store.ScopeRead, "GET", "/v1/projects/xara", nil)
}

func TestNotifications(t *testing.T) {
	a := newAPI(t)
	a.must(201, store.ScopeAdmin, "POST", "/v1/projects", map[string]any{"name": "p", "repo_url": "x"})
	url := "https://discord.com/api/webhooks/123456/SuperSecretToken"
	n := a.must(201, store.ScopeAdmin, "POST", "/v1/notifications", map[string]any{
		"url": url, "format": "discord", "project": "p",
	})
	if n["url"] != "https://discord.com/api/webhooks/…/****" {
		t.Errorf("masked url = %v", n["url"])
	}
	if len(n["events"].([]any)) != 3 || n["project"] != "p" || n["enabled"] != true {
		t.Errorf("defaults = %v", n)
	}
	a.must(422, store.ScopeAdmin, "POST", "/v1/notifications", map[string]any{"url": "ftp://x", "format": "slack", "events": []string{"x"}})
	a.must(422, store.ScopeAdmin, "POST", "/v1/notifications", map[string]any{"url": url, "format": "generic", "project": "nope"})

	id := itoa64(n["id"].(float64))
	upd := a.must(200, store.ScopeAdmin, "PATCH", "/v1/notifications/"+id, map[string]any{"enabled": false, "project": ""})
	if upd["enabled"] != false || upd["project"] != nil {
		t.Errorf("patched = %v", upd)
	}
	list := a.must(200, store.ScopeRead, "GET", "/v1/notifications", nil)
	if len(list["notifications"].([]any)) != 1 {
		t.Errorf("list = %v", list)
	}
	if upd["secret"] != "" {
		t.Errorf("no secret set, got %v", upd["secret"])
	}
	a.must(422, store.ScopeAdmin, "PATCH", "/v1/notifications/"+id, map[string]any{"secret": "too-short"})
	const signing = "ReceiverSigningSecret123"
	if upd = a.must(200, store.ScopeAdmin, "PATCH", "/v1/notifications/"+id, map[string]any{"secret": signing}); upd["secret"] != "****" {
		t.Errorf("secret = %v, want ****", upd["secret"])
	}
	if got := a.must(200, store.ScopeRead, "GET", "/v1/notifications", nil)["notifications"].([]any)[0].(map[string]any); got["secret"] != "****" {
		t.Errorf("listed secret = %v", got["secret"])
	}
	if upd = a.must(200, store.ScopeAdmin, "PATCH", "/v1/notifications/"+id, map[string]any{"secret": ""}); upd["secret"] != "" {
		t.Errorf("secret not removed: %v", upd["secret"])
	}
	a.must(501, store.ScopeAdmin, "POST", "/v1/notifications/"+id+"/test", nil)
	a.must(204, store.ScopeAdmin, "DELETE", "/v1/notifications/"+id, nil)
	a.must(404, store.ScopeAdmin, "PATCH", "/v1/notifications/"+id, map[string]any{})
	for _, b := range a.bodies {
		if strings.Contains(b, "SuperSecretToken") || strings.Contains(b, "ReceiverSigningSecret123") {
			t.Fatal("notification URL token leaked in a response")
		}
	}
}

// TestFullFlow sets a project and server up through the API, walks the host
// key confirmation, deploys manually and through the GitHub webhook, and
// reads history, logs and files back.
func TestFullFlow(t *testing.T) {
	a := newAPI(t)
	src := gittest.New(t)
	src.Write("app/index.php", "v1")
	src.Write("app/tests/T.php", "t")
	c1 := src.Commit("one")

	home := t.TempDir()
	ssh := sshtest.New(t, home)

	p := a.must(201, store.ScopeAdmin, "POST", "/v1/projects", map[string]any{"name": "demo", "repo_url": src.URL()})
	secret := p["webhook_secret"].(string)
	a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/test", nil)

	srv := a.must(201, store.ScopeAdmin, "POST", "/v1/projects/demo/servers", map[string]any{
		"name": "production", "host": ssh.Host(), "port": ssh.Port(), "user": "deploy",
		"remote_path": "public_html", "branch": "main", "subdirectory": "app",
		"exclude_patterns": []string{"tests/"}, "auto_deploy": true,
		"after_commands": []map[string]any{{"name": "hello", "run": "echo after"}},
	})
	if srv["locale"] != "C.UTF-8" || srv["transfer_strategy"] != "incremental" || srv["port"].(float64) != float64(ssh.Port()) {
		t.Errorf("server defaults = %v", srv)
	}
	if hk := srv["host_key"].(map[string]any); hk["state"] != "unknown" {
		t.Errorf("host key = %v", hk)
	}
	ssh.Authorize(t, srv["ssh_public_key"].(string))
	a.must(422, store.ScopeAdmin, "POST", "/v1/projects/demo/servers", map[string]any{"name": "x"})
	a.must(422, store.ScopeAdmin, "PATCH", "/v1/projects/demo/servers/production", map[string]any{"port": 0})
	a.must(422, store.ScopeAdmin, "PATCH", "/v1/projects/demo/servers/production", map[string]any{"transfer_strategy": "atomic"})

	// Deploying before the host key is confirmed is refused.
	a.must(409, store.ScopeOperate, "POST", "/v1/projects/demo/servers/production/deploy", map[string]any{})

	test := a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/servers/production/test", nil)
	if test["host_key_state"] != "pending" || test["authenticated"] != false || test["next"] == nil {
		t.Fatalf("first test = %v", test)
	}
	fp := test["fingerprint"].(string)
	a.must(409, store.ScopeAdmin, "POST", "/v1/projects/demo/servers/production/host-key/confirm", map[string]any{"fingerprint": "SHA256:nope"})
	conf := a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/servers/production/host-key/confirm", map[string]any{"fingerprint": fp})
	if hk := conf["host_key"].(map[string]any); hk["state"] != "confirmed" || hk["fingerprint"] != fp {
		t.Errorf("after confirm = %v", hk)
	}
	test = a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/servers/production/test", nil)
	if test["authenticated"] != true || test["remote_path_exists"] != false || test["ok"] != false {
		t.Errorf("second test = %v (public_html does not exist yet)", test)
	}

	prev := a.must(200, store.ScopeOperate, "GET", "/v1/projects/demo/servers/production/preview?revision=main", nil)
	if prev["full_upload"] != true || prev["end_revision"] != c1 || len(prev["uploads"].([]any)) != 1 {
		t.Errorf("preview = %v", prev)
	}
	a.must(403, store.ScopeRead, "GET", "/v1/projects/demo/servers/production/preview", nil)

	branches := a.must(200, store.ScopeRead, "GET", "/v1/projects/demo/branches", nil)
	if bs := branches["branches"].([]any); len(bs) != 1 || bs[0].(map[string]any)["name"] != "main" {
		t.Errorf("branches = %v", branches)
	}
	commits := a.must(200, store.ScopeRead, "GET", "/v1/projects/demo/commits?branch=main&limit=5", nil)
	if cs := commits["commits"].([]any); len(cs) != 1 || cs[0].(map[string]any)["sha"] != c1 {
		t.Errorf("commits = %v", commits)
	}
	a.must(422, store.ScopeRead, "GET", "/v1/projects/demo/commits?limit=0", nil)

	// Manual deploy.
	dep := a.must(202, store.ScopeOperate, "POST", "/v1/projects/demo/servers/production/deploy", map[string]any{"revision": "main"})
	d := a.waitDeployment(dep["id"].(float64))
	if d["status"] != "succeeded" || d["trigger"] != "manual" || d["triggered_by"] != "operate-token" || d["end_revision"] != c1 {
		t.Fatalf("deployment = %v", d)
	}
	if steps := d["steps"].([]any); len(steps) != 10 {
		t.Errorf("steps = %d", len(steps))
	}
	id := itoa64(dep["id"].(float64))
	files := a.must(200, store.ScopeRead, "GET", "/v1/deployments/"+id+"/files", nil)
	if fs := files["files"].([]any); len(fs) != 1 || fs[0].(map[string]any)["path"] != "index.php" {
		t.Errorf("files = %v", files)
	}
	lg := a.must(200, store.ScopeRead, "GET", "/v1/deployments/"+id+"/log", nil)
	if !strings.Contains(lg["data"].(string), "after") || lg["finished"] != true {
		t.Errorf("log = %v", lg)
	}
	next := lg["next"].(float64)
	tail := a.must(200, store.ScopeRead, "GET", "/v1/deployments/"+id+"/log?after="+itoa64(next), nil)
	if tail["data"] != "" || tail["next"].(float64) != next {
		t.Errorf("tail at EOF = %v", tail)
	}
	a.must(409, store.ScopeOperate, "POST", "/v1/deployments/"+id+"/cancel", nil)
	sv := a.must(200, store.ScopeRead, "GET", "/v1/projects/demo/servers/production", nil)
	if sv["current_revision"] != c1 || sv["lock"].(map[string]any)["busy"] != false {
		t.Errorf("server after deploy = %v", sv)
	}

	// GitHub webhook.
	if code, _ := a.hook("demo", "push", map[string]any{}, "wrong-secret"); code != 401 {
		t.Errorf("bad signature: %d", code)
	}
	if code, _ := a.hook("nope", "push", map[string]any{}, secret); code != 401 {
		t.Errorf("unknown project: %d", code)
	}
	if code, out := a.hook("demo", "ping", map[string]any{"zen": "x"}, secret); code != 200 || out["message"] != "pong" {
		t.Errorf("ping: %d %v", code, out)
	}
	src.Write("app/index.php", "v2")
	c2 := src.Commit("two")
	code, out := a.hook("demo", "push", map[string]any{"ref": "refs/heads/dev", "after": c2}, secret)
	if code != 202 || len(out["deployments"].([]any)) != 0 {
		t.Errorf("push to an untracked branch: %d %v", code, out)
	}
	code, out = a.hook("demo", "push", map[string]any{"ref": "refs/heads/main", "after": c2, "pusher": map[string]any{"name": "octo"}}, secret)
	ids := out["deployments"].([]any)
	if code != 202 || len(ids) != 1 {
		t.Fatalf("push to main: %d %v", code, out)
	}
	d = a.waitDeployment(ids[0].(float64))
	if d["status"] != "succeeded" || d["trigger"] != "webhook" || d["triggered_by"] != "github:octo" || d["end_revision"] != c2 {
		t.Errorf("webhook deployment = %v", d)
	}

	hist := a.must(200, store.ScopeRead, "GET", "/v1/deployments?project=demo&server=production&limit=1", nil)
	if len(hist["deployments"].([]any)) != 1 || hist["next_before"] == nil {
		t.Errorf("history page = %v", hist)
	}
	hist = a.must(200, store.ScopeRead, "GET", "/v1/deployments?status=succeeded", nil)
	if len(hist["deployments"].([]any)) != 2 {
		t.Errorf("succeeded = %v", hist)
	}
	a.must(422, store.ScopeRead, "GET", "/v1/deployments?server=production", nil)

	// Hand-set the current revision, and changing the host forgets the key.
	upd := a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/demo/servers/production", map[string]any{"current_revision": c1})
	if upd["current_revision"] != c1 {
		t.Errorf("current_revision = %v", upd["current_revision"])
	}
	a.must(422, store.ScopeAdmin, "PATCH", "/v1/projects/demo/servers/production", map[string]any{"current_revision": "main"})
	upd = a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/demo/servers/production", map[string]any{"host": "127.0.0.2"})
	if upd["host_key"].(map[string]any)["state"] != "unknown" {
		t.Errorf("host change must reset the host key: %v", upd["host_key"])
	}
	oldKey := upd["ssh_public_key"]
	rot := a.must(200, store.ScopeAdmin, "POST", "/v1/projects/demo/servers/production/ssh-key/rotate", nil)
	if rot["ssh_public_key"] == oldKey {
		t.Error("ssh key not rotated")
	}
	a.must(204, store.ScopeAdmin, "DELETE", "/v1/projects/demo/servers/production", nil)
	a.must(404, store.ScopeRead, "GET", "/v1/deployments/"+id, nil)
}

func TestNotificationTestEndpoint(t *testing.T) {
	a := newAPI(t)
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	a.srv.Config.Handler = New(cfg, nil, a.st, a.mgr, notify.New(a.st, nil)).Handler()
	var hits atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	t.Cleanup(hook.Close)
	n := a.must(201, store.ScopeAdmin, "POST", "/v1/notifications", map[string]any{"url": hook.URL + "/x", "format": "generic"})
	out := a.must(200, store.ScopeAdmin, "POST", "/v1/notifications/"+itoa64(n["id"].(float64))+"/test", nil)
	if out["ok"] != true || hits.Load() != 1 {
		t.Errorf("test = %v, hits %d", out, hits.Load())
	}
	n = a.must(201, store.ScopeAdmin, "POST", "/v1/notifications", map[string]any{"url": "http://127.0.0.1:1/y", "format": "discord"})
	out = a.must(200, store.ScopeAdmin, "POST", "/v1/notifications/"+itoa64(n["id"].(float64))+"/test", nil)
	if out["ok"] != false || out["error"] == "" {
		t.Errorf("failing test = %v", out)
	}
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"a":1}`)
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	good := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !VerifySignature("s3cret", body, good) {
		t.Error("good signature rejected")
	}
	for _, bad := range []string{"", "sha1=abc", "sha256=zz", good[:len(good)-2] + "00"} {
		if VerifySignature("s3cret", body, bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	if VerifySignature("", body, good) {
		t.Error("empty secret must never verify")
	}
}

func TestMaskURL(t *testing.T) {
	cases := map[string]string{
		"https://discord.com/api/webhooks/1/tok": "https://discord.com/api/webhooks/…/****",
		"https://hooks.example/abc":              "https://hooks.example/…/****",
		"https://x.example/a/b?token=1":          "https://x.example/…/****",
		"garbage":                                "****",
	}
	for in, want := range cases {
		if got := MaskURL(in); got != want {
			t.Errorf("MaskURL(%q) = %q, want %q", in, got, want)
		}
	}
	if got := maskRepoURL("https://bot:ghp_x@github.com/o/r.git"); strings.Contains(got, "ghp_x") {
		t.Errorf("repo url = %q", got)
	}
}
