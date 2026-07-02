package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadValid(t *testing.T) {
	p := writeTemp(t, `
target_nginx: "http://localhost:80"
target_apache: "http://localhost:8080"
duration: "60s"
rps_values:
  - 10000
  - 20000
output_dir: "results"
`)
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Duration != 60*time.Second {
		t.Errorf("duration = %s, want 60s", c.Duration)
	}
	if len(c.RPSValues) != 2 || c.RPSValues[0] != 10000 {
		t.Errorf("rps_values = %v", c.RPSValues)
	}
	if got := c.RunDir("nginx", 10000); got != filepath.Join("results", "nginx_10000") {
		t.Errorf("RunDir = %s", got)
	}
	if len(c.Targets()) != 2 || c.Targets()[1].Name != "apache" {
		t.Errorf("Targets = %+v", c.Targets())
	}
}

func TestDefaults(t *testing.T) {
	p := writeTemp(t, `
target_nginx: "http://localhost:80"
target_apache: "http://localhost:8080"
rps_values: [500]
`)
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Duration != 60*time.Second {
		t.Errorf("default duration = %s, want 60s", c.Duration)
	}
	if c.OutputDir != "results" {
		t.Errorf("default output_dir = %s", c.OutputDir)
	}
}

func TestInvalid(t *testing.T) {
	cases := map[string]string{
		"no rps":       `target_nginx: "http://a"` + "\n" + `target_apache: "http://b"` + "\n" + `rps_values: []`,
		"bad duration": `target_nginx: "http://a"` + "\n" + `target_apache: "http://b"` + "\n" + `duration: "banana"` + "\n" + `rps_values: [1]`,
		"neg rps":      `target_nginx: "http://a"` + "\n" + `target_apache: "http://b"` + "\n" + `rps_values: [-5]`,
		"missing tgt":  `target_nginx: "http://a"` + "\n" + `rps_values: [1]`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeTemp(t, body)); err == nil {
				t.Errorf("expected error for %q", name)
			}
		})
	}
}
