package deploy

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/buildbox"
	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/store"
)

// testImage is small and has a POSIX shell.
const testImage = "docker.io/library/alpine:3.20"

// testRuntime returns a container runtime that works on this machine
// (FERRY_TEST_BUILD_RUNTIME, else podman, else docker), or skips.
func testRuntime(t *testing.T) string {
	t.Helper()
	for _, rt := range []string{os.Getenv("FERRY_TEST_BUILD_RUNTIME"), "podman", "docker"} {
		if rt == "" {
			continue
		}
		if _, err := exec.LookPath(rt); err != nil {
			continue
		}
		if err := exec.Command(rt, "info").Run(); err == nil {
			return rt
		}
	}
	t.Skip("no working podman or docker: isolated build integration test skipped")
	return ""
}

// isolate restarts the harness's manager with build isolation in box.
func (h *harness) isolate(box *buildbox.Box) {
	h.t.Helper()
	h.mgr.Close(time.Second)
	h.mgr = NewManager(h.st, gitrepo.New(h.dataDir), Options{DataDir: h.dataDir, Builder: box,
		CommandTimeout: 2 * time.Minute, TransferWorkers: 2})
	if err := h.mgr.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { h.mgr.Close(5 * time.Second) })
}

func (h *harness) setBuild(image string, outputs []string, cmds ...store.Command) {
	h.t.Helper()
	p, err := h.st.GetProjectByID(context.Background(), h.project.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	p.BuildImage, p.BuildOutputPaths, p.BuildCommands = image, outputs, cmds
	if err := h.st.UpdateProject(context.Background(), p); err != nil {
		h.t.Fatal(err)
	}
}

func TestIsolatedBuild(t *testing.T) {
	rt := testRuntime(t)
	h := newHarness(t, true)
	box := buildbox.New(buildbox.Config{Runtime: rt, DefaultImage: testImage, CPUs: 1, Memory: "256m"})
	if err := box.Check(context.Background()); err != nil {
		t.Fatalf("%s works here but the check failed: %v", rt, err)
	}
	h.isolate(box)
	t.Setenv("FERRY_TEST_HOST_ONLY", "host-secret-value")

	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")
	db := h.dataDir + "/" + store.FileName
	probe := strings.Join([]string{
		// The data dir, its database and the SSH target's files do not exist in here.
		"if cat '" + db + "' >/dev/null 2>&1; then echo 'LEAK: read ferry.db'; exit 10; fi",
		"if [ -e '" + h.dataDir + "' ]; then echo 'LEAK: data dir visible'; exit 11; fi",
		"if [ -e '" + h.home + "' ]; then echo 'LEAK: other host paths visible'; exit 12; fi",
		// ferry's own environment does not come in; the FERRY_* build variables do.
		`if [ -n "$FERRY_TEST_HOST_ONLY" ]; then echo 'LEAK: host env'; exit 13; fi`,
		`[ "$FERRY_PROJECT" = demo ] && [ "$FERRY_SERVER" = production ] && [ -n "$FERRY_REVISION" ] || exit 14`,
		// It runs in the checkout, which it can write, and /tmp is writable.
		`[ "$(pwd)" = /build ] && [ -f app/index.php ] || exit 15`,
		`touch /tmp/scratch || exit 16`,
		"mkdir -p app/public/build && echo built-in-container > app/public/build/out.txt",
	}, "\n")
	h.setBuild("", []string{"public/build"}, store.Command{Name: "probe", Run: probe})

	// Each probe exits non-zero on a leak, which would fail the build.
	d := h.deploy("main")
	expectSucceeded(t, h, d)
	h.mustRemote("public/build/out.txt", "built-in-container\n")
	log := h.log(d.ID)
	if !strings.Contains(log, "starting build container ("+rt+", image "+testImage+")") ||
		!strings.Contains(log, "build container removed") || strings.Contains(log, "workspace cleanup:") {
		t.Errorf("log:\n%s", log)
	}
	h.noContainers(rt)

	// A timeout kills the whole build: nothing keeps running after.
	h.setBuild(testImage, nil, store.Command{Name: "hang", Run: "sleep 300 & sleep 300", Timeout: time.Second})
	d = h.deploy("main")
	if d.Status != store.StatusFailed || d.FailedStep != StepBuild || !strings.Contains(d.Error, "timed out") {
		t.Fatalf("hang: %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
	h.noContainers(rt)

	// A failing command fails the build with its status.
	h.setBuild(testImage, nil, store.Command{Name: "fail", Run: "exit 3"})
	if d = h.deploy("main"); d.FailedStep != StepBuild || !strings.Contains(d.Error, "status 3") {
		t.Errorf("fail: %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
	h.noContainers(rt)
}

// noContainers fails if any ferry build container is left.
func (h *harness) noContainers(rt string) {
	h.t.Helper()
	out, err := exec.Command(rt, "ps", "-a", "-q", "--filter", "label="+buildbox.Label).Output()
	if err != nil {
		h.t.Fatal(err)
	}
	if ids := strings.Fields(string(out)); len(ids) != 0 {
		_ = exec.Command(rt, append([]string{"rm", "-f"}, ids...)...).Run()
		h.t.Errorf("%d build container(s) left behind", len(ids))
	}
}

func TestIsolatedBuild_RuntimeUnavailable(t *testing.T) {
	h := newHarness(t, true)
	box := buildbox.New(buildbox.Config{Runtime: "ferry-no-such-runtime", DefaultImage: testImage, CPUs: 1, Memory: "1g"})
	box.StartCheck()
	h.isolate(box)
	h.src.Write("app/index.php", "v1")
	h.src.Commit("one")

	// Without build commands the project keeps deploying.
	expectSucceeded(t, h, h.deploy("main"))

	h.setBuild("", nil, store.Command{Name: "deps", Run: "true"})
	d := h.deploy("main")
	if d.Status != store.StatusFailed || d.FailedStep != StepBuild || !strings.Contains(d.Error, "build isolation unavailable") ||
		!strings.Contains(d.Error, "not installed") {
		t.Errorf("deploy = %s at %q: %s", d.Status, d.FailedStep, d.Error)
	}
}
