package server

import (
	"context"
	"strings"
	"testing"

	"github.com/Xara-AI/ferry/internal/buildbox"
	"github.com/Xara-AI/ferry/internal/config"
	"github.com/Xara-AI/ferry/internal/store"
)

func TestCapabilitiesAndBuildImage(t *testing.T) {
	a := newAPI(t)
	c := a.must(200, store.ScopeRead, "GET", "/v1/capabilities", nil)
	b := c["builds"].(map[string]any)
	if b["isolation"] != "none" || b["available"] != true || b["runtime"] != "" || c["version"] != "dev" {
		t.Errorf("capabilities without isolation = %v", c)
	}
	a.must(401, "", "GET", "/v1/capabilities", nil)

	box := buildbox.New(buildbox.Config{Runtime: "ferry-no-such-runtime", DefaultImage: "docker.io/library/php:8.3-cli",
		CPUs: 2, Memory: "2g"})
	srv := New(config.Default(), nil, a.st, a.mgr, nil)
	srv.SetBuilder(box)
	a.srv.Config.Handler = srv.Handler()
	b = a.must(200, store.ScopeRead, "GET", "/v1/capabilities", nil)["builds"].(map[string]any)
	if b["isolation"] != "container" || b["checking"] != true || b["available"] != false {
		t.Errorf("while checking = %v", b)
	}
	_ = box.Check(context.Background())
	b = a.must(200, store.ScopeRead, "GET", "/v1/capabilities", nil)["builds"].(map[string]any)
	if b["runtime"] != "ferry-no-such-runtime" || b["default_image"] != "docker.io/library/php:8.3-cli" ||
		b["checking"] != false || b["available"] != false || !strings.Contains(b["error"].(string), "not installed") {
		t.Errorf("after a failed check = %v", b)
	}

	p := a.must(201, store.ScopeAdmin, "POST", "/v1/projects", map[string]any{"name": "p", "repo_url": "x",
		"build_image": "docker.io/library/node:22"})
	if p["build_image"] != "docker.io/library/node:22" {
		t.Errorf("build_image = %v", p["build_image"])
	}
	for _, bad := range []string{"-v /:/host", "has space", "image;rm -rf /", strings.Repeat("a", 256)} {
		a.must(422, store.ScopeAdmin, "PATCH", "/v1/projects/p", map[string]any{"build_image": bad})
	}
	for _, good := range []string{"php:8.3-cli", "ghcr.io/o/img@sha256:" + strings.Repeat("a", 64), "localhost:5000/x/y:1"} {
		a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/p", map[string]any{"build_image": good})
	}
	if p = a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/p", map[string]any{"build_image": ""}); p["build_image"] != "" {
		t.Errorf("clearing build_image: %v", p["build_image"])
	}
}
