package handlers

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func runRouter(e *runEnv, userID string) http.Handler {
	r := chi.NewRouter()
	r.Post("/settings/rules/{id}/run", func(w http.ResponseWriter, req *http.Request) {
		ctx := middleware.WithUserContext(req.Context(), userID, userID+"@example.com")
		e.h.RunRule(w, req.WithContext(ctx))
	})
	return r
}

func postRun(t *testing.T, e *runEnv, ruleID string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/settings/rules/"+ruleID+"/run", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	runRouter(e, "u1").ServeHTTP(rec, req)
	return rec
}

func (e *runEnv) saveRule(t *testing.T, rule *bongov1.FilterRule) {
	t.Helper()
	if err := e.h.rules.Save("u1", rule); err != nil {
		t.Fatal(err)
	}
}

// shownCount reads the count a one-%d message of key shows in body.
func shownCount(t *testing.T, body, key string) int {
	t.Helper()
	format := i18n.T("en", key)
	i := strings.Index(format, "%d")
	if i < 0 {
		t.Fatalf("%s has no count", key)
	}
	re := regexp.MustCompile(regexp.QuoteMeta(format[:i]) + `(\d+)` + regexp.QuoteMeta(format[i+2:]))
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("body lacks %q: %s", format, body)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func queueKeys(t *testing.T, e *runEnv) int {
	t.Helper()
	it, err := e.env.ps.PrefixScan([]byte("/queue/"))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	n := 0
	for it.Next() {
		n++
	}
	return n
}

func TestRunRulePreviewHandler(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "alpha one")
	e.add(t, "alpha two")
	e.add(t, "other")
	rule := subjectRule("any", "alpha")
	rules.SetActions(rule, []*bongov1.FilterAction{{Type: "flag"}, {Type: "mark_read"}})
	e.saveRule(t, rule)
	before := snapshotUser(t, e)

	rec := postRun(t, e, "r", url.Values{"folder": {"INBOX"}, "preview": {"1"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if want := fmt.Sprintf(i18n.T("en", "rules.runMatched"), 2, 3); !strings.Contains(body, want) {
		t.Errorf("missing %q in %s", want, body)
	}
	// The stored meta subject is "stored": matching read the raw bytes.
	if !strings.Contains(body, "stored") || !strings.Contains(body, "stored@example.com") {
		t.Errorf("samples missing: %s", body)
	}
	if !strings.Contains(body, `id="run-results-r"`) || !strings.Contains(body, "data-form-status") {
		t.Error("result container missing")
	}
	if !strings.Contains(body, "Run on 2 messages") {
		t.Errorf("run button missing: %s", body)
	}

	assertSameKeys(t, before, snapshotUser(t, e))
}

// assertSameKeys fails unless after holds exactly the keys of before, each
// with the same bytes.
func assertSameKeys(t *testing.T, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("key count %d -> %d", len(before), len(after))
	}
	for k, v := range before {
		got, ok := after[k]
		if !ok || !bytes.Equal(v, got) {
			t.Errorf("key %s changed by a preview", k)
		}
	}
}

func TestRunRuleDMARCFixture(t *testing.T) {
	e := newRunEnv(t)
	for i := range 63 {
		if i < 16 {
			e.add(t, fmt.Sprintf("Report Domain: example%d.org", i))
		} else {
			e.add(t, fmt.Sprintf("hello %d", i))
		}
	}
	rule := &bongov1.FilterRule{Id: "dm", Name: "DMARC", Enabled: true, Match: "all",
		Conditions: []*bongov1.Condition{{Field: "subject", Operator: "contains", Value: "Report Domain:"}}}
	rules.SetActions(rule, []*bongov1.FilterAction{{Type: "move", Target: "DMARC"}})
	e.saveRule(t, rule)

	prev := postRun(t, e, "dm", url.Values{"folder": {"INBOX"}, "preview": {"1"}})
	if prev.Code != http.StatusOK {
		t.Fatalf("preview status %d: %s", prev.Code, prev.Body)
	}
	if want := fmt.Sprintf(i18n.T("en", "rules.runMatched"), 16, 63); !strings.Contains(prev.Body.String(), want) {
		t.Errorf("preview lacks %q: %s", want, prev.Body)
	}
	wouldMove := shownCount(t, prev.Body.String(), "rules.runConfirm")
	if wouldMove != 16 {
		t.Fatalf("preview would change %d, want 16", wouldMove)
	}
	if e.mailboxExists(t, "DMARC") {
		t.Fatal("preview created the target folder")
	}

	run := postRun(t, e, "dm", url.Values{"folder": {"INBOX"}})
	if run.Code != http.StatusOK {
		t.Fatalf("run status %d: %s", run.Code, run.Body)
	}
	if moved := shownCount(t, run.Body.String(), "rules.runDone"); moved != wouldMove {
		t.Errorf("run changed %d, preview said %d", moved, wouldMove)
	}
	if n := len(e.guids(t, "INBOX")); n != 47 {
		t.Errorf("INBOX holds %d, want 47", n)
	}
	if n := len(e.guids(t, "DMARC")); n != 16 {
		t.Errorf("DMARC holds %d, want 16", n)
	}
	if n := queueKeys(t, e); n != 0 {
		t.Errorf("%d queue keys after a run", n)
	}
}

func TestRunRuleHandlerRunsDisabledRule(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "alpha")
	e.add(t, "beta")
	rule := subjectRule("any", "alpha")
	rule.Enabled = false
	rules.SetActions(rule, []*bongov1.FilterAction{{Type: "move", Target: "Archive"}})
	e.saveRule(t, rule)

	rec := postRun(t, e, "r", url.Values{"folder": {"INBOX"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if n := len(e.guids(t, "Archive")); n != 1 {
		t.Errorf("Archive holds %d, want 1", n)
	}
	got, err := e.h.rules.Get("u1", "r")
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled {
		t.Error("a run enabled the rule")
	}
}

func TestRunRuleHandlerForwardNeverQueues(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "alpha")
	rule := subjectRule("any", "alpha")
	rules.SetActions(rule, []*bongov1.FilterAction{{Type: "forward", Target: "x@example.org"}, {Type: "flag"}})
	e.saveRule(t, rule)
	rec := postRun(t, e, "r", url.Values{"folder": {"INBOX"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), i18n.T("en", "rules.runNoForward")) {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if n := queueKeys(t, e); n != 0 {
		t.Errorf("%d queue keys after a run with a forward action", n)
	}
}

func TestRunRuleHandlerStatuses(t *testing.T) {
	t.Run("missing rule", func(t *testing.T) {
		e := newRunEnv(t)
		if rec := postRun(t, e, "nope", url.Values{"preview": {"1"}}); rec.Code != http.StatusNotFound {
			t.Errorf("status %d", rec.Code)
		}
	})

	t.Run("unavailable folders answer identically", func(t *testing.T) {
		e := newRunEnv(t)
		e.add(t, "alpha")
		e.saveRule(t, subjectRule("any", "alpha"))
		var first string
		for i, folder := range []string{"Nope", "/shared/x", "Starred", "\x00"} {
			rec := postRun(t, e, "r", url.Values{"folder": {folder}, "preview": {"1"}})
			if rec.Code != http.StatusNotFound {
				t.Errorf("%q: status %d", folder, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "Nope") {
				t.Error("the folder name is echoed")
			}
			if i == 0 {
				first = rec.Body.String()
			} else if rec.Body.String() != first {
				t.Errorf("%q: body differs: %q vs %q", folder, rec.Body, first)
			}
		}
	})

	t.Run("empty folder means INBOX", func(t *testing.T) {
		e := newRunEnv(t)
		e.add(t, "alpha")
		e.saveRule(t, subjectRule("any", "alpha"))
		rec := postRun(t, e, "r", url.Values{"preview": {"1"}})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fmt.Sprintf(i18n.T("en", "rules.runMatched"), 1, 1)) {
			t.Errorf("status %d: %s", rec.Code, rec.Body)
		}
	})

	t.Run("copy into the run folder", func(t *testing.T) {
		e := newRunEnv(t)
		rule := subjectRule("any", "alpha")
		rules.SetActions(rule, []*bongov1.FilterAction{{Type: "copy", Target: "INBOX"}})
		e.saveRule(t, rule)
		for _, preview := range []string{"1", ""} {
			rec := postRun(t, e, "r", url.Values{"folder": {"INBOX"}, "preview": {preview}})
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("preview=%q: status %d", preview, rec.Code)
			}
		}
	})

	t.Run("busy", func(t *testing.T) {
		e := newRunEnv(t)
		e.saveRule(t, subjectRule("any", "alpha"))
		release, _, err := e.h.ruleRun.acquire("u1")
		if err != nil {
			t.Fatal(err)
		}
		rec := postRun(t, e, "r", url.Values{"preview": {"1"}})
		release()
		if rec.Code != http.StatusConflict {
			t.Errorf("status %d", rec.Code)
		}
		if rec := postRun(t, e, "r", url.Values{"preview": {"1"}}); rec.Code != http.StatusOK {
			t.Errorf("slot not released: status %d", rec.Code)
		}
	})

	t.Run("hourly budget", func(t *testing.T) {
		e := newRunEnv(t)
		e.add(t, "alpha")
		e.saveRule(t, subjectRule("any", "alpha"))
		for i := range ruleRunsPerHour {
			if rec := postRun(t, e, "r", url.Values{"preview": {"1"}}); rec.Code != http.StatusOK {
				t.Fatalf("call %d: status %d", i, rec.Code)
			}
		}
		rec := postRun(t, e, "r", url.Values{"preview": {"1"}})
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status %d", rec.Code)
		}
		secs, err := strconv.Atoi(rec.Header().Get("Retry-After"))
		if err != nil || secs < 1 || secs > int(time.Hour/time.Second) {
			t.Errorf("Retry-After %q", rec.Header().Get("Retry-After"))
		}
	})

	t.Run("preview with a move writes nothing", func(t *testing.T) {
		e := newRunEnv(t)
		e.add(t, "alpha")
		rule := subjectRule("any", "alpha")
		rules.SetActions(rule, []*bongov1.FilterAction{{Type: "move", Target: "Elsewhere"}})
		e.saveRule(t, rule)
		before := snapshotUser(t, e)
		if rec := postRun(t, e, "r", url.Values{"folder": {"INBOX"}, "preview": {"1"}}); rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		assertSameKeys(t, before, snapshotUser(t, e))
		if e.mailboxExists(t, "Elsewhere") {
			t.Error("preview created a folder")
		}
	})

	t.Run("another user's rule is not found", func(t *testing.T) {
		e := newRunEnv(t)
		e.saveRule(t, subjectRule("any", "alpha"))
		req := httptest.NewRequest(http.MethodPost, "/settings/rules/r/run", strings.NewReader("preview=1"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		runRouter(e, "u2").ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("status %d", rec.Code)
		}
		// The same answer as a rule that does not exist, so the route is no
		// oracle for another user's rule ids.
		missing := postRun(t, e, "nope", url.Values{"preview": {"1"}})
		if missing.Code != http.StatusNotFound || rec.Body.String() != missing.Body.String() {
			t.Errorf("another user's rule answers %d %q, a missing rule %d %q", rec.Code, rec.Body, missing.Code, missing.Body)
		}
	})
}

func TestRunRuleCountsSkipped(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "hit")
	e.add(t, "hit")
	rule := subjectRule("any", "hit")
	// First run flags both; the second finds them already flagged.
	apply, _, err := e.h.newRuleRunApplier("u1", "INBOX", rule)
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.h.runRule(t.Context(), "u1", rule, ruleRunOptions{Folder: "INBOX", Apply: apply})
	if err != nil || first.Changed != 2 || first.Skipped != 0 {
		t.Fatalf("first: %+v %v", first, err)
	}
	apply, _, _ = e.h.newRuleRunApplier("u1", "INBOX", rule)
	second, err := e.h.runRule(t.Context(), "u1", rule, ruleRunOptions{Folder: "INBOX", Apply: apply})
	if err != nil || second.Changed != 0 || second.Skipped != 2 || second.Failed != 0 {
		t.Fatalf("second: %+v %v", second, err)
	}
}
