package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Metric struct {
	Values     map[string]float64         `json:"values"`
	Thresholds map[string]ThresholdResult `json:"thresholds"`
}

type ThresholdResult struct {
	OK bool `json:"ok"`
}

type Summary struct {
	Metrics   map[string]Metric      `json:"metrics"`
	Options   map[string]interface{} `json:"options"`
	State     map[string]interface{} `json:"state"`
	RootGroup json.RawMessage        `json:"root_group"`
}

type runReport struct {
	Scenario, Timestamp    string
	VUs, Iterations        float64
	RPS                    float64
	P50, P95, P99          float64
	ReserveP95, ReserveP99 float64
	Rate429, Checks        float64
	ThresholdsOK           bool
}

func parseFile(path string) (Summary, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Summary{}, err
	}
	var envelope struct {
		Data Summary `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Summary{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if envelope.Data.Metrics == nil {
		// Accept a direct data object as well as a handleSummary envelope.
		if err := json.Unmarshal(raw, &envelope.Data); err != nil {
			return Summary{}, err
		}
	}
	return envelope.Data, nil
}

func number(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, e := n.Float64()
		return f, e == nil
	case string:
		f, e := strconv.ParseFloat(n, 64)
		return f, e == nil
	default:
		return 0, false
	}
}

func findNumber(v interface{}, keys ...string) (float64, bool) {
	wanted := map[string]bool{}
	for _, key := range keys {
		wanted[key] = true
	}
	switch x := v.(type) {
	case map[string]interface{}:
		for key, child := range x {
			if wanted[key] {
				if n, ok := number(child); ok {
					return n, true
				}
			}
			if n, ok := findNumber(child, keys...); ok {
				return n, true
			}
		}
	case []interface{}:
		for _, child := range x {
			if n, ok := findNumber(child, keys...); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func checksPassRate(raw json.RawMessage) float64 {
	if len(raw) == 0 {
		return 0
	}
	var root interface{}
	if json.Unmarshal(raw, &root) != nil {
		return 0
	}
	var pass, fail float64
	var walk func(interface{})
	walk = func(v interface{}) {
		switch x := v.(type) {
		case map[string]interface{}:
			if p, ok := number(x["passes"]); ok {
				pass += p
			}
			if f, ok := number(x["fails"]); ok {
				fail += f
			}
			for _, child := range x {
				walk(child)
			}
		case []interface{}:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(root)
	if pass+fail == 0 {
		return 0
	}
	return pass / (pass + fail)
}

func thresholdsOK(metrics map[string]Metric) bool {
	found := false
	for _, metric := range metrics {
		for _, threshold := range metric.Thresholds {
			found = true
			if !threshold.OK {
				return false
			}
		}
	}
	return found
}

func buildReport(path string, info os.FileInfo) (runReport, error) {
	data, err := parseFile(path)
	if err != nil {
		return runReport{}, err
	}
	duration, _ := number(data.State["testRunDurationMs"])
	if duration <= 0 {
		duration = 1
	}
	requests := data.Metrics["http_reqs"].Values["count"]
	total := data.Metrics["http_reqs"].Values["count"]
	limited := data.Metrics["http_req_failed"].Values["count"]
	if metric, ok := data.Metrics["reservations_rate_limited"]; ok {
		limited = metric.Values["count"]
	}
	report := runReport{
		Scenario:     scenarioName(filepath.Base(path)),
		Timestamp:    info.ModTime().Format(time.RFC3339),
		RPS:          requests / (duration / 1000),
		P50:          data.Metrics["http_req_duration"].Values["med"],
		P95:          data.Metrics["http_req_duration"].Values["p(95)"],
		P99:          data.Metrics["http_req_duration"].Values["p(99)"],
		ReserveP95:   data.Metrics["reserve_latency_server"].Values["p(95)"],
		ReserveP99:   data.Metrics["reserve_latency_server"].Values["p(99)"],
		Rate429:      limited / total,
		Checks:       checksPassRate(data.RootGroup),
		ThresholdsOK: thresholdsOK(data.Metrics),
	}
	report.VUs = data.Metrics["vus_max"].Values["max"]
	report.Iterations = data.Metrics["iterations"].Values["count"]
	if report.VUs == 0 {
		report.VUs, _ = findNumber(data.Options, "vus", "maxVUs", "preAllocatedVUs")
	}
	return report, nil
}

func scenarioName(name string) string {
	name = strings.TrimSuffix(name, filepath.Ext(name))
	if idx := strings.Index(name, "-"); idx > 0 {
		return name[:idx]
	}
	return name
}

func Generate(dir, out string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	reports := make([]runReport, 0)
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return err
		}
		report, err := buildReport(path, info)
		if err != nil {
			return err
		}
		reports = append(reports, report)
	}
	sort.Slice(reports, func(i, j int) bool { return reports[i].Timestamp < reports[j].Timestamp })
	var b strings.Builder
	b.WriteString("# Flash-sale benchmark report\n\n")
	b.WriteString(fmt.Sprintf("Host: `%s` CPUs, GOOS `%s`\n\n", strconv.Itoa(runtime.NumCPU()), runtime.GOOS))
	b.WriteString("| Scenario | Timestamp | VUs | Iterations | RPS | HTTP p50 | HTTP p95 | HTTP p99 | Reserve server p95 | Reserve server p99 | 429 share | Checks pass | Thresholds |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|\n")
	for _, r := range reports {
		b.WriteString(fmt.Sprintf("| %s | %s | %.0f | %.0f | %.0f | %s | %s | %s | %s | %s | %.2f%% | %.2f%% | %s |\n", r.Scenario, r.Timestamp, r.VUs, r.Iterations, r.RPS, ms(r.P50), ms(r.P95), ms(r.P99), ms(r.ReserveP95), ms(r.ReserveP99), r.Rate429*100, r.Checks*100, passFail(r.ThresholdsOK)))
	}
	return os.WriteFile(out, []byte(b.String()), 0644)
}

func passFail(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

// ms renders a latency, or an em dash when the scenario did not record it.
func ms(v float64) string {
	if v <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.2f ms", v)
}

func main() {
	dir := flag.String("dir", "loadtest/results", "directory containing k6 summary JSON files")
	out := flag.String("out", "loadtest/results/REPORT.md", "markdown report path")
	flag.Parse()
	if err := Generate(*dir, *out); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "benchreport: directory or file not found: %v\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "benchreport: %v\n", err)
		}
		os.Exit(1)
	}
	fmt.Printf("Wrote %s\n", *out)
}
