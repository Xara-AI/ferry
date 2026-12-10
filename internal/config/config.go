// Package config loads ferry configuration from a YAML file with FERRY_*
// environment variable overrides layered on top (env-first, for container
// and LXC deployment).
//
// The config file only holds what has to exist before the API does. All
// setup (projects, servers, notifications, tokens) lives in the database.
package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the root ferry configuration, mirroring ferry.yaml.
type Config struct {
	DataDir      string   `yaml:"data_dir"`
	Listen       string   `yaml:"listen"`
	PublicURL    string   `yaml:"public_url"`    // used to build the GitHub webhook URL shown in the API
	LogLevel     string   `yaml:"log_level"`     // debug|info|warn|error; structured JSON lines to stdout
	Concurrency  int      `yaml:"concurrency"`   // deploys running at once, across all servers
	LogRetention int      `yaml:"log_retention"` // deployments kept per server
	Builds       Builds   `yaml:"builds"`
	Transfer     Transfer `yaml:"transfer"`
}

// DefaultArchiveThreshold is the upload count from which a transfer ships
// one archive instead of one SFTP upload per file.
const DefaultArchiveThreshold = 200

// Transfer configures how files are shipped.
type Transfer struct {
	// ArchiveThreshold: servers in transfer_mode auto get one tar.gz when
	// a deployment uploads at least this many files. 0 disables archives
	// for them (transfer_mode archive still uses one).
	ArchiveThreshold int `yaml:"archive_threshold"`
}

// Build isolation modes.
const (
	IsolationNone      = "none"      // build commands run with sh -c on the ferry host (v0.1 behavior)
	IsolationContainer = "container" // each deployment's build runs in a throwaway container
)

// Builds configures where project build commands run.
type Builds struct {
	Isolation    string  `yaml:"isolation"`     // none | container
	Runtime      string  `yaml:"runtime"`       // podman | docker, when isolation is container
	DefaultImage string  `yaml:"default_image"` // used by projects without their own build_image
	CPUs         float64 `yaml:"cpus"`          // CPU limit per build container
	Memory       string  `yaml:"memory"`        // memory limit per build container, e.g. 2g, 512m
}

// Default returns the built-in default configuration.
func Default() *Config {
	return &Config{
		DataDir:      "./ferry-data",
		Listen:       ":8090",
		PublicURL:    "",
		LogLevel:     "info",
		Concurrency:  2,
		LogRetention: 200,
		Builds: Builds{
			Isolation:    IsolationNone,
			Runtime:      "podman",
			DefaultImage: "docker.io/library/php:8.3-cli",
			CPUs:         2,
			Memory:       "2g",
		},
		Transfer: Transfer{ArchiveThreshold: DefaultArchiveThreshold},
	}
}

// Load builds the effective configuration: defaults, overlaid with the YAML
// file at path (if path is non-empty and the file exists), overlaid with
// FERRY_* environment variables. path may be empty to skip file loading.
func Load(path string) (*Config, error) {
	cfg := Default()

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("read config %s: %w", path, err)
			}
		} else if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}

	if err := applyEnv(cfg); err != nil {
		return nil, fmt.Errorf("apply env overrides: %w", err)
	}
	cfg.PublicURL = strings.TrimRight(cfg.PublicURL, "/")

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate performs basic sanity checks on the effective configuration.
func (c *Config) Validate() error {
	switch {
	case c.DataDir == "":
		return fmt.Errorf("data_dir must not be empty")
	case c.Concurrency <= 0:
		return fmt.Errorf("concurrency must be > 0")
	case c.LogRetention <= 0:
		return fmt.Errorf("log_retention must be > 0")
	case c.Transfer.ArchiveThreshold < 0:
		return fmt.Errorf("transfer.archive_threshold must be >= 0 (0 disables archives)")
	case !validLogLevels[c.LogLevel]:
		return fmt.Errorf("log_level must be one of debug|info|warn|error, got %q", c.LogLevel)
	}
	b := c.Builds
	switch {
	case b.Isolation != IsolationNone && b.Isolation != IsolationContainer:
		return fmt.Errorf("builds.isolation must be none or container, got %q", b.Isolation)
	case b.Runtime != "podman" && b.Runtime != "docker":
		return fmt.Errorf("builds.runtime must be podman or docker, got %q", b.Runtime)
	case b.Isolation == IsolationContainer && strings.TrimSpace(b.DefaultImage) == "":
		return fmt.Errorf("builds.default_image must be set when builds.isolation is container")
	case b.CPUs <= 0:
		return fmt.Errorf("builds.cpus must be > 0")
	case !memoryRe.MatchString(b.Memory):
		return fmt.Errorf("builds.memory must be a size like 2g, 512m or 1073741824, got %q", b.Memory)
	}
	return nil
}

var memoryRe = regexp.MustCompile(`^[1-9][0-9]*[bkmg]?$`)

var validLogLevels = map[string]bool{"debug": true, "info": true, "warn": true, "error": true}

type envSpec struct {
	key string
	set func(v string) error
}

func applyEnv(cfg *Config) error {
	specs := []envSpec{
		{"FERRY_DATA_DIR", func(v string) error { cfg.DataDir = v; return nil }},
		{"FERRY_LISTEN", func(v string) error { cfg.Listen = v; return nil }},
		{"FERRY_PUBLIC_URL", func(v string) error { cfg.PublicURL = v; return nil }},
		{"FERRY_LOG_LEVEL", func(v string) error { cfg.LogLevel = v; return nil }},
		{"FERRY_CONCURRENCY", intSetter(&cfg.Concurrency)},
		{"FERRY_LOG_RETENTION", intSetter(&cfg.LogRetention)},
		{"FERRY_BUILDS_ISOLATION", func(v string) error { cfg.Builds.Isolation = v; return nil }},
		{"FERRY_BUILDS_RUNTIME", func(v string) error { cfg.Builds.Runtime = v; return nil }},
		{"FERRY_BUILDS_DEFAULT_IMAGE", func(v string) error { cfg.Builds.DefaultImage = v; return nil }},
		{"FERRY_BUILDS_CPUS", func(v string) error {
			f, err := strconv.ParseFloat(v, 64)
			cfg.Builds.CPUs = f
			return err
		}},
		{"FERRY_BUILDS_MEMORY", func(v string) error { cfg.Builds.Memory = v; return nil }},
		{"FERRY_TRANSFER_ARCHIVE_THRESHOLD", intSetter(&cfg.Transfer.ArchiveThreshold)},
	}
	for _, s := range specs {
		v, ok := os.LookupEnv(s.key)
		if !ok {
			continue
		}
		if err := s.set(v); err != nil {
			return fmt.Errorf("%s=%q: %w", s.key, v, err)
		}
	}
	return nil
}

func intSetter(dst *int) func(string) error {
	return func(v string) error {
		i, err := strconv.Atoi(v)
		if err != nil {
			return err
		}
		*dst = i
		return nil
	}
}
