# loadtest-suite

Compare **nginx vs Apache** under configurable concurrent HTTP load. Three
tools plus an orchestrator, all reading one shared `config.yaml`:

| binary | role |
| --- | --- |
| `loadgen` | fires requests at an exact RPS for a fixed duration; streams per-request results to CSV |
| `monitor` | separate process; samples whole-machine **and** per-server-process CPU/RAM/disk from `/proc` |
| `report`  | parses all results into one self-contained `reports/final_report.html` |
| `run`     | orchestrator: loops config `rps × {nginx, apache}`, starting monitor + loadgen per run |

## Build

```sh
make build      # -> bin/{loadgen,monitor,report,run}
make test       # config loader tests
```

## Configure

`config.yaml` is the test plan. `rps_values` is a list — put **one** value and
re-run to inspect between tiers, or **several** to sweep unattended. Either way
the tools just loop over whatever is listed.

```yaml
target_nginx: "http://localhost:80"
target_apache: "http://localhost:8080"
duration: "60s"
rps_values:
  - 10000
output_dir: "results"
```

## Run the full sweep

```sh
./bin/run                 # monitor needs sudo for per-process disk I/O
./bin/report              # -> reports/final_report.html
```

`run` creates each `results/<server>_<rps>/` dir as your user *before* launching
the sudo monitor, so `loadgen` (non-root) can still write `requests.csv`.

Flags: `--config`, `--no-monitor`, `--no-sudo`, `--monitor-interval`.

## Manual / one-off runs

```sh
# single ad-hoc load run (any integer RPS)
./bin/loadgen --rps 5000 --target http://localhost:80 --server nginx \
    --duration 30s --output results/nginx_5000

# monitor a server by the port it listens on (most reliable selector)
sudo ./bin/monitor --port 80 --output results/nginx_5000 --duration 30s
```

## Output files

`results/<server>_<rps>/`
- `requests.csv` — `timestamp_unix_ns,status,latency_ms` (status `0` = transport error)
- `monitor.csv`  — `timestamp_unix_ns, machine_cpu_pct, machine_mem_used_kb, machine_mem_total_kb, machine_disk_read_kbps, machine_disk_write_kbps, proc_worker_count, proc_cpu_pct, proc_rss_kb, proc_disk_read_kbps, proc_disk_write_kbps`

## Notes for this machine

- Multiple nginx/Apache instances are running (a system service **and** a
  container/`httpd`). `monitor --port {80,8080}` selects the process that
  actually owns the port, so duplicates don't confuse it. `run` derives the
  port from each target URL automatically.
- The servers run as **root**, so `/proc/<pid>/io` (per-process disk I/O) is
  only readable when `monitor` runs under **sudo**. Without it those two
  columns are left blank and everything else still works.
- `proc_cpu_pct` is summed across all worker processes and can exceed 100%
  (multi-core).
