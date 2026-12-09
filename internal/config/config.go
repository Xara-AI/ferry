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
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the root ferry configuration, mirroring ferry.yaml.
type Config struct {
	DataDir      string `yaml:"data_dir"`
	Listen       string `yaml:"listen"`
	PublicURL    string `yaml:"public_url"`    // used to build the GitHub webhook URL shown in the API
	LogLevel     string `yaml:"log_level"`     // debug|info|warn|error; structured JSON lines to stdout
	Concurrency  int    `yaml:"concurrency"`   // deploys running at once, across all servers
	LogRetention int    `yaml:"log_retention"` // deployments kept per server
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
	case !validLogLevels[c.LogLevel]:
		return fmt.Errorf("log_level must be one of debug|info|warn|error, got %q", c.LogLevel)
	}
	return nil
}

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
