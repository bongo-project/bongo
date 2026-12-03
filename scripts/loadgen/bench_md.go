//go:build unix

package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// writeMarkdown writes the summary beside the JSON report: the figures that
// matter, whether the runs agreed, and what could not be measured.
func (d *benchDoc) writeMarkdown(w io.Writer) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	m := d.Meta
	p("# Baseline benchmark: %s\n\nGenerated %s.\n\n", m.Label, d.Generated.Format("2006-01-02 15:04:05 MST"))
	if d.Agreement.RunsAgree {
		p("**%s.**\n\n", d.Agreement.Summary)
	} else {
		p("**WARNING: %s** (threshold %.4g%%).\n\n", d.Agreement.Summary, d.Agreement.ThresholdPercent)
	}
	if !d.Valid {
		p("**WARNING: a run was invalid.** See the notes of each run below.\n\n")
	}
	p("## Setup\n\n| Item | Value |\n|---|---|\n")
	for _, row := range [][2]string{
		{"Version", m.Label}, {"Commit", orNA(m.Commit)}, {"Machine", fmt.Sprintf("%s, %d CPUs, %s/%s", orNA(m.MachineType), m.CPUs, m.GOOS, m.GOARCH)},
		{"File system", orNA(m.FileSystem)},
		{"Plan", fmt.Sprintf("%d accounts x %d messages, seed %s, size mix %s", m.Users, m.MessagesPerUser, m.Seed, m.SizeMix)},
		{"Load", fmt.Sprintf("SMTP offered at %.0f messages a second for %.0f s, with IMAP, DAV and the delivery probe", m.Rate, m.DurationSeconds)},
		{"Runs", fmt.Sprint(m.Runs)}, {"Figures", m.Aggregate},
	} {
		p("| %s | %s |\n", row[0], row[1])
	}
	p("\n")

	g := flatOf(d.Figures)
	get := func(k string) string {
		if v, ok := g[k]; ok {
			return fmt.Sprintf("%.4g", v)
		}
		return "not measured"
	}
	p("## Figures\n\n| Figure | Value |\n|---|---|\n")
	for _, row := range [][2]string{
		{"Delivered messages a second, index keeping up", "delivery.delivered_per_second"},
		{"Accepted messages a second (SMTP)", "throughput.accepted_per_second"},
		{"Drain after the last message (s)", "delivery.drain_seconds"},
		{"Search lag p50 (ms)", "search_lag.p50_ms"}, {"Search lag p99 (ms)", "search_lag.p99_ms"},
		{"IMAP login p50 (ms)", "clients.ops.login.p50_ms"}, {"IMAP login p99 (ms)", "clients.ops.login.p99_ms"},
		{"IMAP FETCH headers p50 (ms)", "clients.ops.fetch_headers.p50_ms"}, {"IMAP FETCH headers p99 (ms)", "clients.ops.fetch_headers.p99_ms"},
		{"DAV login (first request) p50 (ms)", "clients.ops.dav_login.p50_ms"}, {"DAV login (first request) p99 (ms)", "clients.ops.dav_login.p99_ms"},
		{"DAV PROPFIND p50 (ms)", "clients.ops.dav_propfind.p50_ms"}, {"DAV PROPFIND p99 (ms)", "clients.ops.dav_propfind.p99_ms"},
		{"Fetch small (4 KiB) p50 (ms)", "fetch.small.p50_ms"}, {"Fetch small p99 (ms)", "fetch.small.p99_ms"},
		{"Fetch large (1 MiB) p50 (ms)", "fetch.large.p50_ms"}, {"Fetch large p99 (ms)", "fetch.large.p99_ms"},
		{"Startup, clean (ms)", "startup.clean_ms"}, {"Startup, rebuild (ms)", "startup.rebuild_ms"},
		{"Resident memory during load, avg (bytes)", "server.resident_memory_bytes.avg"},
		{"Resident memory during load, max (bytes)", "server.resident_memory_bytes.max"},
		{"Resident memory, idle after clean start (bytes)", "idle.clean_resident_memory_bytes"},
		{"Resident memory, idle after rebuild start (bytes)", "idle.resident_memory_bytes"},
		{"Open files during load, max", "server.open_fds.max"}, {"Open files, idle after clean start", "idle.clean_open_fds"}, {"Open files, idle after rebuild start", "idle.open_fds"},
		{"Raft writes per message", "raft.writes_per_message"}, {"FSM applies per message", "raft.fsm_applies_per_message"},
		{"WAL fsyncs per message", "raft.fsyncs_per_message"},
		{"Quiet pass, 1 recipient: Raft writes per message", "raft_cost.single.writes_per_message"},
		{"Quiet pass, 1 recipient: FSM applies per message", "raft_cost.single.fsm_applies_per_message"},
		{"Quiet pass, 1 recipient: WAL fsyncs per message", "raft_cost.single.wal_fsyncs_per_message"},
		{"Quiet pass, 1 recipient: UserIndex.IndexMail SQLite commits per message", "raft_cost.single.sqlite_commits_per_message"},
		{"Quiet pass, 1 recipient: search index Index calls per message", "raft_cost.single.bleve_batches_per_message"},
		{"Quiet pass, several recipients: Raft writes per message", "raft_cost.multi.writes_per_message"},
		{"Quiet pass, several recipients: FSM applies per message", "raft_cost.multi.fsm_applies_per_message"},
		{"Quiet pass, several recipients: WAL fsyncs per message", "raft_cost.multi.wal_fsyncs_per_message"},
		{"Quiet pass, several recipients: UserIndex.IndexMail SQLite commits per message", "raft_cost.multi.sqlite_commits_per_message"},
		{"Quiet pass, several recipients: search index Index calls per message", "raft_cost.multi.bleve_batches_per_message"},
		{"Quiet pass, several recipients: recipients per message", "raft_cost.multi.recipients"},
		{"Quiet pass, several recipients: Raft writes per recipient", "raft_cost.multi.writes_per_recipient"},
		{"Quiet pass, several recipients: WAL fsyncs per recipient", "raft_cost.multi.wal_fsyncs_per_recipient"},
		{"Quiet pass: messages in each pass", "raft_cost.single.messages"},
		{"Disk, allocated bytes per message", "disk.allocated_bytes_per_message"},
		{"Disk, allocated over raw seeded bytes", "disk.ratio_to_raw"}, {"Disk, files", "disk.files"},
	} {
		p("| %s | %s |\n", row[0], get(row[1]))
	}
	p("\nThe SQLite figure counts UserIndex.IndexMail commits only: the header and preview writes of the same delivery are further SQLite commits, not counted. The search figure counts Index calls; scorch persists them asynchronously and may batch several into one bbolt commit, and its merger commits on its own. Neither is an fsync count.\n")
	p("\nDisk by component (allocated bytes, files):\n\n| Component | Allocated | Files |\n|---|---|---|\n")
	for _, cls := range storageClasses {
		a, af := g["disk.components."+cls+".allocated_bytes"], g["disk.components."+cls+".files"]
		p("| %s | %s | %.0f |\n", cls, human(int64(a)), af)
	}
	p("\n")

	if len(d.Agreement.Disagree) > 0 {
		p("## Figures the runs disagree on\n\n")
		for _, k := range d.Agreement.Disagree {
			p("- `%s`\n", k)
		}
		p("\n")
	}
	if a := d.Agreement; a.Runs > 1 {
		p("## Figures not gated (informational)\n\n")
		p("A figure is gated only with at least %.4g samples in every run and, for a latency, a difference of at least %.4g ms between runs. Start times and idle readings are one reading per run. These figures are reported, not judged:\n\n", a.MinSamples, a.MinLatencyMs)
		if len(a.Informational) == 0 {
			p("None.\n\n")
		} else {
			p("| Figure | Runs within the threshold | Reason |\n|---|---|---|\n")
			for _, n := range a.Informational {
				within := "yes"
				if !n.Agree {
					within = "no"
				}
				p("| `%s` | %s | %s |\n", n.Name, within, n.Reason)
			}
			p("\n")
		}
	}
	if len(d.NotMeas) > 0 {
		p("## Not measured\n\n")
		keys := make([]string, 0, len(d.NotMeas))
		for k := range d.NotMeas {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p("- `%s`: %s\n", k, d.NotMeas[k])
		}
		p("\n")
	}
	p("## Runs\n\n")
	for _, r := range d.Runs {
		p("- Run %d: valid %v, SMTP generator exit %d, drain %.1f s", r.Index, r.Valid, r.SMTPExit, r.DrainedIn)
		if len(r.Notes) > 0 {
			p("; %s", strings.Join(r.Notes, "; "))
		}
		p("\n")
	}
	p("\nSources: ")
	keys := make([]string, 0, len(m.Sources))
	for k := range m.Sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i > 0 {
			p("; ")
		}
		p("%s from %s", k, m.Sources[k])
	}
	p(".\n")
}

// flatOf flattens a nested figures object back to dotted keys.
func flatOf(tree map[string]any) map[string]float64 {
	out := map[string]float64{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch x := v.(type) {
		case float64:
			out[prefix] = x
		case map[string]any:
			for k, c := range x {
				name := k
				if prefix != "" {
					name = prefix + "." + k
				}
				walk(name, c)
			}
		}
	}
	walk("", tree)
	return out
}
