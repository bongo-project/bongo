package main

import (
	"fmt"
	"strings"
	"time"
)

// clientsSummary holds counts and timings only. It never holds an address,
// a password, a URL or error text.
type clientsSummary struct {
	RunID          string    `json:"run_id"`
	Start          time.Time `json:"start"`
	End            time.Time `json:"end"`
	ElapsedSeconds float64   `json:"elapsed_seconds"`
	Interrupted    bool      `json:"interrupted"`

	Params clientsParams `json:"params"`
	// SourceAddrs is bookkeeping for --source-addr, not a measurement.
	SourceAddrs []sourceCount        `json:"source_addrs,omitempty"`
	Ops         map[string]opSummary `json:"ops"`
	Idle        idleSummary          `json:"idle"`
	Active      activeSummary        `json:"active"`
	DAV         davSummary           `json:"dav"`
	POP3        pop3Summary          `json:"pop3"`
}

type clientsParams struct {
	IMAPIdle       int     `json:"imap_idle"`
	IMAPActive     int     `json:"imap_active"`
	DAV            int     `json:"dav"`
	Accounts       int     `json:"accounts"`
	DurationSecs   float64 `json:"duration_seconds"`
	TimeoutSecs    float64 `json:"timeout_seconds"`
	RampSecs       float64 `json:"ramp_seconds"`
	ActiveCycleSec float64 `json:"active_cycle_seconds"`
	FetchCount     int     `json:"fetch_count"`
	BodyShare      float64 `json:"body_share"`
	FlagEvery      int     `json:"flag_every"`
	DAVIntervalSec float64 `json:"dav_interval_seconds"`
	DAVWriteShare  float64 `json:"dav_write_share"`
	IdleRestartSec float64 `json:"idle_restart_seconds"`
	IMAPTLS        string  `json:"imap_tls,omitempty"`

	POP3         int     `json:"pop3"`
	POP3TLS      string  `json:"pop3_tls,omitempty"`
	POP3CycleSec float64 `json:"pop3_cycle_seconds"`
	RetrCount    int     `json:"pop3_retr_count"`
	DeleShare    float64 `json:"pop3_dele_share"`
}

// opSummary counts successes and times them; Errors holds a count per class
// and ErrorTotal their sum.
type opSummary struct {
	Count      int64            `json:"count"`
	P50Ms      float64          `json:"p50_ms"`
	P95Ms      float64          `json:"p95_ms"`
	P99Ms      float64          `json:"p99_ms"`
	MaxMs      float64          `json:"max_ms"`
	Errors     map[string]int64 `json:"errors"`
	ErrorTotal int64            `json:"error_total"`
}

type idleSummary struct {
	Open        int64 `json:"open"`
	MaxOpen     int64 `json:"max_open"`
	Reconnects  int64 `json:"reconnects"`
	Restarts    int64 `json:"restarts"`
	StoppedAuth int64 `json:"clients_stopped_after_auth_failures"`
}

type activeSummary struct {
	Cycles            int64 `json:"cycles"`
	Completed         int64 `json:"completed"`
	FetchSkippedEmpty int64 `json:"fetch_skipped_empty"`
	StoppedAuth       int64 `json:"clients_stopped_after_auth_failures"`
}

type davSummary struct {
	Cycles      int64 `json:"cycles"`
	Writes      int64 `json:"writes"`
	StoppedAuth int64 `json:"clients_stopped_after_auth_failures"`
}

type pop3Summary struct {
	Cycles       int64 `json:"cycles"`
	Completed    int64 `json:"completed"`
	Retrieved    int64 `json:"messages_retrieved"`
	Deleted      int64 `json:"messages_deleted"`
	SkippedEmpty int64 `json:"retr_skipped_empty"`
	StoppedAuth  int64 `json:"clients_stopped_after_auth_failures"`
}

// totals sums successes and errors. A completed connection is not counted as
// a success: a server that accepts every connection and refuses every login
// has not served the load.
func (s *clientsSummary) totals() (okN, errN int64) {
	for name, o := range s.Ops {
		if !isConnectOp(name) {
			okN += o.Count
		}
		errN += o.ErrorTotal
	}
	return okN, errN
}

// configErrorCounts lists the error classes that point at the run's setup,
// with their counts over every operation, such as "auth 3, tls 2". It is empty
// when there are none. Only counts are named, never an address or a message.
func configErrorCounts(s *clientsSummary) string {
	var parts []string
	for c := range numClasses {
		if !isConfigClass(c) {
			continue
		}
		var n int64
		for _, o := range s.Ops {
			n += o.Errors[classNames[c]]
		}
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", classNames[c], n))
		}
	}
	return strings.Join(parts, ", ")
}

func (r *clientsRunner) summary(runID string, start, end time.Time, interrupted bool) *clientsSummary {
	s := r.st
	o := r.cfg
	sum := &clientsSummary{
		RunID: runID, Start: start, End: end, ElapsedSeconds: end.Sub(start).Seconds(),
		Interrupted: interrupted, SourceAddrs: r.pool.counts(),
		Params: clientsParams{
			IMAPIdle: o.IMAPIdle, IMAPActive: o.IMAPActive, DAV: o.DAV, Accounts: len(r.accts),
			DurationSecs: o.Duration.Seconds(), TimeoutSecs: o.Timeout.Seconds(), RampSecs: o.Ramp.Seconds(),
			ActiveCycleSec: o.ActiveCycle.Seconds(), FetchCount: o.FetchCount, BodyShare: o.BodyShare,
			FlagEvery: o.FlagEvery, DAVIntervalSec: o.DAVInterval.Seconds(), DAVWriteShare: o.DAVWriteShare,
			IdleRestartSec: o.IdleRestart.Seconds(), IMAPTLS: o.IMAPTLS,
			POP3: o.POP3, POP3TLS: o.POP3TLS, POP3CycleSec: o.POP3Cycle.Seconds(), RetrCount: o.RetrCount, DeleShare: o.DeleShare,
		},
		Ops: make(map[string]opSummary, len(s.ops)),
		Idle: idleSummary{
			Open: s.idleOpen.Load(), MaxOpen: s.idleMaxOpen.Load(),
			Reconnects: s.idleReconnects.Load(), Restarts: s.idleRestart.Load(), StoppedAuth: s.idleStoppedAuth.Load(),
		},
		Active: activeSummary{
			Cycles: s.activeCycles.Load(), Completed: s.activeDone.Load(),
			FetchSkippedEmpty: s.fetchSkippedEmpty.Load(), StoppedAuth: s.activeStoppedAuth.Load(),
		},
		DAV: davSummary{Cycles: s.davCycles.Load(), Writes: s.davWrites.Load(), StoppedAuth: s.davStoppedAuth.Load()},
		POP3: pop3Summary{
			Cycles: s.pop3Cycles.Load(), Completed: s.pop3Done.Load(), Retrieved: s.pop3Retrieved.Load(),
			Deleted: s.pop3Deleted.Load(), SkippedEmpty: s.pop3SkippedEmpty.Load(), StoppedAuth: s.pop3StoppedAuth.Load(),
		},
	}
	for name, op := range s.ops {
		h := op.h.snapshot()
		q := func(p float64) float64 { v, _ := h.quantile(p); return v }
		sm := opSummary{
			Count: h.Count, P50Ms: q(0.50), P95Ms: q(0.95),
			P99Ms: q(0.99), MaxMs: float64(h.MaxUs) / 1000,
			Errors: map[string]int64{},
		}
		for c := range op.errs {
			n := op.errs[c].Load()
			sm.Errors[classNames[c]] = n
			sm.ErrorTotal += n
		}
		sum.Ops[name] = sm
	}
	return sum
}
