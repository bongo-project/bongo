package observability

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPublishDiskUsageAppearsOnMetrics(t *testing.T) {
	PublishDiskUsage(map[string]int64{"pebble": 100, "raft_log": 20, "sqlite": 7}, 9, time.Unix(1700000000, 0))
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	scrape := func() string {
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	body := scrape()
	for _, want := range []string{
		`bongo_disk_bytes{component="pebble"} 100`,
		`bongo_disk_bytes{component="raft_log"} 20`,
		`bongo_disk_bytes{component="sqlite"} 7`,
		`bongo_disk_usage_sampled_timestamp_seconds 1.7e+09`,
		`bongo_raft_log_entries 9`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	// A component without a sample is absent, not zero.
	if strings.Contains(body, `component="blobs"`) {
		t.Error("blobs reported without a figure")
	}
	// A second sample without sqlite removes it again.
	PublishDiskUsage(map[string]int64{"pebble": 1}, 0, time.Unix(1700000600, 0))
	if strings.Contains(scrape(), `component="sqlite"`) {
		t.Error("stale sqlite figure survived the next sample")
	}
}
