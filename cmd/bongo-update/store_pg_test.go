package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// pgTestStore opens the database named by BONGO_UPDATE_TEST_DSN with empty
// tables, or skips the test when it is not set.
func pgTestStore(t *testing.T) *pgStore {
	t.Helper()
	dsn := os.Getenv("BONGO_UPDATE_TEST_DSN")
	if dsn == "" {
		t.Skip("BONGO_UPDATE_TEST_DSN is not set")
	}
	st, err := openStore(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ctx := context.Background()
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatal("schema:", describeErr(err))
	}
	for _, q := range []string{"TRUNCATE seen", "TRUNCATE daily_counts", "TRUNCATE instances"} {
		if _, err := st.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func (s *pgStore) countSeen(t *testing.T, day string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `SELECT count(*) FROM seen WHERE day = $1::date`, day).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (s *pgStore) instances(t *testing.T, day, version string) int {
	t.Helper()
	var n int
	err := s.pool.QueryRow(context.Background(),
		`SELECT coalesce(sum(instances), 0) FROM daily_counts WHERE day = $1::date AND version = $2`, day, version).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (s *pgStore) countDays(t *testing.T) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `SELECT count(*) FROM daily_counts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// id is the instance ID n as 32 hex characters. id(0) is the all-zero test
// ID, which is never counted.
func id(n int) string { return fmt.Sprintf("%032x", n) }

func TestPGSchemaIdempotent(t *testing.T) {
	st := pgTestStore(t)
	for range 2 {
		if err := st.EnsureSchema(context.Background()); err != nil {
			t.Fatal(describeErr(err))
		}
	}
}

func TestPGRecordDistinct(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	for _, r := range [][3]string{
		{"2026-11-01", "1.0.0", id(1)},
		{"2026-11-01", "1.0.0", id(1)},
		{"2026-11-01", "1.0.1", id(1)},
		{"2026-11-01", "1.0.0", id(2)},
	} {
		if err := st.Record(ctx, r[0], r[1], r[2]); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	if got := st.countSeen(t, "2026-11-01"); got != 3 {
		t.Errorf("seen rows = %d, want 3", got)
	}
}

func TestPGRollup(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	rec := func(day, v string, n int) {
		t.Helper()
		for i := range n {
			if err := st.Record(ctx, day, v, id(i+1)); err != nil {
				t.Fatal(describeErr(err))
			}
		}
	}
	rec("2026-11-25", "1.0.0", 3)
	rec("2026-11-25", "1.0.1", 1)
	rec("2026-11-26", "1.0.0", 2)
	rec("2026-11-27", "1.0.0", 5) // today

	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	if got := st.instances(t, "2026-11-25", "1.0.0"); got != 3 {
		t.Errorf("25th 1.0.0 = %d", got)
	}
	if got := st.instances(t, "2026-11-25", "1.0.1"); got != 1 {
		t.Errorf("25th 1.0.1 = %d", got)
	}
	if got := st.instances(t, "2026-11-26", "1.0.0"); got != 2 {
		t.Errorf("26th = %d", got)
	}
	if got := st.countSeen(t, "2026-11-25") + st.countSeen(t, "2026-11-26"); got != 0 {
		t.Errorf("past seen rows remain: %d", got)
	}
	if got := st.countSeen(t, "2026-11-27"); got != 5 {
		t.Errorf("today's rows = %d, want 5", got)
	}
	if got := st.instances(t, "2026-11-27", "1.0.0"); got != 0 {
		t.Errorf("today was rolled up: %d", got)
	}

	// Idempotent: a second run changes nothing.
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	if got := st.instances(t, "2026-11-25", "1.0.0"); got != 3 {
		t.Errorf("second run changed the count: %d", got)
	}

	// A late row for a rolled-up day is added to it.
	if err := st.Record(ctx, "2026-11-25", "1.0.0", id(99)); err != nil {
		t.Fatal(describeErr(err))
	}
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	if got := st.instances(t, "2026-11-25", "1.0.0"); got != 4 {
		t.Errorf("late row: %d, want 4", got)
	}
}

func TestPGRetention(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	for _, day := range []string{"2025-10-26", "2025-10-27", "2025-10-28"} {
		if err := st.Record(ctx, day, "1.0.0", id(1)); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	// Roll all three up, keeping the cutoff far in the past.
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2000-01-01"); err != nil {
		t.Fatal(describeErr(err))
	}
	if got := st.countDays(t); got != 3 {
		t.Fatalf("counts = %d, want 3", got)
	}
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	if st.instances(t, "2025-10-26", "1.0.0") != 0 || st.instances(t, "2025-10-27", "1.0.0") != 1 || st.instances(t, "2025-10-28", "1.0.0") != 1 {
		t.Errorf("retention removed the wrong days; %d remain", st.countDays(t))
	}
}

func TestPGConcurrentRollupCountsOnce(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	const rows = 5000
	if _, err := st.pool.Exec(ctx, `INSERT INTO seen (day, version, instance_id)
		SELECT '2026-11-20', '1.0.0', lpad(to_hex(g), 32, '0') FROM generate_series(1, $1::int) g`, rows); err != nil {
		t.Fatal(describeErr(err))
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	start := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			errs <- st.Rollup(cctx, "2026-11-27", "2000-01-01", "2025-10-27")
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(describeErr(err))
		}
	}
	if got := st.instances(t, "2026-11-20", "1.0.0"); got != rows {
		t.Errorf("instances = %d, want %d", got, rows)
	}
}

// instanceRow reads one instances row; ok is false when there is none.
func (s *pgStore) instanceRow(t *testing.T, instanceID string) (first, last, version string, ok bool) {
	t.Helper()
	err := s.pool.QueryRow(context.Background(),
		`SELECT first_day::text, last_day::text, version FROM instances WHERE instance_id = $1`, instanceID).Scan(&first, &last, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return first, last, version, true
}

func (s *pgStore) newInstances(t *testing.T, day, version string) int {
	t.Helper()
	var n int
	err := s.pool.QueryRow(context.Background(),
		`SELECT coalesce(sum(new_instances), 0) FROM daily_counts WHERE day = $1::date AND version = $2`, day, version).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPGRecordInstance(t *testing.T) {
	type check struct{ day, version string }
	tests := []struct {
		name                     string
		checks                   []check
		first, last, wantVersion string
	}{
		{"first check", []check{{"2026-11-01", "1.0.0"}}, "2026-11-01", "2026-11-01", "1.0.0"},
		{"later day takes its version", []check{{"2026-11-01", "1.0.0"}, {"2026-11-03", "1.1.0"}}, "2026-11-01", "2026-11-03", "1.1.0"},
		{"earlier day moves first back only", []check{{"2026-11-03", "1.1.0"}, {"2026-11-01", "1.0.0"}}, "2026-11-01", "2026-11-03", "1.1.0"},
		{"same day last check wins", []check{{"2026-11-03", "1.0.0"}, {"2026-11-03", "1.1.0"}}, "2026-11-03", "2026-11-03", "1.1.0"},
		{"downgrade on a later day is kept", []check{{"2026-11-01", "1.1.0"}, {"2026-11-02", "1.0.0"}}, "2026-11-01", "2026-11-02", "1.0.0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := pgTestStore(t)
			for _, c := range tc.checks {
				if err := st.Record(context.Background(), c.day, c.version, id(7)); err != nil {
					t.Fatal(describeErr(err))
				}
			}
			first, last, v, ok := st.instanceRow(t, id(7))
			if !ok || first != tc.first || last != tc.last || v != tc.wantVersion {
				t.Errorf("row (%s, %s, %s, %t), want (%s, %s, %s)", first, last, v, ok, tc.first, tc.last, tc.wantVersion)
			}
		})
	}
}

// TestPGTestIDNeverCounted pins the exclusion of the all-zero ID that
// stats.sh applies by hand: it stays in the day's seen set but is not written
// to instances and not counted by the rollup.
func TestPGTestIDNeverCounted(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	for _, r := range [][2]string{{"2026-11-25", id(0)}, {"2026-11-25", strings.Repeat("0", 32)}, {"2026-11-25", id(1)}} {
		if err := st.Record(ctx, r[0], "1.0.0", r[1]); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	if got := st.countSeen(t, "2026-11-25"); got != 2 {
		t.Errorf("seen rows = %d, want 2 (test ID and id 1)", got)
	}
	if _, _, _, ok := st.instanceRow(t, id(0)); ok {
		t.Error("the test ID was written to instances")
	}
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	if got := st.instances(t, "2026-11-25", "1.0.0"); got != 1 {
		t.Errorf("instances = %d, want 1", got)
	}
	if got := st.newInstances(t, "2026-11-25", "1.0.0"); got != 1 {
		t.Errorf("new instances = %d, want 1", got)
	}
	if got := st.countSeen(t, "2026-11-25"); got != 0 {
		t.Errorf("the test ID's seen row was kept: %d", got)
	}

	// A day with only the test ID writes no count at all.
	if err := st.Record(ctx, "2026-11-26", "1.0.0", id(0)); err != nil {
		t.Fatal(describeErr(err))
	}
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	if got := st.instances(t, "2026-11-26", "1.0.0"); got != 0 {
		t.Errorf("test-only day counted %d", got)
	}

	// A test ID row that reached instances some other way is neither
	// reported as active nor kept by the rollup.
	if _, err := st.pool.Exec(ctx, `INSERT INTO instances VALUES ($1, '2026-11-26', '2026-11-26', '1.0.0')`, id(0)); err != nil {
		t.Fatal(err)
	}
	active, err := st.ActiveSince(ctx, "2026-11-01")
	if err != nil {
		t.Fatal(describeErr(err))
	}
	if len(active) != 1 || active[0].Instances != 1 {
		t.Errorf("active = %+v, want only id 1", active)
	}
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	if _, _, _, ok := st.instanceRow(t, id(0)); ok {
		t.Error("the rollup kept a test ID row in instances")
	}
}

func TestPGRollupNewInstances(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	rec := func(day, v string, n int) {
		t.Helper()
		if err := st.Record(ctx, day, v, id(n)); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	rec("2026-11-01", "1.0.0", 1) // id 1 first seen earlier
	rec("2026-11-25", "1.0.0", 1) // seen again: not new
	rec("2026-11-25", "1.0.0", 2) // first seen: new
	rec("2026-11-25", "1.0.0", 3) // upgrades during the day: new under both
	rec("2026-11-25", "1.0.1", 3)
	rec("2026-11-26", "1.0.1", 2) // second day: not new
	if err := st.Rollup(ctx, "2026-11-27", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	tests := []struct {
		day, version        string
		instances, newCount int
	}{
		{"2026-11-01", "1.0.0", 1, 1},
		{"2026-11-25", "1.0.0", 3, 2},
		{"2026-11-25", "1.0.1", 1, 1},
		{"2026-11-26", "1.0.1", 1, 0},
	}
	for _, tc := range tests {
		if got := st.instances(t, tc.day, tc.version); got != tc.instances {
			t.Errorf("%s %s instances = %d, want %d", tc.day, tc.version, got, tc.instances)
		}
		if got := st.newInstances(t, tc.day, tc.version); got != tc.newCount {
			t.Errorf("%s %s new = %d, want %d", tc.day, tc.version, got, tc.newCount)
		}
	}
}

// TestPGInstancesExpire pins the 30-day rule: a row last seen before the
// active cutoff is deleted, one on it is kept, and an instance that returns
// after its row was deleted counts as new again.
func TestPGInstancesExpire(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 0, 30, 0, 0, time.UTC) // cutoff 2026-11-04
	for _, r := range []struct {
		day string
		n   int
	}{{"2026-11-03", 1}, {"2026-11-04", 2}, {"2026-12-03", 3}} {
		if err := st.Record(ctx, r.day, "1.0.0", id(r.n)); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	if err := st.Rollup(ctx, utcDay(now), activeCutoff(now), retentionCutoff(now)); err != nil {
		t.Fatal(describeErr(err))
	}
	for _, tc := range []struct {
		n    int
		kept bool
	}{{1, false}, {2, true}, {3, true}} {
		if _, _, _, ok := st.instanceRow(t, id(tc.n)); ok != tc.kept {
			t.Errorf("id %d kept = %t, want %t", tc.n, ok, tc.kept)
		}
	}

	// id 1 comes back: it is new again.
	if err := st.Record(ctx, "2026-12-04", "1.0.0", id(1)); err != nil {
		t.Fatal(describeErr(err))
	}
	later := now.AddDate(0, 0, 1)
	if err := st.Rollup(ctx, utcDay(later), activeCutoff(later), retentionCutoff(later)); err != nil {
		t.Fatal(describeErr(err))
	}
	if got := st.newInstances(t, "2026-12-04", "1.0.0"); got != 1 {
		t.Errorf("returning instance new = %d, want 1", got)
	}
}

func TestPGReadQueries(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	for _, r := range []struct {
		day, version string
		n            int
	}{
		{"2026-12-03", "1.10.0", 1},
		{"2026-12-03", "1.9.0", 2},
		{"2026-12-03", "1.9.0", 3},
		{"2026-12-01", "1.9.0", 4},
		{"2026-12-03", "1.10.0", 4}, // id 4's latest version is 1.10.0
		{"2026-11-01", "1.0.0", 5},  // before the active window
	} {
		if err := st.Record(ctx, r.day, r.version, id(r.n)); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	if err := st.Rollup(ctx, "2026-12-04", "2000-01-01", "2025-10-27"); err != nil {
		t.Fatal(describeErr(err))
	}
	day, err := st.CountsOnDay(ctx, "2026-12-03")
	if err != nil {
		t.Fatal(describeErr(err))
	}
	wantDay := []versionCount{{"1.10.0", 2, 1}, {"1.9.0", 2, 2}}
	if fmt.Sprint(day) != fmt.Sprint(wantDay) {
		t.Errorf("day = %v, want %v", day, wantDay)
	}
	active, err := st.ActiveSince(ctx, "2026-11-04")
	if err != nil {
		t.Fatal(describeErr(err))
	}
	wantActive := []versionCount{{"1.10.0", 2, 0}, {"1.9.0", 2, 0}}
	if fmt.Sprint(active) != fmt.Sprint(wantActive) {
		t.Errorf("active = %v, want %v", active, wantActive)
	}
	none, err := st.CountsOnDay(ctx, "2026-12-02")
	if err != nil || len(none) != 0 {
		t.Errorf("empty day = %v, %v", none, err)
	}
}

// TestPGMetricsEndToEnd scrapes a real database: the figures are right and
// no instance ID reaches the output.
func TestPGMetricsEndToEnd(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 0, 30, 0, 0, time.UTC)
	ids := []string{id(0xabc1), id(0xabc2), id(0xabc3), id(0)}
	for _, r := range []struct {
		day, version string
		who          string
	}{
		{"2026-11-20", "0.16.2", ids[0]},
		{"2026-12-03", "0.17.0", ids[0]},
		{"2026-12-03", "0.17.0", ids[1]},
		{"2026-12-03", "0.16.2", ids[2]},
		{"2026-12-03", "0.17.0", ids[3]},
		{"2026-12-04", "0.17.0", ids[2]}, // today: active, not yesterday
	} {
		if err := st.Record(ctx, r.day, r.version, r.who); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	if err := st.Rollup(ctx, utcDay(now), activeCutoff(now), retentionCutoff(now)); err != nil {
		t.Fatal(describeErr(err))
	}
	h := newMetricsHandler(st, func() time.Time { return now }, (&logCapture{}).logf)
	rec := scrape(h, http.MethodGet, "/metrics")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`bongo_update_instances_seen_yesterday{version="0.16.2"} 1`,
		`bongo_update_instances_seen_yesterday{version="0.17.0"} 2`,
		`bongo_update_instances_new_yesterday{version="0.16.2"} 1`,
		`bongo_update_instances_new_yesterday{version="0.17.0"} 1`,
		`bongo_update_instances_active_30d{version="0.17.0"} 3`,
		"bongo_update_instances_seen_yesterday_all 3\n",
		"bongo_update_instances_new_yesterday_all 2\n",
		"bongo_update_instances_active_30d_all 3\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("output lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `active_30d{version="0.16.2"}`) {
		t.Errorf("active counted an instance under an old version:\n%s", body)
	}
	for _, x := range ids {
		if short := strings.TrimLeft(x, "0"); strings.Contains(body, x) || (short != "" && strings.Contains(body, short)) {
			t.Errorf("output contains instance ID %s", x)
		}
	}
}

// TestPGSchemaColumns is the live counterpart of
// TestSchemaHasNoIdentifyingColumns: the database holds exactly these
// tables and columns.
func TestPGSchemaColumns(t *testing.T) {
	st := pgTestStore(t)
	rows, err := st.pool.Query(context.Background(), `SELECT table_name, column_name FROM information_schema.columns
WHERE table_schema = current_schema() AND table_name IN ('seen', 'daily_counts', 'instances')`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for rows.Next() {
		var tbl, col string
		if err := rows.Scan(&tbl, &col); err != nil {
			t.Fatal(err)
		}
		got[tbl+"."+col] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(allowedColumns) {
		t.Errorf("columns %v, want %v", got, allowedColumns)
	}
}

// TestPGSchemaUpgrade starts from the schema before instances existed, with
// a count already written, and checks EnsureSchema keeps it.
func TestPGSchemaUpgrade(t *testing.T) {
	st := pgTestStore(t)
	ctx := context.Background()
	for _, q := range []string{
		"DROP TABLE daily_counts", "DROP TABLE instances",
		`CREATE TABLE daily_counts (day DATE NOT NULL, version TEXT NOT NULL, instances BIGINT NOT NULL, PRIMARY KEY (day, version))`,
		`INSERT INTO daily_counts VALUES ('2026-11-01', '1.0.0', 5)`,
	} {
		if _, err := st.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := st.EnsureSchema(ctx); err != nil {
			t.Fatal(describeErr(err))
		}
	}
	if st.instances(t, "2026-11-01", "1.0.0") != 5 || st.newInstances(t, "2026-11-01", "1.0.0") != 0 {
		t.Error("the existing count was not kept with new_instances 0")
	}
	if err := st.Record(ctx, "2026-11-02", "1.0.0", id(1)); err != nil {
		t.Fatal(describeErr(err))
	}
}
