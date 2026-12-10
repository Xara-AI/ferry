package buildbox

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func cfg(runtime string) Config {
	return Config{Runtime: runtime, DefaultImage: "docker.io/library/php:8.3-cli", CPUs: 1.5, Memory: "2g"}
}

// flagValues returns every value given to flag in args.
func flagValues(args []string, flag string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

func TestRunArgs(t *testing.T) {
	t.Setenv("FERRY_HOST_ONLY_SECRET", "must-not-pass")
	b := New(cfg("podman"))
	spec := Spec{DeploymentID: 42, Workspace: "/var/lib/ferry/work/42",
		Env: []string{"FERRY_PROJECT=site", "FERRY_REVISION=abc"}}
	args := b.RunArgs(spec, "ferry-build-42-x")
	line := strings.Join(args, " ")

	if args[0] != "run" || args[1] != "-d" || !slices.Contains(args, "ferry-build-42-x") {
		t.Errorf("args = %v", args)
	}
	// The checkout is the only mount, read-write at /build, which is also
	// the working directory; /tmp is a private tmpfs.
	if v := flagValues(args, "--volume"); !slices.Equal(v, []string{"/var/lib/ferry/work/42:/build:rw"}) {
		t.Errorf("volumes = %v", v)
	}
	for _, f := range []string{"-v", "--mount"} {
		if len(flagValues(args, f)) != 0 {
			t.Errorf("unexpected %s", f)
		}
	}
	if v := flagValues(args, "--workdir"); !slices.Equal(v, []string{"/build"}) {
		t.Errorf("workdir = %v", v)
	}
	if v := flagValues(args, "--tmpfs"); len(v) != 1 || !strings.HasPrefix(v[0], "/tmp:") {
		t.Errorf("tmpfs = %v", v)
	}
	// Limits and hardening.
	for flag, want := range map[string]string{"--cpus": "1.5", "--memory": "2g", "--memory-swap": "2g",
		"--pids-limit": "4096", "--security-opt": "no-new-privileges"} {
		if v := flagValues(args, flag); !slices.Equal(v, []string{want}) {
			t.Errorf("%s = %v, want %s", flag, v, want)
		}
	}
	// Only the FERRY_* variables given, by value; nothing from ferry's env.
	if v := flagValues(args, "--env"); !slices.Equal(v, spec.Env) {
		t.Errorf("env = %v", v)
	}
	if strings.Contains(line, "must-not-pass") || slices.Contains(args, "--env-host") {
		t.Error("ferry's environment leaks into the container")
	}
	// Network stays on (no --network flag), the default image is used, and
	// the container idles in sh until removed.
	if len(flagValues(args, "--network")) != 0 {
		t.Error("builds need the network")
	}
	n := len(args)
	if args[n-3] != "docker.io/library/php:8.3-cli" || args[n-2] != "-c" || args[n-4] != "sh" || args[n-5] != "--entrypoint" {
		t.Errorf("tail = %v", args[n-6:])
	}
	if len(flagValues(args, "--user")) != 0 {
		t.Error("rootless podman needs no --user")
	}
	if v := flagValues(args, "--label"); !slices.Contains(v, Label+"=1") || !slices.Contains(v, "ferry.deployment=42") {
		t.Errorf("labels = %v", v)
	}

	spec.Image = "docker.io/library/node:22"
	if args := b.RunArgs(spec, "n"); args[len(args)-3] != "docker.io/library/node:22" {
		t.Errorf("project image not used: %v", args)
	}
}

func TestRunArgs_DockerRunsAsFerry(t *testing.T) {
	b := New(cfg("docker"))
	args := b.RunArgs(Spec{DeploymentID: 1, Workspace: "/w"}, "n")
	want := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	if v := flagValues(args, "--user"); !slices.Equal(v, []string{want}) {
		t.Errorf("--user = %v, want %s", v, want)
	}
	if v := flagValues(args, "--env"); !slices.Equal(v, []string{"HOME=/tmp"}) {
		t.Errorf("env = %v", v)
	}
}

func TestExecArgs(t *testing.T) {
	got := ExecArgs("ferry-build-1-x", "composer install && npm ci")
	want := []string{"exec", "--workdir", "/build", "ferry-build-1-x", "sh", "-c", "composer install && npm ci"}
	if !slices.Equal(got, want) {
		t.Errorf("exec = %v", got)
	}
}

func TestCheck_MissingRuntimeRefusesBuilds(t *testing.T) {
	b := New(Config{Runtime: "ferry-no-such-runtime", DefaultImage: "x", CPUs: 1, Memory: "1g"})
	if done, _ := b.Status(); done {
		t.Fatal("done before the check ran")
	}
	err := b.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("check = %v", err)
	}
	if done, serr := b.Status(); !done || serr != err {
		t.Errorf("status = %v %v", done, serr)
	}
	if _, err := b.Start(context.Background(), Spec{DeploymentID: 1, Workspace: t.TempDir()}, nil); err == nil ||
		!strings.Contains(err.Error(), "build isolation unavailable") {
		t.Errorf("start = %v", err)
	}
}
