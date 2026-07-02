package main

import (
	"html/template"
	"os"
	"path/filepath"
	"strconv"
)

func writeHTML(path string, page *Page) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return pageTmpl.Execute(f, page)
}

// template helpers
var funcs = template.FuncMap{
	// pf formats a float with d decimals.
	"pf": func(v float64, d int) string { return strconv.FormatFloat(v, 'f', d, 64) },
	// ci / cii format ints with thousands separators.
	"ci":  func(v int64) string { return commaInt(v) },
	"cii": func(v int) string { return commaInt(int64(v)) },
	// rget looks up a reason count for a row (0 if absent/nil).
	"rget": func(m map[string]int64, k string) string { return commaInt(m[k]) },
	// upper-cases the server name for display
	"disp": func(s string) string {
		switch s {
		case "nginx":
			return "nginx"
		case "apache":
			return "Apache"
		}
		return s
	},
}

func commaInt(v int64) string {
	s := strconv.FormatInt(v, 10)
	neg := ""
	if len(s) > 0 && s[0] == '-' {
		neg, s = "-", s[1:]
	}
	n := len(s)
	if n <= 3 {
		return neg + s
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (n-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return neg + string(out)
}

var pageTmpl = template.Must(template.New("page").Funcs(funcs).Parse(pageHTML))

const pageHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<title>Test Report</title>
<style>
body {
font-family: 'Segoe UI', Arial, sans-serif;
margin: 2rem auto;
max-width: 1100px;
background: #f8fafc;
color: #333;
line-height: 1.6;
}
h1, h2, h3, h4 {
color: #1a365d;
}
section {
background: #fff;
padding: 1rem 1.5rem;
border-radius: 10px;
box-shadow: 0 1px 3px rgba(0,0,0,0.1);
margin-bottom: 1.5rem;
}
table {
width: 100%;
border-collapse: collapse;
margin-top: 1rem;
}
th, td {
border: 1px solid #ddd;
padding: 8px;
text-align: left;
}
th {
background: #1a365d;
color: white;
}
tr:nth-child(even) {
background-color: #f2f2f2;
}
tr:hover {
background-color: #e6f0ff;
}
ul {
list-style-type: none;
padding-left: 0;
}
li {
margin-bottom: 5px;
}
code {
background-color: #edf2f7;
padding: 2px 6px;
border-radius: 4px;
}
.nginx { color:#009639; font-weight:600; }
.apache { color:#d22128; font-weight:600; }
.num { text-align:right; }
</style>
</head>
<body>
<h1>📊 Test Report - nginx vs Apache Load Test</h1>

<section>
<h2>🧾 Test Summary</h2>
<ul>
<li><strong>Servers Tested</strong>: <code>nginx</code>, <code>Apache</code></li>
<li><strong>nginx Target</strong>: <code>{{.NginxURL}}</code></li>
<li><strong>Apache Target</strong>: <code>{{.ApacheURL}}</code></li>
<li><strong>RPS Tiers</strong>: <code>{{range $i, $t := .Tiers}}{{if $i}}, {{end}}{{$t}}{{end}}</code></li>
<li><strong>Duration per run</strong>: <code>{{pf .DurationSec 0}} s</code></li>
<li><strong>Machine logical cores</strong>: <code>{{.Cores}}</code></li>
<li><strong>Total runs</strong>: <code>{{len .Rows}}</code></li>
<li><strong>Load method</strong>: <code>exact-rate limiter (golang.org/x/time/rate), fixed duration, shared pooled HTTP client</code></li>
</ul>
</section>

<section>
<h2>🚀 Throughput &amp; Errors</h2>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th><th class="num">Target RPS</th>
<th class="num">Total Requests</th><th class="num">Achieved RPS</th>
<th class="num">Errors</th><th class="num">Error %</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
<td class="num">{{cii .RPS}}</td>
<td class="num">{{ci .Total}}</td>
<td class="num">{{pf .Achieved 0}}</td>
<td class="num">{{ci .Errors}}</td>
<td class="num">{{pf .ErrRate 2}}%</td>
</tr>
{{end}}
</tbody>
</table>
</section>

<section>
<h2>⏱️ Latency (ms)</h2>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th>
<th class="num">Min</th><th class="num">Avg</th><th class="num">p50</th>
<th class="num">p90</th><th class="num">p99</th><th class="num">Max</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
<td class="num">{{pf .LatMin 3}}</td>
<td class="num">{{pf .LatAvg 3}}</td>
<td class="num">{{pf .P50 2}}</td>
<td class="num">{{pf .P90 2}}</td>
<td class="num">{{pf .P99 2}}</td>
<td class="num">{{pf .LatMax 1}}</td>
</tr>
{{end}}
</tbody>
</table>
</section>

<section>
<h2>📐 Latency Distribution (% of requests)</h2>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th>
<th class="num">&lt;1ms</th><th class="num">1-5ms</th><th class="num">5-10ms</th>
<th class="num">10-50ms</th><th class="num">50-100ms</th><th class="num">100-500ms</th>
<th class="num">500ms-1s</th><th class="num">&ge;1s</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
{{range .DistPct}}<td class="num">{{pf . 1}}</td>{{end}}
</tr>
{{end}}
</tbody>
</table>
</section>

<section>
<h2>🔢 Status Codes</h2>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th>
<th class="num">2xx</th><th class="num">3xx</th><th class="num">4xx</th>
<th class="num">5xx</th><th class="num">Transport errors</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
<td class="num">{{ci .S2xx}}</td>
<td class="num">{{ci .S3xx}}</td>
<td class="num">{{ci .S4xx}}</td>
<td class="num">{{ci .S5xx}}</td>
<td class="num">{{ci .SErr}}</td>
</tr>
{{end}}
</tbody>
</table>
</section>

{{if .ReasonKeys}}
<section>
<h2>❗ Transport-Error Breakdown</h2>
<p>Categories from loadgen's <code>error</code> column (only requests that never
got an HTTP response). <code>timeout</code> = exceeded the 30s client timeout;
<code>conn_reset</code>/<code>eof</code> = the server dropped the connection;
<code>conn_refused</code> = the accept queue was full.</p>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th>
{{range .ReasonKeys}}<th class="num">{{.}}</th>{{end}}
<th class="num">Total</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
{{$row := .}}
{{range $.ReasonKeys}}<td class="num">{{rget $row.Reasons .}}</td>{{end}}
<td class="num">{{ci .Errors}}</td>
</tr>
{{end}}
</tbody>
</table>
</section>
{{end}}

<h2>🖥️ Resource Usage</h2>

<section>
<h2>🧮 CPU Cores (server workers)</h2>
<p>These servers run as plain processes (not cgroup-limited), so the ceiling is
the whole machine: <strong>{{.Cores}} logical cores</strong>. "Cores used" is the
summed CPU of the master + worker processes (100% CPU = 1 core).</p>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th><th class="num">Cores Available</th>
<th class="num">Cores Used Min</th><th class="num">Cores Used Avg</th><th class="num">Cores Used Max</th>
<th class="num">Peak % of Machine</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
{{if .HasMonitor}}
<td class="num">{{$.Cores}}</td>
<td class="num">{{pf .ProcCoresMin 2}}</td>
<td class="num">{{pf .ProcCoresAvg 2}}</td>
<td class="num">{{pf .ProcCoresMax 2}}</td>
<td class="num">{{pf .PeakMachinePct 1}}%</td>
{{else}}
<td class="num" colspan="5"><em>no monitor.csv</em></td>
{{end}}
</tr>
{{end}}
</tbody>
</table>
</section>

<section>
<h2>🔧 Per-Process (server workers)</h2>
<p>Summed across the target server's master + worker processes (re-detected each 3s sample). CPU can exceed 100% (multi-core).</p>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th><th class="num">Workers (max)</th>
<th class="num">CPU Avg %</th><th class="num">CPU Max %</th>
<th class="num">RSS Avg MB</th><th class="num">RSS Max MB</th>
<th class="num">Disk Write Avg KB/s</th><th class="num">Disk Write Max KB/s</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
{{if .HasMonitor}}
<td class="num">{{.WorkersMax}}</td>
<td class="num">{{pf .ProcCPUAvg 1}}</td>
<td class="num">{{pf .ProcCPUMax 1}}</td>
<td class="num">{{pf .ProcRSSAvg 1}}</td>
<td class="num">{{pf .ProcRSSMax 1}}</td>
<td class="num">{{pf .ProcDWAvg 1}}</td>
<td class="num">{{pf .ProcDWMax 1}}</td>
{{else}}
<td class="num" colspan="7"><em>no monitor.csv</em></td>
{{end}}
</tr>
{{end}}
</tbody>
</table>
</section>

<section>
<h2>💻 Whole-Machine</h2>
<table>
<thead><tr>
<th>RPS Tier</th><th>Server</th>
<th class="num">CPU Avg %</th><th class="num">CPU Max %</th>
<th class="num">RAM Used Avg MB</th><th class="num">RAM Used Max MB</th>
<th class="num">Disk Write Avg KB/s</th><th class="num">Disk Write Max KB/s</th>
</tr></thead>
<tbody>
{{range .Rows}}
<tr>
<td>{{cii .RPS}}</td>
<td class="{{.Server}}">{{disp .Server}}</td>
{{if .HasMonitor}}
<td class="num">{{pf .MachCPUAvg 1}}</td>
<td class="num">{{pf .MachCPUMax 1}}</td>
<td class="num">{{pf .MemAvg 0}}</td>
<td class="num">{{pf .MemMax 0}}</td>
<td class="num">{{pf .MachDWAvg 1}}</td>
<td class="num">{{pf .MachDWMax 1}}</td>
{{else}}
<td class="num" colspan="6"><em>no monitor.csv</em></td>
{{end}}
</tr>
{{end}}
</tbody>
</table>
</section>

</body>
</html>`
