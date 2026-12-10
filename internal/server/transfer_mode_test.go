package server

import (
	"context"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
)

func TestTransferModeAndArchiveProbe(t *testing.T) {
	a := newAPI(t)
	deployable(t, a)
	base := "/v1/projects/demo/servers/production"

	srv := a.must(200, store.ScopeRead, "GET", base, nil)
	if srv["transfer_mode"] != "auto" || srv["archive_probe"].(map[string]any)["state"] != "unknown" {
		t.Errorf("new server: mode %v probe %v", srv["transfer_mode"], srv["archive_probe"])
	}
	a.must(422, store.ScopeAdmin, "PATCH", base, map[string]any{"transfer_mode": "rsync"})
	for _, m := range []string{"files", "archive", "auto"} {
		if got := a.must(200, store.ScopeAdmin, "PATCH", base, map[string]any{"transfer_mode": m}); got["transfer_mode"] != m {
			t.Errorf("transfer_mode %s: got %v", m, got["transfer_mode"])
		}
	}

	v, err := a.st.GetServer(context.Background(), mustProjectID(t, a), "production")
	if err != nil {
		t.Fatal(err)
	}
	target := v.User + "@" + v.Host + ":" + itoa64(float64(v.Port))
	if err := a.st.SetArchiveProbe(context.Background(), v.ID, store.ArchiveProbe{Target: target, Detail: "no tar",
		CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	pr := a.must(200, store.ScopeRead, "GET", base, nil)["archive_probe"].(map[string]any)
	if pr["state"] != "failed" || pr["error"] != "no tar" || pr["checked_at"] == nil {
		t.Errorf("probe = %v", pr)
	}
	// Another user means another account: the cached answer no longer applies.
	pr = a.must(200, store.ScopeAdmin, "PATCH", base, map[string]any{"user": "other"})["archive_probe"].(map[string]any)
	if pr["state"] != "unknown" {
		t.Errorf("probe after user change = %v", pr)
	}
}
