package main

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// metricKind says how report-compare treats a flattened report key.
type metricKind int

const (
	// kindMeasured is a result: gated by the threshold. An unclassified key is
	// measured too, so a field added later fails safe instead of escaping.
	kindMeasured metricKind = iota
	// kindShown is printed with the measured results and never gated.
	kindShown
	// kindError is an error count, judged as a rate against its attempts.
	kindError
	// kindBookkeeping describes the run, not the server, and is not compared.
	kindBookkeeping
)

// metricDir says which way a measured result moves when it gets better.
type metricDir int

const (
	// dirNone is a result with no known direction: any move beyond the
	// threshold is treated as worse, so a new figure fails safe.
	dirNone metricDir = iota
	// dirLower is better when smaller: latency, memory, files, bytes.
	dirLower
	// dirHigher is better when larger: throughput.
	dirHigher
)

// benchPrefix is the key prefix of the figures of a baseline benchmark
// report. Its figures follow the same table as a load report's, so the
// prefix is dropped before a key is classified.
const benchPrefix = "figures."

// metricClasses classifies every numeric key a report can hold. A "*" matches
// exactly one path segment. The completeness test flattens a fully populated
// report and fails on a key no entry matches, so a new field must be placed
// here when it is added.
var metricClasses = []struct {
	pattern string
	kind    metricKind
	dir     metricDir
}{
	{"throughput.accepted_per_second", kindMeasured, dirHigher},
	{"throughput.accepted_messages", kindBookkeeping, dirNone},
	{"throughput.elapsed_seconds", kindBookkeeping, dirNone},
	{"throughput.sink_messages", kindBookkeeping, dirNone},

	{"smtp_latency.p50_ms", kindMeasured, dirLower},
	{"smtp_latency.p95_ms", kindMeasured, dirLower},
	{"smtp_latency.p99_ms", kindMeasured, dirLower},
	{"smtp_latency.max_ms", kindShown, dirNone},
	{"smtp_latency.count", kindBookkeeping, dirNone},

	{"errors.*", kindError, dirNone},

	{"delivery_delay.p50_ms", kindMeasured, dirLower},
	{"delivery_delay.p95_ms", kindMeasured, dirLower},
	{"delivery_delay.p99_ms", kindMeasured, dirLower},
	{"delivery_delay.max_ms", kindShown, dirNone},
	{"delivery_delay.lost", kindError, dirNone},
	{"delivery_delay.count", kindBookkeeping, dirNone},
	{"delivery_delay.sent", kindBookkeeping, dirNone},
	{"delivery_delay.seen", kindBookkeeping, dirNone},
	{"delivery_delay.seen_by_noop", kindBookkeeping, dirNone},
	{"delivery_delay.visible_before_accept", kindBookkeeping, dirNone},
	{"delivery_delay.unresolved", kindBookkeeping, dirNone},

	{"search_lag.p50_ms", kindMeasured, dirLower},
	{"search_lag.p95_ms", kindMeasured, dirLower},
	{"search_lag.p99_ms", kindMeasured, dirLower},
	{"search_lag.max_ms", kindShown, dirNone},
	{"search_lag.not_found", kindError, dirNone},
	{"search_lag.count", kindBookkeeping, dirNone},
	{"search_lag.found", kindBookkeeping, dirNone},
	{"search_lag.resolution_ms", kindBookkeeping, dirNone},

	{"clients.ops.*.p50_ms", kindMeasured, dirLower},
	{"clients.ops.*.p95_ms", kindMeasured, dirLower},
	{"clients.ops.*.p99_ms", kindMeasured, dirLower},
	{"clients.ops.*.max_ms", kindShown, dirNone},
	{"clients.ops.*.errors", kindError, dirNone},
	{"clients.ops.*.count", kindBookkeeping, dirNone},

	{"server.cpu_cores_avg", kindMeasured, dirLower},
	{"server.cpu_cores_max", kindMeasured, dirLower},
	{"server.resident_memory_bytes.avg", kindMeasured, dirLower},
	{"server.resident_memory_bytes.max", kindMeasured, dirLower},
	{"server.open_fds.avg", kindMeasured, dirLower},
	{"server.open_fds.max", kindMeasured, dirLower},
	{"server.blob_bytes_growth", kindMeasured, dirLower},
	{"server.blobs_growth", kindMeasured, dirLower},
	{"server.wal_fsync_p50_upper_ms", kindMeasured, dirLower},
	{"server.wal_fsync_p95_upper_ms", kindMeasured, dirLower},
	{"server.wal_fsync_p99_upper_ms", kindMeasured, dirLower},
	{"server.wal_fsync_interval_p99_max_upper_ms", kindMeasured, dirLower},
	{"server.wal_fsync_p50_over_ms", kindMeasured, dirLower},
	{"server.wal_fsync_p95_over_ms", kindMeasured, dirLower},
	{"server.wal_fsync_p99_over_ms", kindMeasured, dirLower},
	{"server.wal_fsync_interval_p99_max_over_ms", kindMeasured, dirLower},
	{"server.samples", kindBookkeeping, dirNone},
	{"server.failed_scrapes", kindBookkeeping, dirNone},
	{"server.max_gap_seconds", kindBookkeeping, dirNone},
	{"server.restarts_seen", kindBookkeeping, dirNone},
	{"server.wal_fsync_count", kindBookkeeping, dirNone},
	{"server.samples_file.*", kindBookkeeping, dirNone},
	{"server.raw_scrapes_file.*", kindBookkeeping, dirNone},

	// The baseline benchmark (loadgen bench). Its figures sit under
	// "figures." and the load sections above sit there too.
	{"delivery.delivered_per_second", kindMeasured, dirHigher},
	{"delivery.drain_seconds", kindMeasured, dirLower},
	{"delivery.accepted_messages", kindBookkeeping, dirNone},
	{"delivery.window_seconds", kindBookkeeping, dirNone},
	{"fetch.*.p50_ms", kindMeasured, dirLower},
	{"fetch.*.p99_ms", kindMeasured, dirLower},
	{"fetch.*.max_ms", kindShown, dirNone},
	{"fetch.*.count", kindBookkeeping, dirNone},
	{"startup.count", kindBookkeeping, dirNone},
	{"idle.count", kindBookkeeping, dirNone},
	{"raft.messages", kindBookkeeping, dirNone},
	{"startup.clean_ms", kindMeasured, dirLower},
	{"startup.rebuild_ms", kindMeasured, dirLower},
	{"idle.resident_memory_bytes", kindMeasured, dirLower},
	{"idle.open_fds", kindMeasured, dirLower},
	{"idle.clean_resident_memory_bytes", kindMeasured, dirLower},
	{"idle.clean_open_fds", kindMeasured, dirLower},
	{"raft.writes_per_message", kindMeasured, dirLower},
	{"raft.fsm_applies_per_message", kindMeasured, dirLower},
	{"raft.fsyncs_per_message", kindMeasured, dirLower},
	{"raft_cost.*.writes_per_message", kindMeasured, dirLower},
	{"raft_cost.*.fsm_applies_per_message", kindMeasured, dirLower},
	{"raft_cost.*.wal_fsyncs_per_message", kindMeasured, dirLower},
	{"raft_cost.*.sqlite_commits_per_message", kindMeasured, dirLower},
	{"raft_cost.*.bleve_batches_per_message", kindMeasured, dirLower},
	{"raft_cost.*.writes_per_recipient", kindMeasured, dirLower},
	{"raft_cost.*.wal_fsyncs_per_recipient", kindMeasured, dirLower},
	{"raft_cost.*.messages", kindBookkeeping, dirNone},
	{"raft_cost.*.recipients", kindBookkeeping, dirNone},
	{"disk.total_allocated_bytes", kindMeasured, dirLower},
	{"disk.total_apparent_bytes", kindMeasured, dirLower},
	{"disk.allocated_bytes_per_message", kindMeasured, dirLower},
	{"disk.apparent_bytes_per_message", kindMeasured, dirLower},
	{"disk.ratio_to_raw", kindMeasured, dirLower},
	{"disk.files", kindMeasured, dirLower},
	{"disk.inodes", kindMeasured, dirLower},
	{"disk.components.*.allocated_bytes", kindMeasured, dirLower},
	{"disk.components.*.files", kindMeasured, dirLower},
	{"disk.messages", kindBookkeeping, dirNone},
	{"disk.raw_seeded_bytes", kindBookkeeping, dirNone},
	{"agreement.*", kindBookkeeping, dirNone},
}

func patternMatches(pattern, key string) bool {
	ps, ks := strings.Split(pattern, "."), strings.Split(key, ".")
	if len(ps) != len(ks) {
		return false
	}
	for i := range ps {
		if ps[i] != "*" && ps[i] != ks[i] {
			return false
		}
	}
	return true
}

// classifyMetric returns the kind of key and whether the table names it.
func classifyMetric(key string) (metricKind, bool) {
	c, ok := classEntry(key)
	return c.kind, ok
}

// directionOf returns which way a measured key improves. A key the table does
// not name has none.
func directionOf(key string) metricDir {
	c, _ := classEntry(key)
	return c.dir
}

type classResult struct {
	kind metricKind
	dir  metricDir
}

func classEntry(key string) (classResult, bool) {
	key = strings.TrimPrefix(key, benchPrefix)
	for _, c := range metricClasses {
		if patternMatches(c.pattern, key) {
			return classResult{c.kind, c.dir}, true
		}
	}
	return classResult{kind: kindMeasured}, false
}

// errorRow is one error count of both reports with its rate.
type errorRow struct {
	Name               string
	Base, Cand         *float64
	BaseRate, CandRate *float64
	Verdict            string
	Agree              bool
}

type reportComparison struct {
	Measured []metricRow
	// Informational are the measured results the gate rule does not gate:
	// too few samples, or a latency difference under the floor. They never
	// count below.
	Informational []metricRow
	Errors        []errorRow
	Bookkeeping   int
	BadMeasured   int
	BadErrors     int
	// Worse and Better count measured results outside the threshold by
	// direction. Regressions is what --report-compare-gate regression fails
	// on: worse results, missing results and error rates that rose.
	Worse, Better, Regressions int
}

// attemptsFor returns the number of attempts an error count is a share of,
// from the flattened report holding it. The unsent count is not an attempt.
func attemptsFor(key string, flat map[string]float64) float64 {
	// A bench document holds the same keys under benchPrefix.
	prefix := ""
	if strings.HasPrefix(key, benchPrefix) {
		prefix = benchPrefix
		key = strings.TrimPrefix(key, benchPrefix)
	}
	switch {
	case strings.HasPrefix(key, "errors."):
		n := flat[prefix+"throughput.accepted_messages"]
		for k, v := range flat {
			if strings.HasPrefix(k, prefix+"errors.") && k != prefix+"errors.unsent" {
				n += v
			}
		}
		return n
	case key == "delivery_delay.lost":
		return flat[prefix+"delivery_delay.sent"]
	case key == "search_lag.not_found":
		return flat[prefix+"search_lag.found"] + flat[prefix+"search_lag.not_found"]
	case strings.HasPrefix(key, "clients.ops."):
		base := strings.TrimSuffix(key, ".errors")
		return flat[prefix+base+".count"] + flat[prefix+key]
	}
	return 0
}

func rateOf(key string, flat map[string]float64) (rate, count float64, ok bool) {
	count, ok = flat[key]
	if !ok {
		return 0, 0, false
	}
	if n := attemptsFor(key, flat); n > 0 {
		rate = count / n
	}
	return rate, count, true
}

// compareReports is compareReportsRule with the zero rule: every measured
// result is gated.
func compareReports(base, cand map[string]float64, threshold float64) reportComparison {
	return compareReportsRule(base, cand, threshold, gateRule{})
}

// compareReportsRule splits two flattened reports by metricClasses and judges
// each part by its own rule. threshold is a percent, and for error rates a
// number of percentage points: a relative change would fail 3 against 4
// errors in a million. A measured result the gate rule does not gate goes to
// Informational with the reason.
func compareReportsRule(base, cand map[string]float64, threshold float64, rule gateRule) reportComparison {
	var out reportComparison
	measuredBase, measuredCand := map[string]float64{}, map[string]float64{}
	shown := map[string]bool{}
	errKeys := map[string]struct{}{}
	bookkeeping := map[string]struct{}{}
	split := func(flat, measured map[string]float64) {
		for k, v := range flat {
			kind, _ := classifyMetric(k)
			switch kind {
			case kindMeasured, kindShown:
				measured[k] = v
				shown[k] = kind == kindShown
			case kindError:
				errKeys[k] = struct{}{}
			case kindBookkeeping:
				bookkeeping[k] = struct{}{}
			}
		}
	}
	split(base, measuredBase)
	split(cand, measuredCand)
	out.Bookkeeping = len(bookkeeping)

	for _, r := range compareMetrics(measuredBase, measuredCand, threshold) {
		if !shown[r.Name] {
			if n, ok := sampleCountOf(r.Name, base); ok {
				r.BaseN = &n
			}
			if n, ok := sampleCountOf(r.Name, cand); ok {
				r.CandN = &n
			}
			if why := rule.informational(r); why != "" {
				r.Informational = why
				if !r.Agree {
					r.Change = changeOf(r)
				}
				out.Informational = append(out.Informational, r)
				continue
			}
		}
		if shown[r.Name] {
			r.Agree, r.Verdict = true, "not gated"
		} else if !r.Agree {
			out.BadMeasured++
			r.Change = changeOf(r)
			switch {
			case r.Verdict == "missing" || r.Change == "worse":
				out.Regressions++
				if r.Change == "worse" {
					out.Worse++
				}
			case r.Change == "better":
				out.Better++
			}
		}
		out.Measured = append(out.Measured, r)
	}

	names := make([]string, 0, len(errKeys))
	for k := range errKeys {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		row := errorRow{Name: k}
		br, bc, bok := rateOf(k, base)
		cr, cc, cok := rateOf(k, cand)
		if bok {
			row.Base, row.BaseRate = &bc, &br
		}
		if cok {
			row.Cand, row.CandRate = &cc, &cr
		}
		switch {
		case !bok || !cok:
			row.Verdict = "missing"
		case math.Abs(cr-br)*100 > threshold:
			row.Verdict = "differs"
		default:
			row.Agree, row.Verdict = true, "agree"
		}
		if !row.Agree {
			out.BadErrors++
			// A rate that fell is an improvement; one that rose, or a
			// count only one report has, is a regression.
			if row.Verdict == "missing" || cr > br {
				out.Regressions++
			}
		}
		out.Errors = append(out.Errors, row)
	}
	return out
}

// changeOf says whether a measured result outside the threshold got worse or
// better, by the direction its key improves in. A key with no direction is
// worse: a figure added later fails safe. A missing result has no change.
func changeOf(r metricRow) string {
	if r.Base == nil || r.Cand == nil {
		return ""
	}
	delta := *r.Cand - *r.Base
	switch directionOf(r.Name) {
	case dirLower:
		if delta < 0 {
			return "better"
		}
	case dirHigher:
		if delta > 0 {
			return "better"
		}
	}
	return "worse"
}

func fmtRate(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return strconv.FormatFloat(*v*100, 'f', 4, 64)
}
