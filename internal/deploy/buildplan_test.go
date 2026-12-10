package deploy

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/store"
)

func mf(path, hash string) store.ManifestFile {
	return store.ManifestFile{Path: path, Kind: store.FileRegular, Size: int64(len(hash)), Hash: hash}
}

func TestPlanBuild(t *testing.T) {
	ex, _ := gitrepo.NewExcluder([]string{"*.keep"})
	built := map[string]store.ManifestFile{
		"v/same.php": mf("v/same.php", "aa"),
		"v/changed":  mf("v/changed", "bb"),
		"v/new":      mf("v/new", "cc"),
		"v/unknown":  mf("v/unknown", "dd"),
		"v/mode":     {Path: "v/mode", Kind: store.FileExecutable, Size: 2, Hash: "ee"},
	}
	manifest := &store.BuildManifest{Files: []store.ManifestFile{
		mf("v/same.php", "aa"), mf("v/changed", "zz"), mf("v/unknown", ""), mf("v/mode", "ee"),
		mf("v/gone", "11"), mf("v/x.keep", "22"), mf("v/tracked.php", "33"), mf("../escape", "44"),
	}}
	tracked := func(p string) bool { return p == "v/tracked.php" }
	bp := planBuild(built, manifest, "", ex, tracked)
	if bp.Full || bp.Unchanged != 1 {
		t.Errorf("plan = %+v", bp)
	}
	if want := []string{"v/changed", "v/mode", "v/new", "v/unknown"}; !reflect.DeepEqual(bp.Uploads, want) {
		t.Errorf("uploads = %v, want %v", bp.Uploads, want)
	}
	if want := []string{"v/gone"}; !reflect.DeepEqual(bp.Deletes, want) {
		t.Errorf("deletes = %v, want %v (excluded, tracked and escaping paths are kept)", bp.Deletes, want)
	}

	full := planBuild(built, nil, "no manifest", ex, tracked)
	if !full.Full || full.FullReason != "no manifest" || len(full.Uploads) != 5 || len(full.Deletes) != 0 {
		t.Errorf("full plan = %+v", full)
	}
}

func TestPendingManifestMarksTouchedUnknown(t *testing.T) {
	m := &store.BuildManifest{DeploymentID: 7, OutputPaths: []string{"v"},
		Files: []store.ManifestFile{mf("v/a", "aa"), mf("v/b", "bb"), mf("v/c", "cc")}}
	got := pendingManifest(m, []string{"v/b", "v/new"})
	want := []store.ManifestFile{mf("v/a", "aa"), {Path: "v/b", Kind: store.FileRegular, Size: 2},
		mf("v/c", "cc"), {Path: "v/new", Kind: store.FileRegular}}
	if !reflect.DeepEqual(got.Files, want) || got.DeploymentID != 7 {
		t.Errorf("pending = %+v", got.Files)
	}
	if m.Files[1].Hash != "bb" {
		t.Error("pendingManifest modified its input")
	}
}

func TestTouchedPathsIgnorePlainGitFiles(t *testing.T) {
	m := &store.BuildManifest{Files: []store.ManifestFile{mf("v/old", "aa")}}
	built := map[string]store.ManifestFile{"v/new": mf("v/new", "bb")}
	got := touchedPaths(m, built, []string{"index.php", "v/new"}, []string{"gone.php", "v/old"})
	if !reflect.DeepEqual(got, []string{"v/new", "v/old"}) {
		t.Errorf("touched = %v", got)
	}
}

func TestMergePlansKeepsBuiltFilesGitDropped(t *testing.T) {
	built := map[string]store.ManifestFile{"v/a": mf("v/a", "aa")}
	up, del := mergePlans(gitrepo.Plan{Uploads: []string{"x", "v/a"}, Deletes: []string{"v/a", "y"}},
		buildPlan{Uploads: []string{"v/a"}, Deletes: []string{"v/z"}}, built)
	if !reflect.DeepEqual(up, []string{"v/a", "x"}) || !reflect.DeepEqual(del, []string{"y", "v/z"}) {
		t.Errorf("up %v del %v", up, del)
	}
}

func TestSameOutputs(t *testing.T) {
	if !sameOutputs([]string{"vendor/", "public/build"}, []string{"public/build", "vendor"}) {
		t.Error("order and trailing slash must not matter")
	}
	if sameOutputs([]string{"vendor"}, []string{"vendor", "public"}) {
		t.Error("different lists must differ")
	}
}

func TestScanBuildOutputs(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string, mode os.FileMode) {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("vendor/a.php", "a", 0o644)
	write("vendor/bin/tool", "#!/bin/sh", 0o755)
	write("vendor/x.log", "excluded", 0o644)
	if err := os.Symlink("a.php", filepath.Join(root, "vendor/link.php")); err != nil {
		t.Fatal(err)
	}
	ex, _ := gitrepo.NewExcluder([]string{"*.log"})
	got, err := scanBuildOutputs(root, []string{"vendor"}, ex)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("scan = %+v", got)
	}
	if got["vendor/bin/tool"].Kind != store.FileExecutable || got["vendor/link.php"].Kind != store.FileSymlink ||
		got["vendor/a.php"].Size != 1 || len(got["vendor/a.php"].Hash) != 64 {
		t.Errorf("scan = %+v", got)
	}
	if _, err := scanBuildOutputs(root, []string{"missing"}, ex); err == nil {
		t.Error("a missing output path must fail")
	}
	if _, err := scanBuildOutputs(root, []string{"../etc"}, ex); err == nil {
		t.Error("an escaping output path must fail")
	}
}
