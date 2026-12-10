package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoad_Defaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8090" || cfg.Concurrency != 2 || cfg.LogRetention != 200 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestLoad_FileThenEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ferry.yaml")
	yaml := "data_dir: /x\nconcurrency: 4\npublic_url: https://ferry.example.com/\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FERRY_CONCURRENCY", "7")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != "/x" {
		t.Errorf("data_dir = %q", cfg.DataDir)
	}
	if cfg.Concurrency != 7 {
		t.Errorf("concurrency = %d, want env override 7", cfg.Concurrency)
	}
	if cfg.PublicURL != "https://ferry.example.com" {
		t.Errorf("public_url = %q, want trailing slash trimmed", cfg.PublicURL)
	}
}

func TestLoad_MissingFileIsFine(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	cfg := Default()
	cfg.Concurrency = 0
	if err := cfg.Validate(); err == nil {
		t.Error("want error for concurrency 0")
	}
	cfg = Default()
	cfg.LogLevel = "loud"
	if err := cfg.Validate(); err == nil {
		t.Error("want error for bad log level")
	}
}

func TestBuilds(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if b := cfg.Builds; b.Isolation != IsolationNone || b.Runtime != "podman" || b.CPUs != 2 || b.Memory != "2g" ||
		b.DefaultImage != "docker.io/library/php:8.3-cli" {
		t.Errorf("defaults = %+v", b)
	}

	path := filepath.Join(t.TempDir(), "ferry.yaml")
	yaml := "builds:\n  isolation: container\n  runtime: docker\n  default_image: docker.io/library/node:22\n  cpus: 0.5\n  memory: 512m\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FERRY_BUILDS_CPUS", "4")
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if b := cfg.Builds; b.Isolation != IsolationContainer || b.Runtime != "docker" || b.CPUs != 4 || b.Memory != "512m" ||
		b.DefaultImage != "docker.io/library/node:22" {
		t.Errorf("loaded = %+v", b)
	}

	for name, mut := range map[string]func(*Builds){
		"isolation": func(b *Builds) { b.Isolation = "vm" },
		"runtime":   func(b *Builds) { b.Runtime = "lxc" },
		"image":     func(b *Builds) { b.Isolation, b.DefaultImage = IsolationContainer, " " },
		"cpus":      func(b *Builds) { b.CPUs = 0 },
		"memory":    func(b *Builds) { b.Memory = "2 GB" },
	} {
		c := Default()
		mut(&c.Builds)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: want a validation error", name)
		}
	}
}

func TestTransferArchiveThreshold(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Transfer.ArchiveThreshold != DefaultArchiveThreshold {
		t.Errorf("default threshold = %d", cfg.Transfer.ArchiveThreshold)
	}
	path := filepath.Join(t.TempDir(), "ferry.yaml")
	if err := os.WriteFile(path, []byte("transfer:\n  archive_threshold: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(path); err != nil || cfg.Transfer.ArchiveThreshold != 0 {
		t.Errorf("file: %v %+v", err, cfg)
	}
	t.Setenv("FERRY_TRANSFER_ARCHIVE_THRESHOLD", "50")
	if cfg, err = Load(path); err != nil || cfg.Transfer.ArchiveThreshold != 50 {
		t.Errorf("env: %v %+v", err, cfg)
	}
	t.Setenv("FERRY_TRANSFER_ARCHIVE_THRESHOLD", "-1")
	if _, err := Load(path); err == nil {
		t.Error("negative threshold must be refused")
	}
}
