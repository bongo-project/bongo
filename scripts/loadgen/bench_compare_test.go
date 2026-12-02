package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareDirection(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		base, cand float64
		change     string
		agree      bool
	}{
		{"latency up 11 percent is worse", "smtp_latency.p99_ms", 100, 111, "worse", false},
		{"latency down 11 percent is better", "smtp_latency.p99_ms", 100, 89, "better", false},
		{"latency up 9 percent agrees", "smtp_latency.p99_ms", 100, 109, "", true},
		{"throughput down 11 percent is worse", "throughput.accepted_per_second", 100, 89, "worse", false},
		{"throughput up 11 percent is better", "throughput.accepted_per_second", 100, 111, "better", false},
		{"delivered per second down is worse", "figures.delivery.delivered_per_second", 100, 80, "worse", false},
		{"memory up is worse", "figures.idle.resident_memory_bytes", 1000, 1500, "worse", false},
		{"fsyncs per message down is better", "figures.raft.fsyncs_per_message", 3, 1, "better", false},
		{"disk down is better", "figures.disk.allocated_bytes_per_message", 5000, 4000, "better", false},
		{"from zero upward is worse for a cost", "figures.fetch.large.p99_ms", 0, 4, "worse", false},
		{"from zero upward is better for throughput", "throughput.accepted_per_second", 0, 4, "better", false},
		{"a key the table does not name is worse upward", "brand_new.figure", 100, 120, "worse", false},
		{"a key the table does not name is worse downward", "brand_new.figure", 100, 80, "worse", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := compareReports(map[string]float64{tt.key: tt.base}, map[string]float64{tt.key: tt.cand}, 10)
			if len(c.Measured) != 1 {
				t.Fatalf("rows %+v", c.Measured)
			}
			r := c.Measured[0]
			if r.Change != tt.change || r.Agree != tt.agree {
				t.Errorf("change %q agree %v, want %q %v", r.Change, r.Agree, tt.change, tt.agree)
			}
			if !tt.agree && r.Verdict != "differs" {
				t.Errorf("verdict %q: the existing verdict word must stay", r.Verdict)
			}
			wantReg := 0
			if tt.change == "worse" {
				wantReg = 1
			}
			if c.Regressions != wantReg {
				t.Errorf("regressions %d, want %d", c.Regressions, wantReg)
			}
		})
	}
}

func TestCompareRegressionCountsMissingAndErrorRises(t *testing.T) {
	base := map[string]float64{"smtp_latency.p99_ms": 10, "throughput.accepted_messages": 1000, "errors.rejected_5xx": 0}
	c := compareReports(base, map[string]float64{"throughput.accepted_messages": 1000, "errors.rejected_5xx": 0}, 10)
	if c.Regressions != 1 {
		t.Errorf("a missing result is a regression: %+v", c)
	}
	// 0% against 20% of attempts rose; 20% against 0% fell.
	up := compareReports(
		map[string]float64{"throughput.accepted_messages": 100, "errors.rejected_5xx": 0},
		map[string]float64{"throughput.accepted_messages": 80, "errors.rejected_5xx": 20}, 10)
	down := compareReports(
		map[string]float64{"throughput.accepted_messages": 80, "errors.rejected_5xx": 20},
		map[string]float64{"throughput.accepted_messages": 100, "errors.rejected_5xx": 0}, 10)
	if up.BadErrors != 1 || up.Regressions != 1 {
		t.Errorf("a rise: %+v", up)
	}
	if down.BadErrors != 1 || down.Regressions != 0 {
		t.Errorf("a fall differs but is no regression: %+v", down)
	}
}

func TestReportCompareGates(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, doc map[string]any) string {
		p := filepath.Join(dir, name)
		raw, _ := json.Marshal(doc)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rep := func(rate, p99 float64) map[string]any {
		return map[string]any{
			"meta":         map[string]any{"machine_type": "m"},
			"throughput":   map[string]any{"accepted_per_second": rate},
			"smtp_latency": map[string]any{"p99_ms": p99},
		}
	}
	run := func(base, cand, gate string) (int, string) {
		cfg := Config{Report: reportConfig{Compare: compareOptions{Baseline: base, Candidate: cand, Threshold: 10, Gate: gate}}}
		var so, se bytes.Buffer
		code := runReportCompare(cfg, &so, &se)
		return code, so.String() + se.String()
	}
	a := write("a.json", rep(100, 50))
	better := write("better.json", rep(130, 30))
	worse := write("worse.json", rep(70, 70))
	same := write("same.json", rep(101, 51))

	tests := []struct {
		name       string
		cand, gate string
		want       int
	}{
		{"agree gate fails on better", better, "agree", exitCompareDiffers},
		{"default gate is agree", better, "", exitCompareDiffers},
		{"regression gate passes on better", better, "regression", exitOK},
		{"regression gate fails on worse", worse, "regression", exitCompareDiffers},
		{"agree gate fails on worse", worse, "agree", exitCompareDiffers},
		{"both pass within the threshold", same, "regression", exitOK},
		{"both pass within the threshold, agree", same, "agree", exitOK},
		{"unknown gate is refused", same, "sometimes", exitRefuse},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out := run(a, tt.cand, tt.gate)
			if code != tt.want {
				t.Errorf("exit %d, want %d\n%s", code, tt.want, out)
			}
		})
	}
	_, out := run(a, better, "regression")
	if !strings.Contains(out, "better") || !strings.Contains(out, "0 worse") && !strings.Contains(out, "2 better") {
		t.Errorf("the table should name better figures:\n%s", out)
	}
}

func TestReportCompareGateFlag(t *testing.T) {
	var cfg Config
	fs := newFlagSet("report-compare", &cfg, &bytes.Buffer{})
	if err := fs.Parse([]string{"--report-compare-gate", "regression"}); err != nil {
		t.Fatal(err)
	}
	if cfg.Report.Compare.Gate != gateRegression {
		t.Errorf("gate %q", cfg.Report.Compare.Gate)
	}
	var def Config
	fs = newFlagSet("report-compare", &def, &bytes.Buffer{})
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if def.Report.Compare.Gate != gateAgree {
		t.Errorf("the default gate must stay agree, got %q", def.Report.Compare.Gate)
	}
}

// A benchmark document compares like a report: its figures are gated, its
// run list and agreement notes are not.
func TestCompareBenchDocuments(t *testing.T) {
	doc := func(perSec, p99 float64, agreeMsg string) []byte {
		raw, _ := json.Marshal(map[string]any{
			"generated": "2026-01-01T00:00:00Z",
			"meta":      map[string]any{"version": "x"},
			"runs":      []any{map[string]any{"figures": map[string]any{"delivery": map[string]any{"delivered_per_second": perSec * 3}}}},
			"figures": map[string]any{
				"delivery": map[string]any{"delivered_per_second": perSec, "accepted_messages": 1000.0},
				"fetch":    map[string]any{"small": map[string]any{"p99_ms": p99, "count": 200.0}},
			},
			"agreement": map[string]any{"runs_agree": agreeMsg == "", "threshold_percent": 10.0, "runs": 2.0},
		})
		return raw
	}
	a, err := flattenMetrics(doc(100, 2, ""))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := flattenMetrics(doc(80, 2.5, "x"))
	c := compareReports(a, b, 10)
	if c.Worse != 2 || c.Regressions != 2 {
		t.Fatalf("worse %d regressions %d: %+v", c.Worse, c.Regressions, c.Measured)
	}
	for _, r := range c.Measured {
		if strings.HasPrefix(r.Name, "runs") || strings.HasPrefix(r.Name, "agreement") {
			t.Errorf("%s was gated", r.Name)
		}
	}
}

// An error rate that rises between two bench documents must fail the
// regression gate: the error keys sit under the figures prefix and their
// attempt counts must be found there too.
func TestBenchErrorRateRiseFailsRegressionGate(t *testing.T) {
	doc := func(loginErrs, rejected float64) map[string]any {
		return map[string]any{
			"meta": map[string]any{"version": "x"},
			"figures": map[string]any{
				"throughput": map[string]any{"accepted_messages": 1000.0},
				"errors":     map[string]any{"rejected_5xx": rejected},
				"clients": map[string]any{"ops": map[string]any{
					"login": map[string]any{"count": 1000.0, "errors": loginErrs},
				}},
			},
		}
	}
	tests := []struct {
		name       string
		cand       map[string]any
		regression bool
	}{
		{"login errors rise", doc(500, 0), true},
		{"smtp errors rise", doc(0, 300), true},
		{"no change", doc(0, 0), false},
	}
	dir := t.TempDir()
	write := func(name string, d map[string]any) string {
		p := filepath.Join(dir, name)
		raw, _ := json.Marshal(d)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	base := write("base.json", doc(0, 0))
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, _ := flattenMetrics(mustJSON(t, doc(0, 0)))
			b, _ := flattenMetrics(mustJSON(t, tt.cand))
			c := compareReports(a, b, 10)
			if (c.Regressions > 0) != tt.regression {
				t.Fatalf("regressions %d, want regression=%v: %+v", c.Regressions, tt.regression, c.Errors)
			}
			cfg := Config{Report: reportConfig{Compare: compareOptions{
				Baseline: base, Candidate: write(strings.ReplaceAll(tt.name, " ", "_")+string(rune('a'+i))+".json", tt.cand),
				Threshold: 10, Gate: gateRegression,
			}}}
			var so, se bytes.Buffer
			code := runReportCompare(cfg, &so, &se)
			want := exitOK
			if tt.regression {
				want = exitCompareDiffers
			}
			if code != want {
				t.Errorf("exit %d, want %d\n%s%s", code, want, so.String(), se.String())
			}
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
