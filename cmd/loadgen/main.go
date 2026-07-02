// Command loadgen fires HTTP requests at a target at an exact, configurable
// rate for a fixed wall-clock duration, streaming per-request results to CSV.
//
// Two modes:
//
//	Config mode (default): reads config.yaml and, for every rps value, runs
//	one test against nginx and one against Apache.
//	  go run ./cmd/loadgen
//	  go run ./cmd/loadgen --config config.yaml
//
//	One-off mode: set --rps and --target for a single ad-hoc run.
//	  go run ./cmd/loadgen --rps 5000 --target http://localhost:80 \
//	      --duration 30s --output results/nginx_5000
//
// Design notes:
//   - Rate is enforced with golang.org/x/time/rate for any integer RPS.
//   - A fixed duration (not a request count) bounds each run, so every tier
//     is directly comparable on wall-clock time.
//   - A shared http.Client with a large idle-connection pool keeps the
//     generator from bottlenecking on TCP/TLS handshakes.
//   - Results stream through a channel to a single writer goroutine, so
//     memory stays flat even at millions of requests.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loadtest-suite/internal/config"

	"golang.org/x/time/rate"
)

func main() {
	var (
		cfgPath  = flag.String("config", "config.yaml", "path to test-plan config")
		rps      = flag.Int("rps", 0, "one-off mode: requests per second (requires --target)")
		target   = flag.String("target", "", "one-off mode: target base URL (requires --rps)")
		server   = flag.String("server", "", "one-off mode: label for the run dir (default derived)")
		duration = flag.String("duration", "", "one-off mode: run duration (default from config or 60s)")
		output   = flag.String("output", "", "one-off mode: run directory for requests.csv")
		workers  = flag.Int("workers", 0, "worker goroutines (0 = auto-size from rps)")
		timeout  = flag.Duration("timeout", 30*time.Second, "per-request timeout")
	)
	flag.Parse()

	// Ctrl-C cancels the current run cleanly (CSV is flushed on the way out).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *rps != 0 || *target != "" {
		if err := runOneOff(ctx, *rps, *target, *server, *duration, *output, *workers, *timeout); err != nil {
			log.Fatalf("loadgen: %v", err)
		}
		return
	}

	if err := runFromConfig(ctx, *cfgPath, *workers, *timeout); err != nil {
		log.Fatalf("loadgen: %v", err)
	}
}

// runFromConfig loops every rps value over both targets.
func runFromConfig(ctx context.Context, cfgPath string, workers int, timeout time.Duration) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	log.Printf("plan: duration=%s rps=%v targets=nginx,apache output=%s",
		cfg.Duration, cfg.RPSValues, cfg.OutputDir)

	for _, rps := range cfg.RPSValues {
		for _, t := range cfg.Targets() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			spec := runSpec{
				name:     t.Name,
				url:      t.URL,
				rps:      rps,
				duration: cfg.Duration,
				runDir:   cfg.RunDir(t.Name, rps),
				workers:  workers,
				timeout:  timeout,
			}
			if err := runTest(ctx, spec); err != nil {
				return fmt.Errorf("%s @ %d rps: %w", t.Name, rps, err)
			}
		}
	}
	return nil
}

// runOneOff handles a single ad-hoc run driven purely by flags.
func runOneOff(ctx context.Context, rps int, target, server, durStr, output string, workers int, timeout time.Duration) error {
	if rps <= 0 || target == "" {
		return fmt.Errorf("one-off mode requires both --rps > 0 and --target")
	}
	dur := 60 * time.Second
	if durStr != "" {
		d, err := time.ParseDuration(durStr)
		if err != nil {
			return fmt.Errorf("invalid --duration: %w", err)
		}
		dur = d
	}
	if server == "" {
		server = "oneoff"
	}
	runDir := output
	if runDir == "" {
		runDir = filepath.Join("results", fmt.Sprintf("%s_%d", server, rps))
	}
	return runTest(ctx, runSpec{
		name: server, url: target, rps: rps, duration: dur,
		runDir: runDir, workers: workers, timeout: timeout,
	})
}

// runSpec fully describes one test run.
type runSpec struct {
	name     string
	url      string
	rps      int
	duration time.Duration
	runDir   string
	workers  int
	timeout  time.Duration
}

// result is one recorded request. Kept tiny so the channel stays cheap.
type result struct {
	startUnixNano int64
	status        int    // 0 means the request errored before a response
	latency       time.Duration
	reason        string // short error category; "" on success
}

// runTest executes a single (target, rps) run and streams results to CSV.
func runTest(ctx context.Context, s runSpec) error {
	if err := os.MkdirAll(s.runDir, 0o755); err != nil {
		return fmt.Errorf("create run dir: %w", err)
	}
	csvPath := filepath.Join(s.runDir, "requests.csv")

	workers := s.workers
	if workers <= 0 {
		workers = autoWorkers(s.rps)
	}

	log.Printf("run: %-6s %s @ %d rps for %s (workers=%d) -> %s",
		s.name, s.url, s.rps, s.duration, workers, csvPath)

	// Shared client with a generous connection pool so handshakes don't
	// throttle the generator itself.
	transport := &http.Transport{
		MaxIdleConns:        0, // unlimited
		MaxIdleConnsPerHost: workers + 100,
		MaxConnsPerHost:     0, // unlimited
		IdleConnTimeout:     90 * time.Second,
	}
	client := &http.Client{Transport: transport, Timeout: s.timeout}
	defer transport.CloseIdleConnections()

	// Writer goroutine: the only thing that touches the file.
	results := make(chan result, 1<<16)
	writerDone := make(chan error, 1)
	go writeResults(csvPath, results, writerDone)

	// Rate limiter. Burst = 1 so requests are paced evenly across the run
	// with no initial one-second surge — the total count stays within ±1 of
	// rps*duration, which is what "exact requests/sec" requires here.
	limiter := rate.NewLimiter(rate.Limit(s.rps), 1)

	// Each run is bounded by wall-clock duration, not request count.
	runCtx, cancel := context.WithTimeout(ctx, s.duration)
	defer cancel()

	var sent, completed, errors int64

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if err := limiter.Wait(runCtx); err != nil {
					return // duration elapsed or interrupted
				}
				atomic.AddInt64(&sent, 1)
				start := time.Now()
				status, reason := doRequest(runCtx, client, s.url)
				lat := time.Since(start)
				if status == 0 {
					atomic.AddInt64(&errors, 1)
				}
				atomic.AddInt64(&completed, 1)
				// Non-blocking-ish: the buffered channel + fast writer keep
				// this from stalling workers under normal conditions.
				results <- result{startUnixNano: start.UnixNano(), status: status, latency: lat, reason: reason}
			}
		}()
	}

	wg.Wait()
	close(results)
	if err := <-writerDone; err != nil {
		return fmt.Errorf("writing csv: %w", err)
	}

	secs := s.duration.Seconds()
	log.Printf("done: %-6s @ %d rps | sent=%d completed=%d errors=%d | achieved≈%.0f rps",
		s.name, s.rps, sent, completed, errors, float64(completed)/secs)
	return nil
}

// doRequest performs one GET, drains the body (so the connection is reusable),
// and returns the status code plus a short error reason. On success the reason
// is empty; on a transport error the status is 0 and the reason is one of a
// small set of categories (see classifyErr) for easy aggregation.
func doRequest(ctx context.Context, client *http.Client, url string) (int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "bad_request"
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, classifyErr(err)
	}
	// Draining fully lets the keep-alive connection be reused.
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, ""
}

// classifyErr maps a transport error to a compact, comma-free category so the
// CSV stays easy to parse and tally. Order matters: check the specific,
// wrapped sentinel errors before falling back to string matching.
func classifyErr(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout" // exceeded the client's per-request timeout
	case errors.Is(err, context.Canceled):
		return "canceled" // run duration ended mid-flight
	case errors.Is(err, syscall.ECONNREFUSED):
		return "conn_refused" // server accept queue full / not listening
	case errors.Is(err, syscall.ECONNRESET):
		return "conn_reset" // peer reset an established connection
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return "no_local_ports" // ephemeral port exhaustion on the client
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof" // server closed connection before responding
	}
	// net.Error timeouts that aren't the context deadline (e.g. dial timeout).
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "net_timeout"
	}
	// Last-resort substring checks for messages without a clean sentinel.
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection reset"):
		return "conn_reset"
	case strings.Contains(msg, "connection refused"):
		return "conn_refused"
	case strings.Contains(msg, "EOF"):
		return "eof"
	case strings.Contains(msg, "broken pipe"):
		return "broken_pipe"
	case strings.Contains(msg, "no route to host"):
		return "no_route"
	}
	return "other"
}

// writeResults owns the CSV file and drains the results channel until closed.
// A large bufio buffer keeps syscalls infrequent at high RPS.
func writeResults(path string, results <-chan result, done chan<- error) {
	f, err := os.Create(path)
	if err != nil {
		done <- err
		return
	}
	bw := bufio.NewWriterSize(f, 1<<20) // 1 MiB

	if _, err := bw.WriteString("timestamp_unix_ns,status,latency_ms,error\n"); err != nil {
		f.Close()
		done <- err
		return
	}

	buf := make([]byte, 0, 80)
	for r := range results {
		buf = buf[:0]
		buf = strconv.AppendInt(buf, r.startUnixNano, 10)
		buf = append(buf, ',')
		buf = strconv.AppendInt(buf, int64(r.status), 10)
		buf = append(buf, ',')
		// latency in milliseconds, 3 decimal places
		ms := float64(r.latency.Microseconds()) / 1000.0
		buf = strconv.AppendFloat(buf, ms, 'f', 3, 64)
		buf = append(buf, ',')
		buf = append(buf, r.reason...) // empty on success
		buf = append(buf, '\n')
		if _, err := bw.Write(buf); err != nil {
			f.Close()
			done <- err
			return
		}
	}

	if err := bw.Flush(); err != nil {
		f.Close()
		done <- err
		return
	}
	done <- f.Close()
}

// autoWorkers picks a worker count large enough that the pool, not the
// generator, is rarely the bottleneck: roughly rps/5 concurrent in-flight
// requests, clamped to a sane range.
func autoWorkers(rps int) int {
	w := rps / 5
	if w < 256 {
		w = 256
	}
	if w > 8000 {
		w = 8000
	}
	return w
}
