package observability

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestHandlerServesRegisteredMetrics(t *testing.T) {
	SMTPMessagesTotal.WithLabelValues("accepted").Inc()
	SMTPMessagesTotal.WithLabelValues("rejected").Inc()
	SMTPMessagesTotal.WithLabelValues("rejected").Inc()

	srv := httptest.NewServer(Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	s := string(body)

	for _, want := range []string{
		`bongo_smtp_messages_total{verdict="accepted"} 1`,
		`bongo_smtp_messages_total{verdict="rejected"} 2`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}

// TestLoadTestMetricsExported covers every unlabelled metric the load test
// reads. Unlabelled collectors are exported at zero, so no observation is needed.
func TestLoadTestMetricsExported(t *testing.T) {
	srv := httptest.NewServer(Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	s := string(body)

	for _, tt := range []struct{ name, kind string }{
		{"bongo_user_dbs_open", "gauge"},
		{"bongo_user_db_evictions_total", "counter"},
		{"bongo_search_index_backlog", "gauge"},
		{"bongo_raft_apply_seconds", "histogram"},
		{"bongo_queue_depth", "gauge"},
		{"bongo_raft_commit_lag_entries", "gauge"},
		{"bongo_raft_fsm_apply_seconds", "histogram"},
		{"bongo_pebble_compactions_total", "counter"},
		{"bongo_pebble_compaction_seconds_total", "counter"},
		{"bongo_pebble_compacted_bytes_total", "counter"},
		{"bongo_pebble_compaction_debt_bytes", "gauge"},
		{"bongo_pebble_compactions_in_progress", "gauge"},
		{"bongo_pebble_l0_sublevels", "gauge"},
		{"bongo_pebble_wal_fsync_seconds", "histogram"},
		{"bongo_pebble_disk_bytes", "gauge"},
		{"bongo_pebble_wal_files", "gauge"},
		{"bongo_pebble_flushes_total", "counter"},
		{"bongo_pebble_write_stalls_total", "counter"},
		{"bongo_pebble_write_stall_seconds_total", "counter"},
		{"bongo_blobs", "gauge"},
		{"bongo_blob_bytes", "gauge"},
		{"bongo_blob_gc_pass_seconds", "histogram"},
		{"bongo_blob_gc_deleted_total", "counter"},
		{"bongo_blob_gc_referenced_blobs", "gauge"},
		{"bongo_raft_snapshot_seconds", "histogram"},
		{"bongo_raft_snapshot_bytes", "gauge"},
		{"bongo_search_indexes_open", "gauge"},
		{"bongo_search_index_evictions_total", "counter"},
		{"bongo_protocol_connections", "gauge"},
		{"bongo_protocol_connections_accepted_total", "counter"},
		{"bongo_protocol_command_seconds", "histogram"},
		{"bongo_dav_requests_in_flight", "gauge"},
		{"bongo_dav_requests_total", "counter"},
		{"bongo_index_sqlite_commits_total", "counter"},
		{"bongo_index_bleve_batches_total", "counter"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if want := "# TYPE " + tt.name + " " + tt.kind; !strings.Contains(s, want) {
				t.Errorf("metrics output missing %q", want)
			}
		})
	}
}

// TestProcessMetricsExported guards the sampler in scripts/loadgen, which
// reads CPU, memory and open files from these three series. The collector
// reads /proc, so the series exist on Linux only.
func TestProcessMetricsExported(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the process collector reads /proc")
	}
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, name := range []string{"process_cpu_seconds_total", "process_resident_memory_bytes", "process_open_fds"} {
		if !strings.Contains(string(body), "# TYPE "+name+" ") {
			t.Errorf("metrics output missing %s", name)
		}
	}
}

// TestGoRuntimeMetricsExported guards the runbook's watch table, which names
// go_goroutines. Bongo serves its own registry, so the runtime collector that
// the default registry carries is absent unless it is registered here.
func TestGoRuntimeMetricsExported(t *testing.T) {
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, name := range []string{"go_goroutines", "go_memstats_heap_inuse_bytes"} {
		if !strings.Contains(string(body), "# TYPE "+name+" ") {
			t.Errorf("metrics output missing %s", name)
		}
	}
}

func TestRaftCommitLag(t *testing.T) {
	if got := testutil.ToFloat64(RaftCommitLagEntries); got != 0 {
		t.Fatalf("lag with no source = %v, want 0", got)
	}
	for _, tt := range []struct {
		name          string
		last, applied uint64
		want          float64
	}{
		{"behind", 10, 7, 3},
		{"caught up", 10, 10, 0},
		{"applied ahead does not underflow", 5, 9, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clear := SetRaftIndexSource(func() (uint64, uint64) { return tt.last, tt.applied })
			defer clear()
			if got := testutil.ToFloat64(RaftCommitLagEntries); got != tt.want {
				t.Errorf("lag = %v, want %v", got, tt.want)
			}
		})
	}
	if got := testutil.ToFloat64(RaftCommitLagEntries); got != 0 {
		t.Errorf("lag after clear = %v, want 0", got)
	}
}

func TestRaftIndexSourceClearIsCompareAndSwap(t *testing.T) {
	clearOld := SetRaftIndexSource(func() (uint64, uint64) { return 4, 0 })
	clearNew := SetRaftIndexSource(func() (uint64, uint64) { return 9, 0 })
	defer clearNew()
	clearOld()
	if got := testutil.ToFloat64(RaftCommitLagEntries); got != 9 {
		t.Fatalf("closing an older source unhooked the newer one: lag = %v, want 9", got)
	}
}

// TestFsyncHistogramConvertsNanosecondsToSeconds pins the unit: Pebble records
// nanoseconds, and a missed conversion is off by 1e9 yet still "increases".
func TestFsyncHistogramConvertsNanosecondsToSeconds(t *testing.T) {
	h := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "x",
		Buckets: []float64{1e5, 1e6, 1e7, 1e9},
	})
	h.Observe(2e6) // 2ms
	h.Observe(5e6) // 5ms

	count, sum, buckets := fsyncHistogram(h)
	if count != 2 {
		t.Errorf("count = %d, want 2", count)
	}
	if sum < 0.0069 || sum > 0.0071 {
		t.Errorf("sum = %v seconds, want about 0.007", sum)
	}
	if got := buckets[0.01]; got != 2 {
		t.Errorf("bucket le=0.01 = %d, want 2 (buckets %v)", got, buckets)
	}
	if got := buckets[0.001]; got != 0 {
		t.Errorf("bucket le=0.001 = %d, want 0", got)
	}
	if c, s, b := fsyncHistogram(nil); c != 0 || s != 0 || len(b) != 0 {
		t.Errorf("nil histogram = %d %v %v, want empty", c, s, b)
	}
}

func TestPebbleSourceClearIsCompareAndSwap(t *testing.T) {
	older := &pebble.Metrics{}
	older.Compact.Count = 1
	newer := &pebble.Metrics{}
	newer.Compact.Count = 7
	clearOld := SetPebbleMetricsSource(func() *pebble.Metrics { return older })
	clearNew := SetPebbleMetricsSource(func() *pebble.Metrics { return newer })
	defer clearNew()
	clearOld()

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(newPebbleCollector())
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() == "bongo_pebble_compactions_total" {
			if got := mf.GetMetric()[0].GetCounter().GetValue(); got != 7 {
				t.Fatalf("compactions = %v, want 7 from the newer source", got)
			}
			return
		}
	}
	t.Fatal("bongo_pebble_compactions_total not gathered")
}

func TestPebbleDiskParts(t *testing.T) {
	withLevels := func(sizes ...int64) *pebble.Metrics {
		m := &pebble.Metrics{}
		for i, sz := range sizes {
			m.Levels[i].Size = sz
		}
		return m
	}
	tests := []struct {
		name string
		m    func() *pebble.Metrics
		want map[string]uint64
	}{
		{"empty", func() *pebble.Metrics { return &pebble.Metrics{} },
			map[string]uint64{"tables": 0, "tables_obsolete": 0, "wal": 0, "wal_obsolete": 0, "other": 0}},
		{"tables over levels", func() *pebble.Metrics { return withLevels(100, 0, 0, 0, 0, 0, 2000) },
			map[string]uint64{"tables": 2100, "tables_obsolete": 0, "wal": 0, "wal_obsolete": 0, "other": 0}},
		{"every part", func() *pebble.Metrics {
			m := withLevels(300, 0, 0, 0, 0, 0, 700)
			m.Table.ObsoleteSize = 50
			m.Table.ZombieSize = 5
			m.WAL.PhysicalSize = 4 << 20
			m.WAL.Size = 1 << 20 // live data in a recycled log: not what is on disk
			m.WAL.ObsoletePhysicalSize = 8 << 20
			m.Compact.InProgressBytes = 42
			return m
		}, map[string]uint64{"tables": 1000, "tables_obsolete": 55, "wal": 4 << 20, "wal_obsolete": 8 << 20, "other": 42}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := tt.m()
			got := pebbleDiskParts(m)
			var sum uint64
			for _, p := range PebbleDiskParts {
				if got[p] != tt.want[p] {
					t.Errorf("%s = %d, want %d", p, got[p], tt.want[p])
				}
				sum += got[p]
			}
			if len(got) != len(PebbleDiskParts) {
				t.Errorf("parts = %v, want exactly %v", got, PebbleDiskParts)
			}
			if total := m.DiskSpaceUsage(); sum != total {
				t.Errorf("parts add up to %d, DiskSpaceUsage is %d", sum, total)
			}
		})
	}
}

func TestPebbleDiskBytesCollected(t *testing.T) {
	m := &pebble.Metrics{}
	m.Levels[0].Size = 3000
	m.WAL.PhysicalSize = 1000
	m.WAL.ObsoletePhysicalSize = 2000
	m.WAL.Files = 1
	m.WAL.ObsoleteFiles = 2
	m.Flush.Count = 4
	unhook := SetPebbleMetricsSource(func() *pebble.Metrics { return m })
	defer unhook()

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(newPebbleCollector())
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	got := map[string]float64{}
	for _, mf := range mfs {
		switch mf.GetName() {
		case "bongo_pebble_disk_bytes", "bongo_pebble_wal_files":
			for _, s := range mf.GetMetric() {
				got[mf.GetName()+"/"+s.GetLabel()[0].GetValue()] = s.GetGauge().GetValue()
			}
		case "bongo_pebble_flushes_total":
			got[mf.GetName()] = mf.GetMetric()[0].GetCounter().GetValue()
		}
	}
	want := map[string]float64{
		"bongo_pebble_disk_bytes/tables":          3000,
		"bongo_pebble_disk_bytes/tables_obsolete": 0,
		"bongo_pebble_disk_bytes/wal":             1000,
		"bongo_pebble_disk_bytes/wal_obsolete":    2000,
		"bongo_pebble_disk_bytes/other":           0,
		"bongo_pebble_wal_files/live":             1,
		"bongo_pebble_wal_files/obsolete":         2,
		"bongo_pebble_flushes_total":              4,
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %v (present %v), want %v", k, g, ok, v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("gathered %v, want exactly %v", got, want)
	}
}

// TestPebbleDiskPartsRealDatabase checks the split against a real database:
// before a flush the writes are in the log and no table exists; after it a
// table does; at both points the parts add up to Pebble's own figure.
func TestPebbleDiskPartsRealDatabase(t *testing.T) {
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	check := func(stage string) map[string]uint64 {
		t.Helper()
		m := db.Metrics()
		parts := pebbleDiskParts(m)
		var sum uint64
		for _, p := range PebbleDiskParts {
			sum += parts[p]
		}
		if total := m.DiskSpaceUsage(); sum != total {
			t.Errorf("%s: parts %v add up to %d, DiskSpaceUsage is %d", stage, parts, sum, total)
		}
		if parts["other"] == 0 {
			t.Errorf("%s: other = 0, want the manifest and options file", stage)
		}
		return parts
	}
	for i := range 200 {
		if err := db.Set([]byte("key-"+strconv.Itoa(i)), make([]byte, 512), pebble.Sync); err != nil {
			t.Fatalf("set: %v", err)
		}
	}
	before := check("before flush")
	if before["tables"] != 0 || before["wal"] < 200*512 {
		t.Errorf("before flush: tables %d, wal %d; want no table and at least %d log bytes", before["tables"], before["wal"], 200*512)
	}
	if err := db.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if after := check("after flush"); after["tables"] == 0 {
		t.Errorf("after flush: tables = 0, want the flushed table")
	}
}
