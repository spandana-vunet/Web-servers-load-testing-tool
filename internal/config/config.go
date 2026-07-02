// Package config loads and validates the shared test-plan file (config.yaml)
// used by all three binaries: loadgen, monitor, and report.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// Config mirrors config.yaml. Duration is parsed from a Go duration string
// (e.g. "60s", "2m") into a time.Duration for convenience.
type Config struct {
	TargetNginx  string        `yaml:"target_nginx"`
	TargetApache string        `yaml:"target_apache"`
	Duration     time.Duration `yaml:"-"`
	RawDuration  string        `yaml:"duration"`
	RPSValues    []int         `yaml:"rps_values"`
	OutputDir    string        `yaml:"output_dir"`
}

// Target pairs a human-readable server name with its base URL. loadgen and
// report both iterate over these so the two "nginx" / "apache" labels stay
// in one place.
type Target struct {
	Name string // "nginx" or "apache" — used in results/<server>_<rps>
	URL  string
}

// Targets returns the servers to test, in a stable order.
func (c *Config) Targets() []Target {
	return []Target{
		{Name: "nginx", URL: c.TargetNginx},
		{Name: "apache", URL: c.TargetApache},
	}
}

// RunDir is the canonical output folder for one (server, rps) combination:
// results/<server>_<rps>. Every binary derives its paths from this so
// loadgen, monitor, and report never disagree about where files live.
func (c *Config) RunDir(server string, rps int) string {
	return filepath.Join(c.OutputDir, fmt.Sprintf("%s_%d", server, rps))
}

// Load reads, parses, and validates config.yaml at the given path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	if err := c.finalize(); err != nil {
		return nil, err
	}
	return &c, nil
}

// finalize applies defaults, parses the duration, and validates.
func (c *Config) finalize() error {
	if c.OutputDir == "" {
		c.OutputDir = "results"
	}
	if c.RawDuration == "" {
		c.RawDuration = "60s"
	}

	d, err := time.ParseDuration(c.RawDuration)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", c.RawDuration, err)
	}
	if d <= 0 {
		return fmt.Errorf("duration must be positive, got %q", c.RawDuration)
	}
	c.Duration = d

	if c.TargetNginx == "" || c.TargetApache == "" {
		return fmt.Errorf("both target_nginx and target_apache must be set")
	}
	for _, t := range c.Targets() {
		if _, err := url.ParseRequestURI(t.URL); err != nil {
			return fmt.Errorf("invalid %s URL %q: %w", t.Name, t.URL, err)
		}
	}

	if len(c.RPSValues) == 0 {
		return fmt.Errorf("rps_values must contain at least one value")
	}
	for _, rps := range c.RPSValues {
		if rps <= 0 {
			return fmt.Errorf("rps values must be positive, got %d", rps)
		}
	}

	return nil
}
