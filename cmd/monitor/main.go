// Command monitor samples system and per-server resource usage during a load
// test, reading everything straight from /proc (no pidstat/iostat needed).
//
// It is meant to run as a SEPARATE process from loadgen so the generator's own
// CPU/RAM does not pollute the numbers. Start it just before a loadgen run with
// a matching --duration (or leave it running and Ctrl-C it).
//
// At every sample (default every 3s) it captures two scopes:
//
//	Whole machine : CPU%, RAM used/total, disk read/write throughput
//	                (/proc/stat, /proc/meminfo, /proc/diskstats)
//	Per-server    : the same, summed across the target server's master
//	                process AND all its worker children — re-detected each
//	                sample since workers spawn and die during a test
//	                (/proc/<pid>/stat, /proc/<pid>/status, /proc/<pid>/io)
//
// Selecting the target server (in order of preference):
//
//	--port 80                    # the process that OWNS the listening port
//	--pid 10165                  # or pin the master PID directly
//	--match "/usr/sbin/nginx"    # or a unique cmdline substring (fragile)
//
// --port is the reliable selector: it finds whichever process actually serves
// the target port and walks up to its master, so it can't be fooled by
// unrelated or duplicate nginx/httpd instances (e.g. containers) whose names
// or cmdlines collide. Port detection reads other processes' socket fds, so it
// needs sudo for root-owned servers.
//
// Per-process disk I/O (/proc/<pid>/io) is only readable for root-owned
// servers when monitor runs under sudo; without it those columns are left
// blank and a one-time warning is printed. Whole-machine and CPU/RAM columns
// work either way.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	clockTicks = 100  // getconf CLK_TCK on this platform
	sectorSize = 512  // bytes per disk sector in /proc/diskstats
)

func main() {
	var (
		port     = flag.Int("port", 0, "TCP port the target server listens on (preferred selector, e.g. 80)")
		match    = flag.String("match", "", "cmdline substring identifying the server master (fragile fallback)")
		pid      = flag.Int("pid", 0, "master PID of the target server (overrides --port/--match)")
		output   = flag.String("output", "", "run directory for monitor.csv (required)")
		interval = flag.Duration("interval", 3*time.Second, "sample interval")
		duration = flag.Duration("duration", 0, "how long to sample (0 = until interrupted)")
	)
	flag.Parse()

	if *output == "" {
		log.Fatal("monitor: --output <run dir> is required")
	}
	if *pid == 0 && *port == 0 && *match == "" {
		log.Fatal("monitor: provide --port (preferred), --pid, or --match to select the target server")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, *port, *match, *pid, *output, *interval, *duration); err != nil {
		log.Fatalf("monitor: %v", err)
	}
}

func run(ctx context.Context, port int, match string, pid int, output string, interval, duration time.Duration) error {
	if err := os.MkdirAll(output, 0o755); err != nil {
		return fmt.Errorf("create run dir: %w", err)
	}
	csvPath := filepath.Join(output, "monitor.csv")

	// Resolve the master PID once; workers under it are re-detected per sample.
	master := pid
	switch {
	case master != 0:
		// explicit --pid wins
	case port != 0:
		m, err := findMasterByPort(port)
		if err != nil {
			return err
		}
		master = m
	default:
		m, err := findMaster(match)
		if err != nil {
			return err
		}
		master = m
	}
	log.Printf("monitor: master pid=%d -> %s (interval=%s duration=%s)",
		master, csvPath, interval, orForever(duration))

	f, err := os.Create(csvPath)
	if err != nil {
		return err
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	defer bw.Flush()

	fmt.Fprintln(bw, "timestamp_unix_ns,"+
		"machine_cpu_pct,machine_mem_used_kb,machine_mem_total_kb,"+
		"machine_disk_read_kbps,machine_disk_write_kbps,"+
		"proc_worker_count,proc_cpu_pct,proc_rss_kb,proc_disk_read_kbps,proc_disk_write_kbps")

	// Baseline snapshot so the first emitted sample already spans one interval.
	prevCPU, _ := readMachineCPU()
	prevDiskR, prevDiskW := readMachineDisk()
	prevPids := descendants(master)
	prevTicks := procTicksByPid(prevPids) // per-PID so churning workers don't corrupt the delta
	prevProcR, prevProcW, ioOK := sumProcIO(prevPids)
	if !ioOK {
		log.Printf("monitor: per-process disk I/O unreadable (run under sudo for those columns); continuing")
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var deadline <-chan time.Time
	if duration > 0 {
		t := time.NewTimer(duration)
		defer t.Stop()
		deadline = t.C
	}

	for {
		select {
		case <-ctx.Done():
			log.Printf("monitor: interrupted, flushing")
			return bw.Flush()
		case <-deadline:
			log.Printf("monitor: duration elapsed")
			return bw.Flush()
		case now := <-ticker.C:
			secs := interval.Seconds()

			curCPU, _ := readMachineCPU()
			machCPU := curCPU.pct(prevCPU)
			prevCPU = curCPU

			memUsed, memTotal := readMachineMem()

			curDiskR, curDiskW := readMachineDisk()
			machRKB := deltaKBps(curDiskR, prevDiskR, secs)
			machWKB := deltaKBps(curDiskW, prevDiskW, secs)
			prevDiskR, prevDiskW = curDiskR, curDiskW

			// Re-detect the worker set every sample.
			pids := descendants(master)
			// Sum each worker's OWN tick delta. Workers that died since the last
			// sample simply drop out; workers born since then start counting next
			// sample. This avoids the uint64 underflow (and the phantom dips) that
			// a naive sum-then-subtract produced when the worker set churns.
			curTicks := procTicksByPid(pids)
			var deltaTicks uint64
			for pid, cur := range curTicks {
				if prev, ok := prevTicks[pid]; ok && cur >= prev {
					deltaTicks += cur - prev
				}
			}
			procCPUpct := float64(deltaTicks) / float64(clockTicks) / secs * 100
			prevTicks = curTicks

			procRSS := sumProcRSS(pids)

			curProcR, curProcW, ok := sumProcIO(pids)
			var procRKB, procWKB string
			if ok {
				procRKB = strconv.FormatFloat(deltaKBps(curProcR, prevProcR, secs), 'f', 1, 64)
				procWKB = strconv.FormatFloat(deltaKBps(curProcW, prevProcW, secs), 'f', 1, 64)
				prevProcR, prevProcW = curProcR, curProcW
			}

			fmt.Fprintf(bw, "%d,%.2f,%d,%d,%.1f,%.1f,%d,%.2f,%d,%s,%s\n",
				now.UnixNano(),
				machCPU, memUsed, memTotal, machRKB, machWKB,
				len(pids), procCPUpct, procRSS, procRKB, procWKB)
			bw.Flush() // keep the CSV tailable during a run
		}
	}
}

func orForever(d time.Duration) string {
	if d <= 0 {
		return "until-interrupt"
	}
	return d.String()
}

// deltaKBps converts a byte-counter delta over secs into KB/s.
func deltaKBps(cur, prev uint64, secs float64) float64 {
	if cur < prev || secs <= 0 {
		return 0
	}
	return float64(cur-prev) / 1024.0 / secs
}

// ---- whole-machine metrics ----

type cpuTimes struct{ busy, total uint64 }

func (c cpuTimes) pct(prev cpuTimes) float64 {
	dt := c.total - prev.total
	if c.total < prev.total || dt == 0 {
		return 0
	}
	db := c.busy - prev.busy
	return float64(db) / float64(dt) * 100
}

// readMachineCPU parses the aggregate "cpu" line of /proc/stat.
func readMachineCPU() (cpuTimes, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuTimes{}, err
	}
	line := data
	if i := indexByte(data, '\n'); i >= 0 {
		line = data[:i]
	}
	fields := strings.Fields(string(line))
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuTimes{}, fmt.Errorf("unexpected /proc/stat")
	}
	var total, idle uint64
	for i, f := range fields[1:] {
		v, _ := strconv.ParseUint(f, 10, 64)
		total += v
		if i == 3 || i == 4 { // idle + iowait
			idle += v
		}
	}
	return cpuTimes{busy: total - idle, total: total}, nil
}

// readMachineMem returns used and total RAM in KB (used = total - available).
func readMachineMem() (used, total uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	var avail uint64
	for _, ln := range strings.Split(string(data), "\n") {
		fields := strings.Fields(ln)
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseUint(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			avail = v
		}
	}
	if total >= avail {
		used = total - avail
	}
	return used, total
}

// readMachineDisk sums read/written bytes across whole physical disks.
func readMachineDisk() (readBytes, writeBytes uint64) {
	data, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return 0, 0
	}
	for _, ln := range strings.Split(string(data), "\n") {
		fields := strings.Fields(ln)
		if len(fields) < 10 {
			continue
		}
		if !isWholeDisk(fields[2]) {
			continue
		}
		rd, _ := strconv.ParseUint(fields[5], 10, 64)  // sectors read
		wr, _ := strconv.ParseUint(fields[9], 10, 64)  // sectors written
		readBytes += rd * sectorSize
		writeBytes += wr * sectorSize
	}
	return readBytes, writeBytes
}

// isWholeDisk keeps sda/nvme0n1/vda/xvda/mmcblk0 style whole disks and skips
// partitions, loop, ram, and dm devices to avoid double counting.
func isWholeDisk(name string) bool {
	switch {
	case strings.HasPrefix(name, "loop"), strings.HasPrefix(name, "ram"),
		strings.HasPrefix(name, "dm-"), strings.HasPrefix(name, "sr"):
		return false
	}
	// nvme0n1 (disk) vs nvme0n1p1 (partition)
	if strings.HasPrefix(name, "nvme") || strings.HasPrefix(name, "mmcblk") {
		return !strings.Contains(name, "p")
	}
	// sda (disk) vs sda1 (partition): reject trailing digit
	last := name[len(name)-1]
	return last < '0' || last > '9'
}

// ---- per-process metrics ----

// findMasterByPort finds the process serving the given TCP port and walks up
// to the master of its tree. It matches the listening socket's inode to the
// PIDs that hold it, then picks the topmost (its parent isn't in the set).
func findMasterByPort(port int) (int, error) {
	inodes := listenInodes(port)
	if len(inodes) == 0 {
		return 0, fmt.Errorf("no process is LISTENing on port %d", port)
	}
	owners := map[int]bool{}
	for _, pid := range allPids() {
		if pidHoldsInode(pid, inodes) {
			owners[pid] = true
		}
	}
	if len(owners) == 0 {
		return 0, fmt.Errorf("port %d owner not found in /proc (run under sudo to read root-owned socket fds)", port)
	}
	var tops []int
	for pid := range owners {
		if !owners[ppid(pid)] {
			tops = append(tops, pid)
		}
	}
	if len(tops) != 1 {
		return 0, fmt.Errorf("port %d resolves to %d process trees (%v); use --pid", port, len(tops), tops)
	}
	return tops[0], nil
}

// listenInodes returns socket inodes in LISTEN state on the given port, from
// both IPv4 and IPv6 tables.
func listenInodes(port int) map[uint64]bool {
	inodes := map[uint64]bool{}
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for _, ln := range lines[1:] { // skip header
			fields := strings.Fields(ln)
			if len(fields) < 10 || fields[3] != "0A" { // 0A = TCP_LISTEN
				continue
			}
			// local_address is HEXIP:HEXPORT
			colon := strings.LastIndexByte(fields[1], ':')
			if colon < 0 {
				continue
			}
			p, err := strconv.ParseInt(fields[1][colon+1:], 16, 32)
			if err != nil || int(p) != port {
				continue
			}
			if ino, err := strconv.ParseUint(fields[9], 10, 64); err == nil {
				inodes[ino] = true
			}
		}
	}
	return inodes
}

// pidHoldsInode reports whether pid has any fd pointing at one of the inodes.
func pidHoldsInode(pid int, inodes map[uint64]bool) bool {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		link, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		// links look like "socket:[125806]"
		if !strings.HasPrefix(link, "socket:[") {
			continue
		}
		numStr := strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")
		if ino, err := strconv.ParseUint(numStr, 10, 64); err == nil && inodes[ino] {
			return true
		}
	}
	return false
}

// findMaster locates the single server master whose /proc/<pid>/cmdline
// contains the substring and whose parent is NOT itself a match (i.e. the top
// of its process tree). Errors if zero or multiple trees match.
func findMaster(substr string) (int, error) {
	matches := map[int]int{} // pid -> ppid
	for _, pid := range allPids() {
		cl := cmdline(pid)
		if cl != "" && strings.Contains(cl, substr) {
			matches[pid] = ppid(pid)
		}
	}
	if len(matches) == 0 {
		return 0, fmt.Errorf("no process cmdline contains %q", substr)
	}
	var tops []int
	for pid, pp := range matches {
		if _, parentMatches := matches[pp]; !parentMatches {
			tops = append(tops, pid)
		}
	}
	if len(tops) != 1 {
		return 0, fmt.Errorf("ambiguous: %d process trees match %q (%v); use --pid", len(tops), substr, tops)
	}
	return tops[0], nil
}

// descendants returns the master plus every transitive child, so nginx/Apache
// worker forks are all included even as they churn.
func descendants(master int) []int {
	children := map[int][]int{}
	for _, pid := range allPids() {
		pp := ppid(pid)
		children[pp] = append(children[pp], pid)
	}
	var out []int
	stack := []int{master}
	seen := map[int]bool{}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		stack = append(stack, children[p]...)
	}
	return out
}

// procTicksByPid returns each pid's cumulative CPU ticks (utime+stime), so the
// caller can diff per PID and stay correct as workers spawn and die.
func procTicksByPid(pids []int) map[int]uint64 {
	m := make(map[int]uint64, len(pids))
	for _, pid := range pids {
		u, s := procCPUTicks(pid)
		m[pid] = u + s
	}
	return m
}

func sumProcRSS(pids []int) uint64 {
	var total uint64
	for _, pid := range pids {
		total += procRSS(pid)
	}
	return total
}

// sumProcIO sums read_bytes/write_bytes across pids. ok is false if none of
// the io files were readable (typically missing sudo for root-owned servers).
func sumProcIO(pids []int) (readBytes, writeBytes uint64, ok bool) {
	for _, pid := range pids {
		r, w, readable := procIO(pid)
		if readable {
			ok = true
			readBytes += r
			writeBytes += w
		}
	}
	return readBytes, writeBytes, ok
}

// procCPUTicks reads utime (field 14) and stime (field 15) from /proc/pid/stat,
// handling comms that contain spaces/parens via the last ')' trick.
func procCPUTicks(pid int) (utime, stime uint64) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0
	}
	s := string(data)
	rp := strings.LastIndexByte(s, ')')
	if rp < 0 || rp+2 >= len(s) {
		return 0, 0
	}
	fields := strings.Fields(s[rp+2:]) // fields[0] = state (field 3)
	// utime = field 14 -> index 11; stime = field 15 -> index 12
	if len(fields) < 13 {
		return 0, 0
	}
	utime, _ = strconv.ParseUint(fields[11], 10, 64)
	stime, _ = strconv.ParseUint(fields[12], 10, 64)
	return utime, stime
}

// procRSS reads VmRSS (KB) from /proc/pid/status.
func procRSS(pid int) uint64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(ln, "VmRSS:") {
			fields := strings.Fields(ln)
			if len(fields) >= 2 {
				v, _ := strconv.ParseUint(fields[1], 10, 64)
				return v
			}
		}
	}
	return 0
}

// procIO reads read_bytes/write_bytes from /proc/pid/io.
func procIO(pid int) (readBytes, writeBytes uint64, ok bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", pid))
	if err != nil {
		return 0, 0, false
	}
	for _, ln := range strings.Split(string(data), "\n") {
		fields := strings.Fields(ln)
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseUint(fields[1], 10, 64)
		switch fields[0] {
		case "read_bytes:":
			readBytes = v
		case "write_bytes:":
			writeBytes = v
		}
	}
	return readBytes, writeBytes, true
}

// ---- /proc helpers ----

func allPids() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	pids := make([]int, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func ppid(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(data)
	rp := strings.LastIndexByte(s, ')')
	if rp < 0 || rp+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[rp+2:]) // fields[1] = ppid (field 4)
	if len(fields) < 2 {
		return 0
	}
	v, _ := strconv.Atoi(fields[1])
	return v
}

func cmdline(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return ""
	}
	return strings.ReplaceAll(string(data), "\x00", " ")
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}
