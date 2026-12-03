package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseAndBuildReport(t *testing.T) {
	path := filepath.Join("testdata", "sample.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	report, err := buildReport(path, info)
	if err != nil {
		t.Fatal(err)
	}
	if report.RPS != 10 {
		t.Fatalf("RPS = %v, want 10", report.RPS)
	}
	if report.P95 != 20 || report.ReserveP99 != 8 {
		t.Fatalf("latencies = %v/%v", report.P95, report.ReserveP99)
	}
	if report.Rate429 != 0.05 {
		t.Fatalf("429 share = %v", report.Rate429)
	}
	if report.Checks != 0.95 {
		t.Fatalf("checks = %v", report.Checks)
	}
	if !report.ThresholdsOK {
		t.Fatal("threshold should pass")
	}
}
