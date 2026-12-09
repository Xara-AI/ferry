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
