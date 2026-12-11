package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCounts is a countReader that returns fixed rows and records the days
// it was asked for.
type fakeCounts struct {
	mu     sync.Mutex
	day    []versionCount
	active []versionCount
	err    error
	asked  []string
}

func (f *fakeCounts) CountsOnDay(_ context.Context, day string) ([]versionCount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "day "+day)
	return f.day, f.err
}

func (f *fakeCounts) ActiveSince(_ context.Context, day string) ([]versionCount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "active "+day)
	return f.active, f.err
}

var metricsNow = time.Date(2026, 12, 4, 0, 30, 0, 0, time.UTC)

func newTestMetrics(c countReader) (*metricsHandler, *logCapture) {
	lc := &logCapture{}
	return newMetricsHandler(c, func() time.Time { return metricsNow }, lc.logf), lc
}

func scrape(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

const goldenMetrics = `# HELP bongo_update_instances_seen_yesterday Instances seen on the last completed UTC day, by version.
# TYPE bongo_update_instances_seen_yesterday gauge
bongo_update_instances_seen_yesterday{version="0.16.2"} 4
bongo_update_instances_seen_yesterday{version="0.17.0"} 7
# HELP bongo_update_instances_new_yesterday Instances first seen on the last completed UTC day and not in the 30 days before it, by version.
# TYPE bongo_update_instances_new_yesterday gauge
bongo_update_instances_new_yesterday{version="0.16.2"} 0
bongo_update_instances_new_yesterday{version="0.17.0"} 2
# HELP bongo_update_instances_active_30d Instances last seen on or after the day 30 days before today, by latest version.
# TYPE bongo_update_instances_active_30d gauge
bongo_update_instances_active_30d{version="0.16.2"} 3
bongo_update_instances_active_30d{version="0.17.0"} 9
# HELP bongo_update_instances_seen_yesterday_all Sum over versions of instances seen on the last completed UTC day; an instance seen under two versions counts twice.
# TYPE bongo_update_instances_seen_yesterday_all gauge
bongo_update_instances_seen_yesterday_all 11
# HELP bongo_update_instances_new_yesterday_all Sum over versions of instances first seen on the last completed UTC day; an instance seen under two versions counts twice.
# TYPE bongo_update_instances_new_yesterday_all gauge
bongo_update_instances_new_yesterday_all 2
# HELP bongo_update_instances_active_30d_all Distinct instances last seen on or after the day 30 days before today.
# TYPE bongo_update_instances_active_30d_all gauge
bongo_update_instances_active_30d_all 12
`

const emptyMetrics = `# HELP bongo_update_instances_seen_yesterday Instances seen on the last completed UTC day, by version.
# TYPE bongo_update_instances_seen_yesterday gauge
# HELP bongo_update_instances_new_yesterday Instances first seen on the last completed UTC day and not in the 30 days before it, by version.
# TYPE bongo_update_instances_new_yesterday gauge
# HELP bongo_update_instances_active_30d Instances last seen on or after the day 30 days before today, by latest version.
# TYPE bongo_update_instances_active_30d gauge
# HELP bongo_update_instances_seen_yesterday_all Sum over versions of instances seen on the last completed UTC day; an instance seen under two versions counts twice.
# TYPE bongo_update_instances_seen_yesterday_all gauge
bongo_update_instances_seen_yesterday_all 0
# HELP bongo_update_instances_new_yesterday_all Sum over versions of instances first seen on the last completed UTC day; an instance seen under two versions counts twice.
# TYPE bongo_update_instances_new_yesterday_all gauge
bongo_update_instances_new_yesterday_all 0
# HELP bongo_update_instances_active_30d_all Distinct instances last seen on or after the day 30 days before today.
# TYPE bongo_update_instances_active_30d_all gauge
bongo_update_instances_active_30d_all 0
`

func goldenCounts() *fakeCounts {
	return &fakeCounts{
		day: []versionCount{
			{Version: "0.16.2", Instances: 4, New: 0},
			{Version: "0.17.0", Instances: 7, New: 2},
		},
		active: []versionCount{
			{Version: "0.16.2", Instances: 3},
			{Version: "0.17.0", Instances: 9},
		},
	}
}

func TestMetricsGolden(t *testing.T) {
	tests := []struct {
		name   string
		counts *fakeCounts
		want   string
	}{
		{"seeded", goldenCounts(), goldenMetrics},
		{"empty", &fakeCounts{}, emptyMetrics},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newTestMetrics(tc.counts)
			rec := scrape(h, http.MethodGet, "/metrics")
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d", rec.Code)
			}
			if got := rec.Body.String(); got != tc.want {
				t.Errorf("body:\n%s\nwant:\n%s", got, tc.want)
			}
			if ct := rec.Header().Get("Content-Type"); ct != metricsContentType {
				t.Errorf("Content-Type %q", ct)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("Cache-Control %q", cc)
			}
		})
	}
}

// TestMetricsAsksForUTCDays pins the two days queried: yesterday is the last
// completed UTC day and the active window starts 30 days before today, both
// from the UTC clock whatever the local zone.
func TestMetricsAsksForUTCDays(t *testing.T) {
	tests := []struct {
		name string
		now  time.Time
		want []string
	}{
		{"just after midnight", metricsNow, []string{"day 2026-12-03", "active 2026-11-04"}},
		{"zone ahead of utc", time.Date(2026, 12, 5, 2, 0, 0, 0, time.FixedZone("x", 5*3600)), []string{"day 2026-12-03", "active 2026-11-04"}},
		{"new year", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), []string{"day 2026-12-31", "active 2026-12-02"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeCounts{}
			h := newMetricsHandler(fc, func() time.Time { return tc.now }, (&logCapture{}).logf)
			if rec := scrape(h, http.MethodGet, "/metrics"); rec.Code != http.StatusOK {
				t.Fatalf("status %d", rec.Code)
			}
			if strings.Join(fc.asked, ",") != strings.Join(tc.want, ",") {
				t.Errorf("asked %v, want %v", fc.asked, tc.want)
			}
		})
	}
}

func TestMetricsRouting(t *testing.T) {
	tests := []struct {
		method, target string
		status         int
		allow          string
	}{
		{http.MethodGet, "/metrics", http.StatusOK, ""},
		{http.MethodHead, "/metrics", http.StatusOK, ""},
		{http.MethodGet, "/metrics?x=1", http.StatusOK, ""},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed, "GET, HEAD"},
		{http.MethodPut, "/metrics", http.StatusMethodNotAllowed, "GET, HEAD"},
		{http.MethodDelete, "/metrics", http.StatusMethodNotAllowed, "GET, HEAD"},
		{http.MethodOptions, "/metrics", http.StatusMethodNotAllowed, "GET, HEAD"},
		{http.MethodPatch, "/metrics", http.StatusMethodNotAllowed, "GET, HEAD"},
		{http.MethodGet, "/", http.StatusNotFound, ""},
		{http.MethodGet, "/metrics/", http.StatusNotFound, ""},
		{http.MethodGet, "/metrics/x", http.StatusNotFound, ""},
		{http.MethodGet, "//metrics", http.StatusNotFound, ""},
		{http.MethodGet, "/./metrics", http.StatusNotFound, ""},
		{http.MethodGet, "/Metrics", http.StatusNotFound, ""},
		{http.MethodGet, "/v1/check", http.StatusNotFound, ""},
		{http.MethodGet, "/healthz", http.StatusNotFound, ""},
		{http.MethodPost, "/other", http.StatusNotFound, ""},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			fc := goldenCounts()
			h, _ := newTestMetrics(fc)
			rec := scrape(h, tc.method, tc.target)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d", rec.Code, tc.status)
			}
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Errorf("Allow %q, want %q", got, tc.allow)
			}
			if tc.status != http.StatusOK && len(fc.asked) != 0 {
				t.Errorf("a refused request queried the database: %v", fc.asked)
			}
			if tc.status != http.StatusOK && strings.Contains(rec.Body.String(), "bongo_update_") {
				t.Errorf("a refused request got metrics: %q", rec.Body.String())
			}
		})
	}
}

// TestMetricsNotOnPublicHandler keeps /metrics off the main listener.
func TestMetricsNotOnPublicHandler(t *testing.T) {
	h, _, _ := newTestHandler(goodConfig)
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		if rec := do(h, m, "/metrics", ""); rec.Code != http.StatusNotFound {
			t.Errorf("%s /metrics on the public handler: %d", m, rec.Code)
		}
	}
}

func TestMetricsQueryErrorGives500(t *testing.T) {
	fc := goldenCounts()
	fc.err = errors.New("connection to secret-host failed")
	h, lc := newTestMetrics(fc)
	rec := scrape(h, http.MethodGet, "/metrics")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "bongo_update_") || strings.Contains(rec.Body.String(), "secret-host") {
		t.Errorf("body %q", rec.Body.String())
	}
	if len(lc.lines) != 1 || strings.Contains(lc.lines[0], "secret-host") {
		t.Errorf("log %v", lc.lines)
	}
}

// TestMetricsSecondQueryErrorGives500 checks that a failure after the first
// query still gives no partial document.
func TestMetricsSecondQueryErrorGives500(t *testing.T) {
	h, _ := newTestMetrics(&failActive{fakeCounts: goldenCounts()})
	if rec := scrape(h, http.MethodGet, "/metrics"); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "bongo_update_") {
		t.Errorf("status %d body %q", rec.Code, rec.Body.String())
	}
}

type failActive struct{ *fakeCounts }

func (failActive) ActiveSince(context.Context, string) ([]versionCount, error) {
	return nil, errors.New("boom")
}

func TestLabelEscaping(t *testing.T) {
	var b strings.Builder
	family(&b, "x", "h", []series{{version: "a\"b\\c\nd", value: 1}})
	want := "# HELP x h\n# TYPE x gauge\nx{version=\"a\\\"b\\\\c\\nd\"} 1\n"
	if b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
}

func TestMetricsServerLimits(t *testing.T) {
	if metricsTimeout >= newServer(":0", nil).WriteTimeout {
		t.Errorf("metricsTimeout %s is not below the server's WriteTimeout", metricsTimeout)
	}
}
