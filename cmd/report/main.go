// Command report reads the test plan (config.yaml), parses every
// results/<server>_<rps>/{requests.csv,monitor.csv} that exists, and writes a
// single self-contained reports/final_report.html in a sectioned, table-based
// layout (throughput, errors, latency, latency distribution, status codes, and
// per-process + whole-machine resource usage).
//
//	go run ./cmd/report
//	go run ./cmd/report --config config.yaml --out reports/final_report.html
//
// requests.csv is streamed into a fixed-resolution histogram so memory stays
// flat regardless of how many millions of rows a high-RPS run produced.
package main

import (
	"bufio"
	"flag"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"loadtest-suite/internal/config"
)

const (
	binWidthMs = 0.05    // latency histogram resolution (50µs — resolves sub-ms localhost latencies)
	maxBins    = 1200000 // 0.05ms * 1.2M = 60s of latency coverage (~9.6 MB int64 slice)
)

// distEdges define the upper bounds (ms) of the latency-distribution bands.
var distEdges = []float64{1, 5, 10, 50, 100, 500, 1000}

var distLabels = []string{"<1ms", "1-5ms", "5-10ms", "10-50ms", "50-100ms", "100-500ms", "500ms-1s", "≥1s"}

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to test-plan config")
	outPath := flag.String("out", "", "output HTML path (default reports/final_report.html)")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("report: %v", err)
	}
	out := *outPath
	if out == "" {
		out = filepath.Join("reports", "final_report.html")
	}

	page := buildPage(cfg)
	if len(page.Rows) == 0 {
		log.Fatalf("report: no result files found under %s (run loadgen/monitor first)", cfg.OutputDir)
	}
	if err := writeHTML(out, page); err != nil {
		log.Fatalf("report: %v", err)
	}
	log.Printf("report: wrote %s (%d runs)", out, len(page.Rows))
}

// ---- flattened view model consumed by the template ----

type Page struct {
	Title       string
	NginxURL    string
	ApacheURL   string
	DurationSec float64
	Cores       int // machine logical cores — the CPU ceiling for these processes
	Tiers       []int
	Rows        []*Row // one per (tier, server), tier-major then nginx,apache
	ReasonKeys  []string // union of error reasons seen, sorted; empty for old CSVs
}

type Row struct {
	RPS    int
	Server string // "nginx" / "apache"

	// throughput & errors
	Total       int64
	Achieved    float64
	MeasuredSec float64
	Errors      int64
	ErrRate     float64

	// latency (ms)
	LatAvg, LatMin, P50, P90, P99, LatMax float64

	// latency distribution — % of requests in each band (aligned to distLabels)
	DistPct []float64

	// status buckets
	S2xx, S3xx, S4xx, S5xx, SErr int64

	// transport-error reasons (from loadgen's error column; empty for old CSVs)
	Reasons map[string]int64

	// resources (blank/zero when no monitor.csv)
	HasMonitor  bool
	WorkersMax  int
	ProcCPUMin  float64
	ProcCPUAvg  float64
	ProcCPUMax  float64
	// CPU expressed as cores (percent/100) and peak as % of the whole machine
	ProcCoresMin, ProcCoresAvg, ProcCoresMax float64
	PeakMachinePct                           float64
	ProcRSSAvg  float64 // MB
	ProcRSSMax  float64
	ProcDWAvg   float64 // KB/s
	ProcDWMax   float64
	MachCPUAvg  float64
	MachCPUMax  float64
	MemAvg      float64 // MB
	MemMax      float64
	MachDWAvg   float64
	MachDWMax   float64
}

func buildPage(cfg *config.Config) *Page {
	page := &Page{
		Title:       "nginx vs Apache — Load Test Report",
		NginxURL:    cfg.TargetNginx,
		ApacheURL:   cfg.TargetApache,
		DurationSec: cfg.Duration.Seconds(),
		Cores:       runtime.NumCPU(),
	}
	// Discover tiers from the results directory rather than config, so the
	// report always reflects the data actually on disk (config's rps_values
	// may have changed since these runs were produced).
	rpsList := discoverTiers(cfg.OutputDir)
	page.Tiers = rpsList

	for _, rps := range rpsList {
		for _, t := range cfg.Targets() {
			dir := cfg.RunDir(t.Name, rps)
			row := loadRun(t.Name, rps, dir)
			if row == nil {
				log.Printf("report: skipping %s (no requests.csv)", dir)
				continue
			}
			// Derive cores from CPU% (100% == 1 core) and peak as % of machine.
			row.ProcCoresMin = row.ProcCPUMin / 100
			row.ProcCoresAvg = row.ProcCPUAvg / 100
			row.ProcCoresMax = row.ProcCPUMax / 100
			if page.Cores > 0 {
				row.PeakMachinePct = row.ProcCPUMax / float64(page.Cores)
			}
			page.Rows = append(page.Rows, row)
		}
	}

	// Collect the union of error reasons across all runs for the breakdown table.
	seen := map[string]bool{}
	for _, r := range page.Rows {
		for k := range r.Reasons {
			seen[k] = true
		}
	}
	for k := range seen {
		page.ReasonKeys = append(page.ReasonKeys, k)
	}
	sort.Strings(page.ReasonKeys)

	// Report the measured per-run duration (from the data), not config's value.
	if len(page.Rows) > 0 {
		page.DurationSec = page.Rows[0].MeasuredSec
	}
	return page
}

// discoverTiers scans the output directory for <server>_<rps> folders and
// returns the sorted set of distinct rps values found.
func discoverTiers(outputDir string) []int {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return nil
	}
	set := map[int]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		i := strings.LastIndexByte(e.Name(), '_')
		if i < 0 {
			continue
		}
		if rps, err := strconv.Atoi(e.Name()[i+1:]); err == nil {
			set[rps] = true
		}
	}
	out := make([]int, 0, len(set))
	for rps := range set {
		out = append(out, rps)
	}
	sort.Ints(out)
	return out
}

// loadRun parses one run directory into a Row. Returns nil if requests.csv is missing.
func loadRun(server string, rps int, dir string) *Row {
	reqPath := filepath.Join(dir, "requests.csv")
	if _, err := os.Stat(reqPath); err != nil {
		return nil
	}
	row := &Row{RPS: rps, Server: server}
	if err := parseRequests(reqPath, row); err != nil {
		log.Printf("report: %s: %v", reqPath, err)
		return nil
	}
	monPath := filepath.Join(dir, "monitor.csv")
	if _, err := os.Stat(monPath); err == nil {
		if err := parseMonitor(monPath, row); err != nil {
			log.Printf("report: %s: %v", monPath, err)
		} else {
			row.HasMonitor = true
		}
	}
	return row
}

// parseRequests streams requests.csv into a histogram + status tally.
func parseRequests(path string, row *Row) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	sc.Scan() // header

	hist := make([]int64, maxBins)
	var count int64
	var sum, min, max float64
	min = -1
	var tsMin, tsMax int64 // request-start timestamp span, for achieved-RPS

	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		c1 := strings.IndexByte(line, ',')
		if c1 < 0 {
			continue
		}
		c2 := strings.IndexByte(line[c1+1:], ',')
		if c2 < 0 {
			continue
		}
		c2 += c1 + 1
		if ts, err := strconv.ParseInt(line[:c1], 10, 64); err == nil {
			if count == 0 || ts < tsMin {
				tsMin = ts
			}
			if ts > tsMax {
				tsMax = ts
			}
		}
		st, _ := strconv.Atoi(line[c1+1 : c2])
		// latency runs to the next comma (the optional error column) or EOL,
		// so this parses both the old 3-column and new 4-column formats.
		latStr := line[c2+1:]
		reason := ""
		if c3 := strings.IndexByte(latStr, ','); c3 >= 0 {
			reason = latStr[c3+1:]
			latStr = latStr[:c3]
		}
		lat, _ := strconv.ParseFloat(latStr, 64)
		if reason != "" {
			if row.Reasons == nil {
				row.Reasons = map[string]int64{}
			}
			row.Reasons[reason]++
		}

		count++
		switch {
		case st == 0:
			row.SErr++
			row.Errors++
		case st >= 500:
			row.S5xx++
			row.Errors++
		case st >= 400:
			row.S4xx++
			row.Errors++
		case st >= 300:
			row.S3xx++
		default:
			row.S2xx++
		}
		sum += lat
		if min < 0 || lat < min {
			min = lat
		}
		if lat > max {
			max = lat
		}
		b := int(lat / binWidthMs)
		if b >= maxBins {
			b = maxBins - 1
		}
		if b < 0 {
			b = 0
		}
		hist[b]++
	}
	if err := sc.Err(); err != nil {
		return err
	}

	row.Total = count
	// Achieved RPS and run duration come from the actual timestamp span, so
	// they're correct regardless of what config.yaml currently says.
	row.MeasuredSec = float64(tsMax-tsMin) / 1e9
	if row.MeasuredSec > 0 {
		row.Achieved = float64(count) / row.MeasuredSec
	}
	if count == 0 {
		return nil
	}
	row.ErrRate = 100 * float64(row.Errors) / float64(count)
	if min < 0 {
		min = 0
	}
	row.LatMin, row.LatMax, row.LatAvg = min, max, sum/float64(count)
	row.P50 = percentile(hist, count, 0.50)
	row.P90 = percentile(hist, count, 0.90)
	row.P99 = percentile(hist, count, 0.99)
	row.DistPct = distribution(hist, count)
	return nil
}

// percentile finds the p-quantile latency (ms) from the histogram.
func percentile(hist []int64, count int64, p float64) float64 {
	target := int64(p * float64(count))
	var cum int64
	for i, c := range hist {
		cum += c
		if cum >= target {
			return float64(i) * binWidthMs
		}
	}
	return float64(len(hist)-1) * binWidthMs
}

// distribution returns the % of requests falling in each latency band.
func distribution(hist []int64, count int64) []float64 {
	bands := make([]int64, len(distLabels))
	for i, c := range hist {
		if c == 0 {
			continue
		}
		latMs := float64(i) * binWidthMs
		band := len(distEdges) // default: last (>= biggest edge)
		for e, edge := range distEdges {
			if latMs < edge {
				band = e
				break
			}
		}
		bands[band] += c
	}
	pct := make([]float64, len(bands))
	for i, b := range bands {
		pct[i] = 100 * float64(b) / float64(count)
	}
	return pct
}

// parseMonitor loads the (small) monitor.csv and reduces it to min/avg/max.
func parseMonitor(path string, row *Row) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Scan() // header

	var machCPU, procCPU, mem, procRSS, machDW, procDW stat
	var workersMax int
	for sc.Scan() {
		fields := strings.Split(sc.Text(), ",")
		if len(fields) < 11 {
			continue
		}
		machCPU.add(parseF(fields[1]))
		mem.add(parseF(fields[2]) / 1024.0) // KB -> MB
		machDW.add(parseF(fields[5]))
		if w := int(parseF(fields[6])); w > workersMax {
			workersMax = w
		}
		pc := parseF(fields[7])
		if pc >= 0 && pc <= 1e6 { // clamp legacy underflow garbage
			procCPU.add(pc)
		}
		procRSS.add(parseF(fields[8]) / 1024.0) // KB -> MB
		procDW.add(parseF(fields[10]))
	}
	if err := sc.Err(); err != nil {
		return err
	}

	row.WorkersMax = workersMax
	row.MachCPUAvg, row.MachCPUMax = machCPU.avg(), machCPU.max
	row.ProcCPUMin, row.ProcCPUAvg, row.ProcCPUMax = procCPU.min, procCPU.avg(), procCPU.max
	row.MemAvg, row.MemMax = mem.avg(), mem.max
	row.ProcRSSAvg, row.ProcRSSMax = procRSS.avg(), procRSS.max
	row.MachDWAvg, row.MachDWMax = machDW.avg(), machDW.max
	row.ProcDWAvg, row.ProcDWMax = procDW.avg(), procDW.max
	return nil
}

// stat accumulates min/avg/max over a series.
type stat struct {
	sum, min, max float64
	n             int
}

func (s *stat) add(v float64) {
	if s.n == 0 {
		s.min, s.max = v, v
	} else {
		if v > s.max {
			s.max = v
		}
		if v < s.min {
			s.min = v
		}
	}
	s.sum += v
	s.n++
}
func (s *stat) avg() float64 {
	if s.n == 0 {
		return 0
	}
	return s.sum / float64(s.n)
}

func parseF(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v
}
