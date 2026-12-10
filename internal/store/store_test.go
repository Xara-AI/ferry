package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dir
}

// fakeKey stands in for key material: the store treats keys as opaque bytes.
var fakeKey = []byte("not-a-real-key")

func mkProject(t *testing.T, s *Store, name string) *Project {
	t.Helper()
	p := &Project{
		Name: name, RepoURL: "git@example.com:o/" + name + ".git",
		DeployKeyPrivate: fakeKey, DeployKeyPublic: "ssh-ed25519 AAAA test",
		WebhookSecret: "whsec",
		BuildCommands: []Command{{Name: "deps", Run: "composer install", Timeout: 5 * time.Minute}, {Name: "assets", Run: "npm run build"}},
	}
	if err := s.CreateProject(context.Background(), p); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	return p
}

func mkServer(t *testing.T, s *Store, projectID int64, name string) *Server {
	t.Helper()
	v := &Server{
		ProjectID: projectID, Name: name, Host: "example.com", User: "deploy",
		SSHKeyPrivate: fakeKey, SSHKeyPublic: "ssh-ed25519 AAAA srv",
		RemotePath: "public_html", Branch: "main", Subdirectory: "app",
		ExcludePatterns: []string{"tests/"}, Locale: DefaultLocale,
		AfterCommands: []Command{{Name: "migrate", Run: "php bin/console doc:mig:mig"}, {Name: "cache", Run: "php bin/console cache:clear"}},
	}
	if err := s.CreateServer(context.Background(), v); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	return v
}

func TestOpen_FileMode0600AndIdempotentMigrations(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.SchemaVersion(context.Background())
	if err != nil || v < 1 {
		t.Fatalf("SchemaVersion = %d, %v", v, err)
	}
	_ = s.Close()

	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("db mode = %o, want 600", perm)
	}

	s, err = Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	v2, _ := s.SchemaVersion(context.Background())
	if v2 != v {
		t.Errorf("schema version changed on reopen: %d -> %d", v, v2)
	}
	_ = s.Close()
}

func TestOpen_RejectsNewerSchema(t *testing.T) {
	s, dir := openTest(t)
	if _, err := s.db.Exec(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (999, 'future', 'x')`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := Open(dir); err == nil {
		t.Fatal("want error opening a db with a newer schema")
	}
}

func TestProjects_CRUD(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	p := mkProject(t, s, "xara")

	if err := s.CreateProject(ctx, &Project{Name: "xara", RepoURL: "x", DeployKeyPrivate: fakeKey}); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate name: err = %v, want ErrConflict", err)
	}

	got, err := s.GetProject(ctx, "xara")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.BuildCommands, p.BuildCommands) {
		t.Errorf("build commands = %+v, want %+v", got.BuildCommands, p.BuildCommands)
	}
	if got.BuildOutputPaths == nil || len(got.BuildOutputPaths) != 0 {
		t.Errorf("build outputs = %#v, want empty non-nil", got.BuildOutputPaths)
	}

	got.BuildCommands = []Command{{Name: "only", Run: "make"}}
	got.BuildOutputPaths = []string{"public/build"}
	if err := s.UpdateProject(ctx, got); err != nil {
		t.Fatal(err)
	}
	got2, _ := s.GetProjectByID(ctx, p.ID)
	if len(got2.BuildCommands) != 1 || got2.BuildCommands[0].Run != "make" {
		t.Errorf("build commands not replaced: %+v", got2.BuildCommands)
	}
	if !reflect.DeepEqual(got2.BuildOutputPaths, []string{"public/build"}) {
		t.Errorf("outputs = %v", got2.BuildOutputPaths)
	}

	list, err := s.ListProjects(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListProjects = %d, %v", len(list), err)
	}

	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetProject(ctx, "xara"); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete: err = %v, want ErrNotFound", err)
	}
	if err := s.DeleteProject(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("double delete: err = %v, want ErrNotFound", err)
	}
}

func TestServers_CRUDAndCascade(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	p := mkProject(t, s, "xara")
	v := mkServer(t, s, p.ID, "production")

	if v.Port != 22 || v.TransferStrategy != TransferIncremental {
		t.Errorf("defaults not applied: port %d strategy %q", v.Port, v.TransferStrategy)
	}
	if err := s.CreateServer(ctx, &Server{ProjectID: p.ID, Name: "production", SSHKeyPrivate: fakeKey}); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate server: err = %v", err)
	}

	got, err := s.GetServer(ctx, p.ID, "production")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.AfterCommands) != 2 || got.AfterCommands[0].Name != "migrate" || len(got.BeforeCommands) != 0 {
		t.Errorf("commands = before %+v after %+v", got.BeforeCommands, got.AfterCommands)
	}

	if err := s.SetHostKeySeen(ctx, v.ID, "ssh-ed25519 HOSTKEY"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetServerByID(ctx, v.ID)
	if got.HostKeySeen != "ssh-ed25519 HOSTKEY" || got.HostKeySeenAt.IsZero() || got.HostKey != "" {
		t.Errorf("seen state wrong: %+v", got)
	}
	if err := s.ConfirmHostKey(ctx, v.ID, got.HostKeySeen); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetServerByID(ctx, v.ID)
	if got.HostKey != "ssh-ed25519 HOSTKEY" || got.HostKeySeen != "" {
		t.Errorf("confirm state wrong: %+v", got)
	}

	if err := s.SetCurrentRevision(ctx, v.ID, "abc123"); err != nil {
		t.Fatal(err)
	}
	got.AutoDeploy = true
	got.CurrentRevision = "abc123"
	got.BeforeCommands = []Command{{Name: "maint", Run: "touch .maintenance"}}
	if err := s.UpdateServer(ctx, got); err != nil {
		t.Fatal(err)
	}
	auto, err := s.ListAutoDeployServers(ctx, p.ID, "main")
	if err != nil || len(auto) != 1 || len(auto[0].BeforeCommands) != 1 {
		t.Fatalf("auto servers = %v, %v", auto, err)
	}
	if none, _ := s.ListAutoDeployServers(ctx, p.ID, "dev"); len(none) != 0 {
		t.Errorf("auto servers for dev = %d, want 0", len(none))
	}

	// Deleting the project cascades to servers and their commands.
	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetServerByID(ctx, v.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("server survived project delete: %v", err)
	}
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM commands`).Scan(&n)
	if n != 0 {
		t.Errorf("%d orphan commands", n)
	}
}

func TestNotifications(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	p := mkProject(t, s, "a")
	q := mkProject(t, s, "b")

	global := &Notification{URL: "https://hooks.example/g", Format: "discord", Events: []string{"deployment.started"}, Enabled: true}
	forA := &Notification{ProjectID: p.ID, URL: "https://hooks.example/a", Format: "generic", Enabled: true}
	forB := &Notification{ProjectID: q.ID, URL: "https://hooks.example/b", Format: "generic", Enabled: true}
	off := &Notification{URL: "https://hooks.example/off", Format: "generic", Enabled: false}
	for _, n := range []*Notification{global, forA, forB, off} {
		if err := s.CreateNotification(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.NotificationsFor(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != global.ID || got[1].ID != forA.ID {
		t.Errorf("NotificationsFor = %+v", got)
	}
	all, _ := s.ListNotifications(ctx)
	if len(all) != 4 || all[0].ProjectID != 0 {
		t.Errorf("ListNotifications = %+v", all)
	}
	forA.Enabled = false
	if err := s.UpdateNotification(ctx, forA); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.NotificationsFor(ctx, p.ID); len(got) != 1 {
		t.Errorf("after disable = %d", len(got))
	}
	if err := s.DeleteNotification(ctx, global.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetNotification(ctx, global.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestDeployments_Lifecycle(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	p := mkProject(t, s, "xara")
	v := mkServer(t, s, p.ID, "production")

	d := &Deployment{ProjectID: p.ID, ServerID: v.ID, Trigger: "manual", TriggeredBy: "ci", Revision: "main"}
	if err := s.CreateDeployment(ctx, d, []string{"queue", "preflight", "transfer"}); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusQueued || len(d.Steps) != 3 {
		t.Fatalf("created = %+v", d)
	}

	ok, err := s.RequestCancel(ctx, d.ID)
	if err != nil || !ok {
		t.Fatalf("RequestCancel = %v, %v", ok, err)
	}
	if c, _ := s.CancelRequested(ctx, d.ID); !c {
		t.Error("cancel not recorded")
	}

	start := time.Now()
	d.Status, d.StartedAt, d.EndRevision = StatusRunning, start, "deadbeef"
	if err := s.UpdateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateStep(ctx, d.ID, Step{Position: 1, Status: StepSucceeded, Message: "ok", StartedAt: start, FinishedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFiles(ctx, d.ID, []FileChange{{ActionUpload, "a.php"}, {ActionUpload, "b.php"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFiles(ctx, d.ID, []FileChange{{ActionDelete, "old.php"}}); err != nil {
		t.Fatal(err)
	}
	d.Status, d.FinishedAt, d.FailedStep, d.Error = StatusFailed, time.Now(), "transfer", "cancelled"
	if err := s.UpdateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetDeployment(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProjectName != "xara" || got.ServerName != "production" || !got.Cancelled || !got.Finished() {
		t.Errorf("got = %+v", got)
	}
	if got.Steps[1].Status != StepSucceeded || got.Steps[1].StartedAt.IsZero() || got.Steps[2].Status != StepPending {
		t.Errorf("steps = %+v", got.Steps)
	}
	files, _ := s.ListFiles(ctx, d.ID)
	want := []FileChange{{ActionUpload, "a.php"}, {ActionUpload, "b.php"}, {ActionDelete, "old.php"}}
	if !reflect.DeepEqual(files, want) {
		t.Errorf("files = %v", files)
	}
	if ok, _ := s.RequestCancel(ctx, d.ID); ok {
		t.Error("cancel of a finished deployment should report false")
	}
	if _, err := s.RequestCancel(ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("cancel unknown: %v", err)
	}
}

func TestDeployments_ListFilterAndPrune(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	p := mkProject(t, s, "xara")
	a := mkServer(t, s, p.ID, "a")
	b := mkServer(t, s, p.ID, "b")

	var ids []int64
	for i := 0; i < 5; i++ {
		d := &Deployment{ProjectID: p.ID, ServerID: a.ID, Trigger: "manual", Revision: "main"}
		if err := s.CreateDeployment(ctx, d, []string{"x"}); err != nil {
			t.Fatal(err)
		}
		if i < 4 { // the newest stays queued
			d.Status, d.FinishedAt = StatusSucceeded, time.Now()
			_ = s.UpdateDeployment(ctx, d)
		}
		ids = append(ids, d.ID)
	}
	other := &Deployment{ProjectID: p.ID, ServerID: b.ID, Trigger: "webhook", Revision: "main"}
	_ = s.CreateDeployment(ctx, other, nil)

	list, _ := s.ListDeployments(ctx, DeploymentFilter{ServerID: a.ID, Limit: 2})
	if len(list) != 2 || list[0].ID != ids[4] {
		t.Errorf("list = %v", list)
	}
	list, _ = s.ListDeployments(ctx, DeploymentFilter{ServerID: a.ID, Before: ids[2]})
	if len(list) != 2 || list[0].ID != ids[1] {
		t.Errorf("before page = %v", list)
	}
	list, _ = s.ListDeployments(ctx, DeploymentFilter{Status: StatusQueued})
	if len(list) != 2 {
		t.Errorf("queued = %d, want 2", len(list))
	}

	removed, err := s.PruneDeployments(ctx, a.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	// 4 finished on server a, keep the 2 newest finished: ids[0], ids[1] go.
	if !reflect.DeepEqual(removed, []int64{ids[1], ids[0]}) {
		t.Errorf("removed = %v", removed)
	}
	if _, err := s.GetDeployment(ctx, ids[4]); err != nil {
		t.Errorf("queued deployment pruned: %v", err)
	}
	unfinished, _ := s.UnfinishedDeployments(ctx)
	if len(unfinished) != 2 {
		t.Errorf("unfinished = %v", unfinished)
	}
}

func TestTokens(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	h := HashToken("ferry_testtoken")
	if _, err := s.CreateToken(ctx, "ci", ScopeOperate, h); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateToken(ctx, "ci", ScopeAdmin, HashToken("other")); !errors.Is(err, ErrConflict) {
		t.Errorf("dup name: %v", err)
	}
	tok, err := s.LookupToken(ctx, h)
	if err != nil || tok.Name != "ci" || tok.Scope != ScopeOperate || tok.LastUsedAt.IsZero() {
		t.Fatalf("lookup = %+v, %v", tok, err)
	}
	if _, err := s.LookupToken(ctx, HashToken("wrong")); !errors.Is(err, ErrNotFound) {
		t.Errorf("wrong token: %v", err)
	}
	var stored string
	_ = s.db.QueryRow(`SELECT hash FROM tokens`).Scan(&stored)
	if stored != h || stored == "ferry_testtoken" {
		t.Error("token must be stored hashed")
	}
	if err := s.RevokeToken(ctx, "ci"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.ListTokens(ctx); len(list) != 0 {
		t.Errorf("tokens after revoke = %d", len(list))
	}
}

func TestSecretValues(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	p := &Project{Name: "p", RepoURL: "https://bot:ghp_repotoken@github.com/o/r.git", DeployKeyPrivate: fakeKey, WebhookSecret: "whsec_project"}
	if err := s.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	n := &Notification{URL: "https://discord.com/api/webhooks/123/AbCdEfGhIjKlMnOpQrSt", Format: "discord", Enabled: true,
		Secret: "notification-signing-secret"}
	if err := s.CreateNotification(ctx, n); err != nil {
		t.Fatal(err)
	}
	got, err := s.SecretValues(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"whsec_project": true, "ghp_repotoken": true, n.URL: true, "AbCdEfGhIjKlMnOpQrSt": true,
		"notification-signing-secret": true}
	for _, v := range got {
		delete(want, v)
	}
	if len(want) != 0 {
		t.Errorf("missing secrets: %v", want)
	}
}

func TestDeliveries(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	p := &Project{Name: "p", RepoURL: "x", DeployKeyPrivate: fakeKey, WebhookSecret: "w"}
	if err := s.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	v := &Server{ProjectID: p.ID, Name: "s", Host: "h", User: "u", SSHKeyPrivate: fakeKey, RemotePath: "r", Branch: "main"}
	if err := s.CreateServer(ctx, v); err != nil {
		t.Fatal(err)
	}
	n := &Notification{URL: "https://example.com/hook", Format: "generic", Enabled: true}
	if err := s.CreateNotification(ctx, n); err != nil {
		t.Fatal(err)
	}
	var deps []*Deployment
	for i := 0; i < 3; i++ {
		d := &Deployment{ProjectID: p.ID, ServerID: v.ID, Trigger: "manual", Revision: "main"}
		if err := s.CreateDeployment(ctx, d, []string{"queue"}); err != nil {
			t.Fatal(err)
		}
		d.Status, d.FinishedAt = StatusSucceeded, time.Now()
		if err := s.UpdateDeployment(ctx, d); err != nil {
			t.Fatal(err)
		}
		deps = append(deps, d)
	}

	// Due order holds across the whole-second edge, where RFC 3339 with
	// trimmed zeros would sort "...:05Z" after "...:05.1Z".
	base := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
	whole := &Delivery{UID: "u1", NotificationID: n.ID, DeploymentID: deps[0].ID, Event: "e", Payload: []byte("{}"), NextAttemptAt: base}
	frac := &Delivery{UID: "u2", NotificationID: n.ID, DeploymentID: deps[1].ID, Event: "e", Payload: []byte(`{"a":1}`),
		NextAttemptAt: base.Add(100 * time.Millisecond)}
	later := &Delivery{UID: "u3", NotificationID: n.ID, DeploymentID: deps[2].ID, Event: "e", Payload: []byte("{}"),
		NextAttemptAt: base.Add(time.Hour)}
	for _, d := range []*Delivery{frac, whole, later} {
		if err := s.CreateDelivery(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateDelivery(ctx, &Delivery{UID: "u1", NotificationID: n.ID, DeploymentID: deps[0].ID, Event: "e",
		Payload: []byte("{}")}); err != ErrConflict {
		t.Errorf("duplicate uid: %v", err)
	}
	due, err := s.DueDeliveries(ctx, base.Add(time.Second), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 2 || due[0].UID != "u1" || due[1].UID != "u2" || string(due[1].Payload) != `{"a":1}` {
		t.Fatalf("due = %+v", due)
	}
	if next, ok, err := s.NextDeliveryAt(ctx); err != nil || !ok || !next.Equal(base) {
		t.Errorf("next = %s %v %v", next, ok, err)
	}

	// A delivered one is pruned after the cutoff, pending ones never are.
	whole.Status, whole.Attempts, whole.LastStatus, whole.DeliveredAt, whole.NextAttemptAt =
		DeliveryDelivered, 1, 200, time.Now(), time.Time{}
	if err := s.UpdateDelivery(ctx, whole); err != nil {
		t.Fatal(err)
	}
	if c, err := s.PruneDeliveries(ctx, time.Now().Add(-time.Hour)); err != nil || c != 0 {
		t.Errorf("prune of recent: %d %v", c, err)
	}
	if c, err := s.PruneDeliveries(ctx, time.Now().Add(time.Hour)); err != nil || c != 1 {
		t.Errorf("prune: %d %v", c, err)
	}

	// Deliveries go with their deployment (retention).
	if _, err := s.PruneDeployments(ctx, v.ID, 1); err != nil {
		t.Fatal(err)
	}
	left, err := s.ListDeliveries(ctx, n.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].UID != "u3" || left[0].Payload != nil {
		t.Errorf("after retention: %+v", left)
	}
}

func TestBuildManifestRoundTripAndCascade(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	p := &Project{Name: "demo", RepoURL: "git@example.com:a/b.git", DeployKeyPrivate: fakeKey}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	srv := &Server{ProjectID: p.ID, Name: "prod", Host: "h", Port: 22, User: "u", RemotePath: "www", Branch: "main", SSHKeyPrivate: fakeKey}
	if err := st.CreateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetBuildManifest(ctx, srv.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no manifest: err = %v", err)
	}
	files := make([]ManifestFile, 20000)
	for i := range files {
		files[i] = ManifestFile{Path: fmt.Sprintf("vendor/pkg%d/file.php", i), Kind: FileRegular, Size: int64(i),
			Hash: fmt.Sprintf("%064x", i)}
	}
	m := &BuildManifest{DeploymentID: 3, OutputPaths: []string{"vendor"}, Files: files}
	if err := st.PutBuildManifest(ctx, srv.ID, m); err != nil {
		t.Fatal(err)
	}
	m.DeploymentID = 4
	if err := st.PutBuildManifest(ctx, srv.ID, m); err != nil { // replaces
		t.Fatal(err)
	}
	got, err := st.GetBuildManifest(ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DeploymentID != 4 || len(got.Files) != 20000 || got.Files[19999] != files[19999] || got.OutputPaths[0] != "vendor" {
		t.Errorf("manifest = %d files, deployment %d, outputs %v", len(got.Files), got.DeploymentID, got.OutputPaths)
	}
	if ok, n, err := st.HasBuildManifest(ctx, srv.ID); !ok || n != 20000 || err != nil {
		t.Errorf("HasBuildManifest = %v %d %v", ok, n, err)
	}
	if err := st.DeleteServer(ctx, srv.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := st.HasBuildManifest(ctx, srv.ID); ok {
		t.Error("manifest must go with its server")
	}
}
