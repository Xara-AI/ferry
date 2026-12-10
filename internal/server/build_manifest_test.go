package server

import (
	"context"
	"testing"

	"github.com/Xara-AI/ferry/internal/store"
)

func TestFullBuildUploadAndManifestReset(t *testing.T) {
	a := newAPI(t)
	_, c1, _ := deployable(t, a)
	a.must(200, store.ScopeAdmin, "PATCH", "/v1/projects/demo", map[string]any{
		"build_commands":     []map[string]any{{"name": "out", "run": "mkdir -p app/out && echo x > app/out/f"}},
		"build_output_paths": []string{"out"},
	})
	base := "/v1/projects/demo/servers/production"

	prev := a.must(200, store.ScopeOperate, "GET", base+"/preview", nil)
	if prev["build_pending"] != true || prev["build_full_upload"] != true || prev["build_full_upload_reason"] != "no current revision" ||
		len(prev["build_uploads"].([]any)) != 0 || len(prev["build_deletes"].([]any)) != 0 || prev["build_outputs"] == nil {
		t.Errorf("preview before any deploy = %v", prev)
	}
	a.must(422, store.ScopeOperate, "GET", base+"/preview?full_build_upload=maybe", nil)
	a.must(400, store.ScopeOperate, "POST", base+"/deploy", map[string]any{"full_build_upload": "yes"})

	dep := a.must(202, store.ScopeOperate, "POST", base+"/deploy", map[string]any{"revision": c1})
	if d := a.waitDeployment(dep["id"].(float64)); d["status"] != "succeeded" || d["full_build_upload"] != false {
		t.Fatalf("first deploy = %v", d)
	}
	prev = a.must(200, store.ScopeOperate, "GET", base+"/preview", nil)
	if prev["build_full_upload"] != false || prev["build_manifest_files"] != float64(1) {
		t.Errorf("preview with a manifest = %v", prev)
	}
	if prev = a.must(200, store.ScopeOperate, "GET", base+"/preview?full_build_upload=true", nil); prev["build_full_upload"] != true {
		t.Errorf("preview with full_build_upload = %v", prev)
	}

	dep = a.must(202, store.ScopeOperate, "POST", base+"/deploy", map[string]any{"full_build_upload": true})
	if d := a.waitDeployment(dep["id"].(float64)); d["status"] != "succeeded" || d["full_build_upload"] != true {
		t.Fatalf("full build deploy = %v", d)
	}

	// Setting current_revision (even to the same commit) re-baselines the
	// server: the manifest is gone.
	srv, err := a.st.GetServer(context.Background(), mustProjectID(t, a), "production")
	if err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := a.st.HasBuildManifest(context.Background(), srv.ID); !ok {
		t.Fatal("no manifest after a successful deploy")
	}
	a.must(200, store.ScopeAdmin, "PATCH", base, map[string]any{"current_revision": c1})
	if ok, _, _ := a.st.HasBuildManifest(context.Background(), srv.ID); ok {
		t.Error("setting current_revision must clear the manifest")
	}
}

func mustProjectID(t *testing.T, a *api) int64 {
	t.Helper()
	p, err := a.st.GetProject(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}
