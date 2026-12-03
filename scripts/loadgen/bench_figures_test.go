package main

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func fp(v float64) *float64 { return &v }

func TestDeliveredPerSecond(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		accepted int64
		end      time.Time
		want     *float64
	}{
		{"1200 in 60s", 1200, t0.Add(60 * time.Second), fp(20)},
		{"fractional window", 150, t0.Add(1500 * time.Millisecond), fp(100)},
		{"nothing accepted is zero", 0, t0.Add(10 * time.Second), fp(0)},
		{"zero window is not measured", 10, t0, nil},
		{"negative window is not measured", 10, t0.Add(-time.Second), nil},
		{"negative count is not measured", -1, t0.Add(time.Second), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := deliveredPerSecond(tt.accepted, t0, tt.end)
			if (got == nil) != (tt.want == nil) || (got != nil && math.Abs(*got-*tt.want) > 1e-9) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPerMessage(t *testing.T) {
	tests := []struct {
		name          string
		before, after *float64
		delivered     int64
		want          *float64
		reason        string
	}{
		{"ratio", fp(100), fp(400), 100, fp(3), ""},
		{"no growth is zero, not unmeasured", fp(100), fp(100), 10, fp(0), ""},
		{"counter went backwards", fp(500), fp(20), 100, nil, "backwards"},
		{"zero delivered is not NaN or Inf", fp(1), fp(9), 0, nil, "no message"},
		{"negative delivered", fp(1), fp(9), -3, nil, "no message"},
		{"missing before", nil, fp(9), 5, nil, "not exposed"},
		{"missing after", fp(1), nil, 5, nil, "not exposed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := perMessage(tt.before, tt.after, tt.delivered)
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			if got != nil && (math.IsNaN(*got) || math.IsInf(*got, 0) || *got < 0) {
				t.Errorf("figure %v is not a plain non-negative number", *got)
			}
			if tt.want == nil && !strings.Contains(reason, tt.reason) {
				t.Errorf("reason %q lacks %q", reason, tt.reason)
			}
			if tt.want != nil && reason != "" {
				t.Errorf("a measured figure carries a reason %q", reason)
			}
		})
	}
}

func TestMedian(t *testing.T) {
	tests := []struct {
		name string
		in   []float64
		want float64
	}{
		{"one", []float64{7}, 7},
		{"two is the mean", []float64{10, 20}, 15},
		{"three", []float64{9, 1, 5}, 5},
		{"four", []float64{4, 1, 3, 2}, 2.5},
	}
	for _, tt := range tests {
		if got := medianOf(tt.in); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
	if !math.IsNaN(medianOf(nil)) {
		t.Error("median of nothing is not a number")
	}
}

func TestMedianFlatAndNest(t *testing.T) {
	runs := []map[string]float64{
		{"a.b": 10, "c": 1, "only.first": 4},
		{"a.b": 20, "c": 3},
	}
	med, partial := medianFlat(runs)
	if med["a.b"] != 15 || med["c"] != 2 || med["only.first"] != 4 {
		t.Errorf("medians %v", med)
	}
	if !reflect.DeepEqual(partial, []string{"only.first"}) {
		t.Errorf("partial %v", partial)
	}
	want := map[string]any{"a": map[string]any{"b": 15.0}, "c": 2.0, "only": map[string]any{"first": 4.0}}
	if got := nestFlat(med); !reflect.DeepEqual(got, want) {
		t.Errorf("nest %v, want %v", got, want)
	}
	// Nesting and flattening again is the identity.
	raw, _ := json.Marshal(nestFlat(med))
	back, err := flattenMetrics(raw)
	if err != nil || !reflect.DeepEqual(back, med) {
		t.Errorf("round trip %v, %v", back, err)
	}
}

func TestCheckAgreement(t *testing.T) {
	base := func() map[string]float64 {
		return map[string]float64{
			"delivery.delivered_per_second": 100, "fetch.small.p50_ms": 2, "startup.clean_ms": 1000,
			"disk.messages": 2000, // bookkeeping: never judged
		}
	}
	mod := func(f func(m map[string]float64)) map[string]float64 {
		m := base()
		f(m)
		return m
	}
	tests := []struct {
		name     string
		runs     []map[string]float64
		agree    bool
		disagree []string
	}{
		{"identical", []map[string]float64{base(), base()}, true, nil},
		{"10 percent exactly agrees", []map[string]float64{base(), mod(func(m map[string]float64) { m["startup.clean_ms"] = 1100 })}, true, nil},
		{"11 percent is listed", []map[string]float64{base(), mod(func(m map[string]float64) { m["startup.clean_ms"] = 1110 })}, false, []string{"startup.clean_ms"}},
		{"0 against 0 agrees", []map[string]float64{{"startup.clean_ms": 0}, {"startup.clean_ms": 0}}, true, nil},
		{"0 against x differs", []map[string]float64{{"startup.clean_ms": 0}, {"startup.clean_ms": 5}}, false, []string{"startup.clean_ms"}},
		{"a figure one run lacks", []map[string]float64{base(), mod(func(m map[string]float64) { delete(m, "fetch.small.p50_ms") })}, false, []string{"fetch.small.p50_ms"}},
		{"bookkeeping may differ", []map[string]float64{base(), mod(func(m map[string]float64) { m["disk.messages"] = 1 })}, true, nil},
		{"third run off against the first", []map[string]float64{base(), base(), mod(func(m map[string]float64) { m["delivery.delivered_per_second"] = 50 })}, false, []string{"delivery.delivered_per_second"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := checkAgreement(tt.runs, 10, gateRule{})
			if a.RunsAgree != tt.agree || !reflect.DeepEqual(a.Disagree, tt.disagree) {
				t.Fatalf("agree=%v disagree=%v, want %v %v", a.RunsAgree, a.Disagree, tt.agree, tt.disagree)
			}
			if !tt.agree && !strings.Contains(a.Summary, "runs do not agree on: "+tt.disagree[0]) {
				t.Errorf("summary %q does not say plainly what disagrees", a.Summary)
			}
		})
	}
	one := checkAgreement([]map[string]float64{base()}, 10, gateRule{})
	if !one.RunsAgree || !strings.Contains(one.Summary, "not checked") {
		t.Errorf("one run: %+v", one)
	}
}

func TestDiskFigures(t *testing.T) {
	w := &walkResult{Classes: map[string]*measure{}, AllocatedKnown: true}
	w.addTo(clsBlobs, measure{Files: 10, Dirs: 2, Apparent: 9000, Allocated: 12000})
	w.addTo(clsPebble, measure{Files: 5, Apparent: 3000, Allocated: 4000})
	d := diskFiguresOf(w, 8, 8000)
	if d.TotalAllocatedBytes != 16000 || d.Files != 15 || d.Inodes != 17 {
		t.Fatalf("totals %+v", d)
	}
	if *d.AllocatedBytesPerMsg != 2000 || *d.ApparentBytesPerMsg != 1500 || *d.RatioToRaw != 2 {
		t.Errorf("per message %v %v ratio %v", *d.AllocatedBytesPerMsg, *d.ApparentBytesPerMsg, *d.RatioToRaw)
	}
	if d.Components[clsBlobs].AllocatedBytes != 12000 || d.Components[clsSpool].Files != 0 {
		t.Errorf("components %+v", d.Components)
	}
	z := diskFiguresOf(w, 0, 0)
	if z.AllocatedBytesPerMsg != nil || z.RatioToRaw != nil {
		t.Errorf("no messages and no raw bytes must not divide: %+v", z)
	}
}

func TestPercentileFigures(t *testing.T) {
	var ms []float64
	for i := 1; i <= 100; i++ {
		ms = append(ms, float64(i))
	}
	f := percentileFigures(ms)
	if f.Count != 100 || *f.P50Ms != 50 || *f.P99Ms != 99 || *f.MaxMs != 100 {
		t.Errorf("%+v", f)
	}
	if e := percentileFigures(nil); e.Count != 0 || e.P50Ms != nil || e.MaxMs != nil {
		t.Errorf("empty: %+v", e)
	}
}

func TestBlockPercentileFigures(t *testing.T) {
	// block returns n samples of v, with every tenth one spiked to spike.
	block := func(n int, v, spike float64) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = v
			if spike > 0 && i%10 == 9 {
				out[i] = spike
			}
		}
		return out
	}
	join := func(bs ...[]float64) []float64 {
		var out []float64
		for _, b := range bs {
			out = append(out, b...)
		}
		return out
	}
	tests := []struct {
		name          string
		ms            []float64
		blocks        int
		p50, p99, max float64
		count         int64
	}{
		{"one disturbed block does not move the figures",
			join(block(100, 1, 0), block(100, 1, 0), block(100, 5, 40), block(100, 1, 0), block(100, 1, 0)),
			5, 1, 1, 40, 500},
		{"steady blocks give the plain figures",
			join(block(100, 2, 0), block(100, 2, 0), block(100, 2, 0)), 3, 2, 2, 2, 300},
		{"the median of the blocks, not the best",
			join(block(100, 1, 0), block(100, 2, 0), block(100, 3, 0)), 3, 2, 2, 3, 300},
		{"one block is the plain figure",
			block(100, 1, 9), 1, 1, 9, 9, 100},
		{"fewer samples than blocks falls back",
			[]float64{1, 2, 3}, 5, 2, 3, 3, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := blockPercentileFigures(tt.ms, tt.blocks)
			if f.Count != tt.count || *f.P50Ms != tt.p50 || *f.P99Ms != tt.p99 || *f.MaxMs != tt.max {
				t.Errorf("got count %d p50 %v p99 %v max %v, want %d %v %v %v",
					f.Count, *f.P50Ms, *f.P99Ms, *f.MaxMs, tt.count, tt.p50, tt.p99, tt.max)
			}
		})
	}
	// Over all samples the disturbed block would set p99.
	plain := percentileFigures(join(block(100, 1, 0), block(100, 1, 0), block(100, 5, 40), block(100, 1, 0), block(100, 1, 0)))
	if *plain.P99Ms == 1 {
		t.Error("the plain p99 should see the disturbed block; the case proves nothing")
	}
}
