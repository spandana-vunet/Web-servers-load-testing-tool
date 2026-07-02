// Command run is the orchestrator that ties loadgen and monitor together for
// an unattended sweep. It reads config.yaml and, for every rps value × each
// server, starts the monitor (a separate process, under sudo so it can read
// /proc/<pid>/io) and the load generator against the same run directory.
//
//	make build          # builds bin/{loadgen,monitor,report,run}
//	./bin/run                        # full sweep from config.yaml
//	./bin/run --config config.yaml
//	./bin/run --no-monitor           # loadgen only (skip resource sampling)
//	./bin/run --no-sudo              # don't prefix monitor with sudo
//
// It handles the ordering gotcha directly: the run directory is created by the
// invoking user BEFORE the sudo monitor starts, so loadgen (non-root) can still
// write requests.csv into it.
package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"flag"

	"loadtest-suite/internal/config"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to test-plan config")
	noMonitor := flag.Bool("no-monitor", false, "skip the resource monitor")
	noSudo := flag.Bool("no-sudo", false, "do not prefix monitor with sudo")
	interval := flag.Duration("monitor-interval", 3*time.Second, "monitor sample interval")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("run: %v", err)
	}

	loadgenBin, monitorBin, err := siblingBins(*noMonitor)
	if err != nil {
		log.Fatalf("run: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("run: sweep rps=%v duration=%s targets=nginx,apache monitor=%t",
		cfg.RPSValues, cfg.Duration, !*noMonitor)

	for _, rps := range cfg.RPSValues {
		for _, t := range cfg.Targets() {
			if ctx.Err() != nil {
				log.Printf("run: interrupted")
				return
			}
			if err := oneRun(ctx, cfg, t, rps, loadgenBin, monitorBin, *interval, *noMonitor, *noSudo); err != nil {
				log.Fatalf("run: %s @ %d rps: %v", t.Name, rps, err)
			}
		}
	}
	log.Printf("run: sweep complete — generate the report with ./bin/report")
}

func oneRun(ctx context.Context, cfg *config.Config, t config.Target, rps int,
	loadgenBin, monitorBin string, interval time.Duration, noMonitor, noSudo bool) error {

	runDir := cfg.RunDir(t.Name, rps)
	// Create as the invoking (non-root) user BEFORE launching sudo monitor,
	// so loadgen can write requests.csv into a dir it owns.
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return fmt.Errorf("create run dir: %w", err)
	}

	port, err := portOf(t.URL)
	if err != nil {
		return err
	}
	log.Printf("=== %s @ %d rps (port %d) -> %s ===", t.Name, rps, port, runDir)

	// Start the monitor first so it captures a baseline, then wait ~1s before
	// firing load. Give it a little extra duration to cover startup + cooldown.
	var mon *exec.Cmd
	if !noMonitor {
		monDur := cfg.Duration + 2*time.Second
		args := []string{
			monitorBin,
			"--port", fmt.Sprint(port),
			"--output", runDir,
			"--interval", interval.String(),
			"--duration", monDur.String(),
		}
		name := args[0]
		rest := args[1:]
		if !noSudo {
			name = "sudo"
			rest = append([]string{"-n"}, args...)
		}
		mon = exec.CommandContext(ctx, name, rest...)
		mon.Stdout, mon.Stderr = os.Stdout, os.Stderr
		if err := mon.Start(); err != nil {
			return fmt.Errorf("start monitor: %w", err)
		}
		time.Sleep(1 * time.Second)
	}

	// Run loadgen in the foreground for the configured duration.
	lg := exec.CommandContext(ctx, loadgenBin,
		"--rps", fmt.Sprint(rps),
		"--target", t.URL,
		"--server", t.Name,
		"--duration", cfg.Duration.String(),
		"--output", runDir,
	)
	lg.Stdout, lg.Stderr = os.Stdout, os.Stderr
	lgErr := lg.Run()

	// Let the monitor finish its own timed run (it outlives loadgen slightly).
	if mon != nil {
		if err := mon.Wait(); err != nil && ctx.Err() == nil {
			log.Printf("run: monitor exited: %v", err)
		}
	}
	if lgErr != nil {
		return fmt.Errorf("loadgen: %w", lgErr)
	}
	return nil
}

// portOf extracts the TCP port from a base URL, defaulting by scheme.
func portOf(raw string) (int, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, fmt.Errorf("parse target %q: %w", raw, err)
	}
	if p := u.Port(); p != "" {
		var n int
		fmt.Sscanf(p, "%d", &n)
		return n, nil
	}
	switch u.Scheme {
	case "https":
		return 443, nil
	default:
		return 80, nil
	}
}

// siblingBins locates the loadgen (and optionally monitor) binaries next to
// this executable.
func siblingBins(noMonitor bool) (loadgen, monitor string, err error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	dir := filepath.Dir(exe)
	loadgen = filepath.Join(dir, "loadgen")
	monitor = filepath.Join(dir, "monitor")
	if _, e := os.Stat(loadgen); e != nil {
		return "", "", fmt.Errorf("loadgen binary not found at %s (run `make build`)", loadgen)
	}
	if !noMonitor {
		if _, e := os.Stat(monitor); e != nil {
			return "", "", fmt.Errorf("monitor binary not found at %s (run `make build`)", monitor)
		}
	}
	return loadgen, monitor, nil
}
