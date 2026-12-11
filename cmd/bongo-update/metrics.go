package main

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// metricsTimeout bounds the queries of one scrape, below the server's
// WriteTimeout.
const metricsTimeout = 5 * time.Second

const metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

// metricsHandler serves aggregate counts in the Prometheus text format on the
// private metrics listener. Like handler it is the server's Handler with no
// mux, and it reads the request method and path only. The output holds no
// instance ID and no request data. Values are read from the database on
// every scrape; nothing is cached.
type metricsHandler struct {
	counts countReader
	now    func() time.Time
	logf   func(string, ...any)
}

func newMetricsHandler(c countReader, now func() time.Time, logf func(string, ...any)) *metricsHandler {
	return &metricsHandler{counts: c, now: now, logf: logf}
}

func (h *metricsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// An exact comparison: no path cleaning, so no redirect can echo the path.
	if r.URL.EscapedPath() != "/metrics" {
		metricsReply(w, http.StatusNotFound, "not found\n", "")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		metricsReply(w, http.StatusMethodNotAllowed, "method not allowed\n", "GET, HEAD")
		return
	}
	// The whole document is built first, so a failing query gives a clean 500
	// and never a truncated 200.
	ctx, cancel := context.WithTimeout(r.Context(), metricsTimeout)
	defer cancel()
	body, err := h.render(ctx)
	if err != nil {
		h.logf("metrics query failed: %s", describeErr(err))
		metricsReply(w, http.StatusInternalServerError, "internal error\n", "")
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", metricsContentType)
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(body))
}

func metricsReply(w http.ResponseWriter, status int, body, allow string) {
	hd := w.Header()
	hd.Set("Content-Type", "text/plain; charset=utf-8")
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	if allow != "" {
		hd.Set("Allow", allow)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// render runs every query, then writes the families. Yesterday is the last
// completed UTC day; the 30-day figures include today.
func (h *metricsHandler) render(ctx context.Context) (string, error) {
	now := h.now()
	day, err := h.counts.CountsOnDay(ctx, utcDay(now.UTC().AddDate(0, 0, -1)))
	if err != nil {
		return "", err
	}
	active, err := h.counts.ActiveSince(ctx, activeCutoff(now))
	if err != nil {
		return "", err
	}
	seen := bySeries(day, func(c versionCount) int64 { return c.Instances })
	fresh := bySeries(day, func(c versionCount) int64 { return c.New })
	act := bySeries(active, func(c versionCount) int64 { return c.Instances })

	var b strings.Builder
	family(&b, "bongo_update_instances_seen_yesterday", "Instances seen on the last completed UTC day, by version.", seen)
	family(&b, "bongo_update_instances_new_yesterday", "Instances first seen on the last completed UTC day and not in the 30 days before it, by version.", fresh)
	family(&b, "bongo_update_instances_active_30d", "Instances last seen on or after the day 30 days before today, by latest version.", act)
	family(&b, "bongo_update_instances_seen_yesterday_all", "Sum over versions of instances seen on the last completed UTC day; an instance seen under two versions counts twice.", total(seen))
	family(&b, "bongo_update_instances_new_yesterday_all", "Sum over versions of instances first seen on the last completed UTC day; an instance seen under two versions counts twice.", total(fresh))
	family(&b, "bongo_update_instances_active_30d_all", "Distinct instances last seen on or after the day 30 days before today.", total(act))
	return b.String(), nil
}

type series struct {
	version string // empty for a total, which has no labels
	value   int64
}

func bySeries(in []versionCount, f func(versionCount) int64) []series {
	out := make([]series, 0, len(in))
	for _, c := range in {
		out = append(out, series{version: c.Version, value: f(c)})
	}
	return out
}

func total(in []series) []series {
	var sum int64
	for _, s := range in {
		sum += s.value
	}
	return []series{{value: sum}}
}

// labelEscaper handles all three characters in one pass, so a backslash the
// replacer adds is never escaped again. Versions are strict semantic versions
// and need none of it; the escaping is a second line of defence.
var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// family writes one gauge. HELP text is a fixed constant and needs no
// escaping.
func family(b *strings.Builder, name, help string, ss []series) {
	b.WriteString("# HELP " + name + " " + help + "\n")
	b.WriteString("# TYPE " + name + " gauge\n")
	for _, s := range ss {
		b.WriteString(name)
		if s.version != "" {
			b.WriteString(`{version="` + labelEscaper.Replace(s.version) + `"}`)
		}
		b.WriteString(" " + strconv.FormatInt(s.value, 10) + "\n")
	}
}
