package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

type runEnv struct {
	env   *mailTagsTestEnv
	blobs *store.BlobStore
	h     *RulesHandler
	n     int
}

func newRunEnv(t *testing.T) *runEnv {
	t.Helper()
	env := newMailTagsTestEnv(t)
	blobs, err := store.NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := NewRulesHandler(rules.NewRuleStore(env.ps, env.applier), env.mailboxes, env.ps, blobs)
	if err := env.mailboxes.CreateMailbox("u1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	return &runEnv{env: env, blobs: blobs, h: h}
}

func (e *runEnv) putMeta(t *testing.T, guid string, meta *bongov1.MailMeta) {
	t.Helper()
	meta.Guid = guid
	b, _ := proto.Marshal(meta)
	if err := e.env.applier.ApplyCommand(&bongov1.RaftCommand{
		Op: bongov1.Op_OP_PUT, Key: []byte("/user/u1/mail/" + guid), Value: b,
	}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// add stores a message with the given subject and raw bytes in INBOX.
func (e *runEnv) add(t *testing.T, subject string) {
	t.Helper()
	raw := "From: a@example.com\r\nSubject: " + subject + "\r\n\r\nbody\r\n"
	hash, err := e.blobs.Put([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	e.n++
	meta := &bongov1.MailMeta{From: "stored@example.com", Subject: "stored", ReceivedAt: 1700000000,
		RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(raw))}}
	e.putMeta(t, fmt.Sprintf("g%d", e.n), meta)
	if _, err := e.env.mailboxes.DeliverMessage("u1", "INBOX", meta, 0); err != nil {
		t.Fatal(err)
	}
}

func subjectRule(match string, values ...string) *bongov1.FilterRule {
	r := &bongov1.FilterRule{Id: "r", Enabled: true, Match: match}
	for _, v := range values {
		r.Conditions = append(r.Conditions, &bongov1.Condition{Field: "subject", Operator: "contains", Value: v})
	}
	rules.SetActions(r, []*bongov1.FilterAction{{Type: "flag"}})
	return r
}

func preview(t *testing.T, e *runEnv, rule *bongov1.FilterRule, o ruleRunOptions) ruleRunResult {
	t.Helper()
	o.Folder = "INBOX"
	o.Preview = true
	res, err := e.h.runRule(context.Background(), "u1", rule, o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRunRuleMatchAnyAll(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "alpha beta")
	e.add(t, "alpha only")
	tests := []struct {
		name string
		rule *bongov1.FilterRule
		want int
	}{
		{"any", subjectRule("any", "alpha", "beta"), 2},
		{"all", subjectRule("all", "alpha", "beta"), 1},
		{"default is all", subjectRule("", "alpha", "beta"), 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := preview(t, e, tc.rule, ruleRunOptions{})
			if res.Matched != tc.want || res.Checked != 2 {
				t.Errorf("matched=%d checked=%d, want %d and 2", res.Matched, res.Checked, tc.want)
			}
		})
	}
}

func TestRunRuleDisabledAndStopProcessing(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "alpha")
	rule := subjectRule("any", "alpha")
	rule.Enabled = false
	rule.StopProcessing = true
	res := preview(t, e, rule, ruleRunOptions{})
	if res.Matched != 1 {
		t.Errorf("disabled rule matched %d, want 1", res.Matched)
	}
	if rule.Enabled || !rule.StopProcessing {
		t.Error("run changed the rule")
	}
	// A rule with no actions still matches.
	bare := &bongov1.FilterRule{Id: "r", Conditions: rule.Conditions}
	if got := preview(t, e, bare, ruleRunOptions{}); got.Matched != 1 {
		t.Errorf("rule without actions matched %d, want 1", got.Matched)
	}
}

func TestRunRuleFailedCounts(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "alpha")
	// Missing blob.
	meta := &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: strings.Repeat("0", 64), Size: 3}}
	e.putMeta(t, "gmissingblob", meta)
	if _, err := e.env.mailboxes.DeliverMessage("u1", "INBOX", meta, 0); err != nil {
		t.Fatal(err)
	}
	// Missing meta: a mailbox entry with no /mail/ key.
	if _, err := e.env.mailboxes.DeliverMessage("u1", "INBOX", &bongov1.MailMeta{Guid: "gnometa"}, 0); err != nil {
		t.Fatal(err)
	}
	res := preview(t, e, subjectRule("any", "alpha"), ruleRunOptions{})
	if res.Checked != 3 || res.Failed != 2 || res.Matched != 1 {
		t.Errorf("checked=%d failed=%d matched=%d, want 3, 2, 1", res.Checked, res.Failed, res.Matched)
	}
}

func TestRunRuleSplitMessage(t *testing.T) {
	e := newRunEnv(t)
	payload := strings.Repeat("JVBERi0xLjQK", 200)
	raw := "From: a@example.com\r\nSubject: s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nhi\r\n" +
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=a.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + payload + "\r\n--b--\r\n"
	split, err := store.StoreSplit(e.blobs, []byte(raw), 100)
	if err != nil || split == nil {
		t.Fatalf("StoreSplit = %v, %v", split, err)
	}
	meta := &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: split.SkeletonHash},
		Attachments: split.Attachments, Layout: split.Layout}
	e.putMeta(t, "gsplit", meta)
	if _, err := e.env.mailboxes.DeliverMessage("u1", "INBOX", meta, 0); err != nil {
		t.Fatal(err)
	}
	rule := &bongov1.FilterRule{Id: "r", Enabled: true, Conditions: []*bongov1.Condition{
		{Field: "mime_type", Operator: "equals", Value: "application/pdf"},
		{Field: "has_attachment", Operator: "equals", Value: "true"},
	}}
	res := preview(t, e, rule, ruleRunOptions{})
	if res.Matched != 1 || res.Failed != 0 {
		t.Errorf("matched=%d failed=%d, want 1 and 0", res.Matched, res.Failed)
	}
}

func TestRunRuleNewestFirst(t *testing.T) {
	e := newRunEnv(t)
	for _, s := range []string{"m1", "m2", "m3", "m4", "m5"} {
		e.add(t, s)
	}
	res := preview(t, e, subjectRule("any", "m"), ruleRunOptions{Limits: ruleRunLimits{MaxChecked: 3}})
	if res.Checked != 3 || !res.Capped || res.FolderTotal != 5 {
		t.Errorf("checked=%d capped=%v total=%d", res.Checked, res.Capped, res.FolderTotal)
	}
	// Only the three newest (m3..m5) are looked at.
	res = preview(t, e, subjectRule("any", "m1"), ruleRunOptions{Limits: ruleRunLimits{MaxChecked: 3}})
	if res.Matched != 0 {
		t.Error("oldest message was checked")
	}
	res = preview(t, e, subjectRule("any", "m5"), ruleRunOptions{Limits: ruleRunLimits{MaxChecked: 3}})
	if res.Matched != 1 {
		t.Error("newest message was not checked")
	}
}

func TestRunRuleChangeCap(t *testing.T) {
	e := newRunEnv(t)
	for range 5 {
		e.add(t, "hit")
	}
	var calls atomic.Int32
	apply := func(_ context.Context, _ *bongov1.MailboxMessage, _ *bongov1.MailMeta, _ bool) (bool, error) {
		calls.Add(1)
		return true, nil
	}
	rule := subjectRule("any", "hit")
	limits := ruleRunLimits{MaxChanged: 2}
	prev := preview(t, e, rule, ruleRunOptions{Limits: limits, Apply: apply})
	run, err := e.h.runRule(context.Background(), "u1", rule, ruleRunOptions{Folder: "INBOX", Limits: limits, Apply: apply})
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]ruleRunResult{"preview": prev, "run": run} {
		if r.Changed != 2 || r.Remaining != 3 || r.Matched != 5 {
			t.Errorf("%s: changed=%d remaining=%d matched=%d", name, r.Changed, r.Remaining, r.Matched)
		}
	}
	if calls.Load() != 4 {
		t.Errorf("apply calls = %d, want 4", calls.Load())
	}
	if len(run.Samples) != 5 {
		t.Errorf("samples = %d", len(run.Samples))
	}
}

func TestRunLimitsPinned(t *testing.T) {
	if rules.MaxRunMessages != 5000 || rules.MaxRunChanges != 1000 {
		t.Errorf("limits = %d, %d", rules.MaxRunMessages, rules.MaxRunChanges)
	}
	if ruleRunWindow != 5*time.Minute {
		t.Errorf("window = %v", ruleRunWindow)
	}
	ctx, cancel := ruleRunContext(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok || time.Until(dl) >= ruleRunWindow {
		t.Error("run context must end before the write deadline")
	}
}

func snapshotUser(t *testing.T, e *runEnv) map[string][]byte {
	t.Helper()
	it, err := e.env.ps.PrefixScan([]byte("/user/u1/"))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	out := map[string][]byte{}
	for it.Next() {
		v, err := it.Value()
		if err != nil {
			t.Fatal(err)
		}
		out[string(it.Key())] = bytes.Clone(v)
	}
	return out
}

func TestRunRulePreviewWritesNothing(t *testing.T) {
	e := newRunEnv(t)
	for range 3 {
		e.add(t, "hit")
	}
	before := snapshotUser(t, e)
	var wet atomic.Int32
	apply := func(_ context.Context, _ *bongov1.MailboxMessage, _ *bongov1.MailMeta, dry bool) (bool, error) {
		if !dry {
			wet.Add(1)
		}
		return true, nil
	}
	res := preview(t, e, subjectRule("any", "hit"), ruleRunOptions{Apply: apply})
	if res.Changed != 3 {
		t.Errorf("changed = %d", res.Changed)
	}
	after := snapshotUser(t, e)
	if len(before) != len(after) {
		t.Fatalf("key count %d -> %d", len(before), len(after))
	}
	for k, v := range before {
		if !bytes.Equal(v, after[k]) {
			t.Errorf("key %s changed", k)
		}
	}
	if wet.Load() != 0 {
		t.Error("preview called apply with dryRun=false")
	}
}

func TestRunRuleNilApplyAndApplyError(t *testing.T) {
	e := newRunEnv(t)
	for range 3 {
		e.add(t, "hit")
	}
	rule := subjectRule("any", "hit")
	if _, err := e.h.runRule(context.Background(), "u1", rule, ruleRunOptions{Folder: "INBOX"}); err == nil {
		t.Error("run with nil Apply succeeded")
	}
	n := 0
	apply := func(context.Context, *bongov1.MailboxMessage, *bongov1.MailMeta, bool) (bool, error) {
		n++
		if n == 1 {
			return false, errors.New("boom")
		}
		return true, nil
	}
	res, err := e.h.runRule(context.Background(), "u1", rule, ruleRunOptions{Folder: "INBOX", Apply: apply})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 1 || res.Changed != 2 || res.Checked != 3 {
		t.Errorf("failed=%d changed=%d checked=%d", res.Failed, res.Changed, res.Checked)
	}
}

func TestRunRuleContextCancelled(t *testing.T) {
	e := newRunEnv(t)
	for range 5 {
		e.add(t, "hit")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := 0
	apply := func(context.Context, *bongov1.MailboxMessage, *bongov1.MailMeta, bool) (bool, error) {
		n++
		if n == 2 {
			cancel()
		}
		return true, nil
	}
	res, err := e.h.runRule(ctx, "u1", subjectRule("any", "hit"), ruleRunOptions{Folder: "INBOX", Apply: apply})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stopped || res.Checked != 2 || res.Changed != 2 || res.Matched != 2 {
		t.Errorf("%+v", res)
	}
}

func TestRunRuleFolderRefusals(t *testing.T) {
	e := newRunEnv(t)
	for _, folder := range []string{"", "Nope", "All Mail", "Other Users/x@example.com/INBOX", "Shared/x", "other users"} {
		t.Run(folder, func(t *testing.T) {
			_, err := e.h.runRule(context.Background(), "u1", subjectRule("any", "x"), ruleRunOptions{Folder: folder, Preview: true})
			if !errors.Is(err, errRuleRunFolder) {
				t.Errorf("err = %v, want errRuleRunFolder", err)
			}
		})
	}
}

func TestRuleRunGuard(t *testing.T) {
	t.Run("busy costs no budget", func(t *testing.T) {
		g := newRuleRunGuard()
		rel, _, err := g.acquire("u")
		if err != nil {
			t.Fatal(err)
		}
		for range 20 {
			if _, _, err := g.acquire("u"); !errors.Is(err, errRuleRunBusy) {
				t.Fatalf("err = %v", err)
			}
		}
		rel()
		rel() // idempotent
		for i := range 9 {
			r, _, err := g.acquire("u")
			if err != nil {
				t.Fatalf("acquire %d after busy refusals: %v", i, err)
			}
			r()
		}
	})
	t.Run("limit and window", func(t *testing.T) {
		g := newRuleRunGuard()
		now := time.Unix(1_700_000_000, 0)
		g.limiter.SetClock(func() time.Time { return now })
		for i := range 10 {
			r, _, err := g.acquire("u")
			if err != nil {
				t.Fatalf("acquire %d: %v", i, err)
			}
			r()
		}
		_, retry, err := g.acquire("u")
		if !errors.Is(err, errRuleRunLimited) || retry <= 0 {
			t.Fatalf("err = %v retry = %v", err, retry)
		}
		// The refusal released the slot.
		g.mu.Lock()
		_, held := g.running["u"]
		g.mu.Unlock()
		if held {
			t.Error("limited acquire left the slot held")
		}
		now = now.Add(time.Hour + time.Second)
		r, _, err := g.acquire("u")
		if err != nil {
			t.Fatalf("after window: %v", err)
		}
		r()
	})
	t.Run("per user", func(t *testing.T) {
		g := newRuleRunGuard()
		r1, _, err := g.acquire("a")
		if err != nil {
			t.Fatal(err)
		}
		defer r1()
		r2, _, err := g.acquire("b")
		if err != nil {
			t.Fatalf("other user blocked: %v", err)
		}
		r2()
	})
	t.Run("concurrent", func(t *testing.T) {
		g := newRuleRunGuard()
		var wins, lost atomic.Int32
		// attempted is the barrier: every contender has tried to acquire before
		// the winner may release, so no attempt can come after the slot is
		// free again and every attempt counted is made while the slot is held.
		var wg, attempted sync.WaitGroup
		start := make(chan struct{})
		hold := make(chan struct{})
		for range 20 {
			wg.Add(1)
			attempted.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rel, _, err := g.acquire("u")
				if err != nil {
					lost.Add(1)
					attempted.Done()
					return
				}
				wins.Add(1)
				attempted.Done()
				<-hold
				rel()
			}()
		}
		close(start)
		attempted.Wait()
		close(hold)
		wg.Wait()
		if wins.Load() != 1 || lost.Load() != 19 {
			t.Errorf("winners = %d, losers = %d, want 1 and 19", wins.Load(), lost.Load())
		}
	})
}

func TestEngineMatchesIgnoresEnabled(t *testing.T) {
	r := subjectRule("any", "x")
	r.Enabled = false
	msg := rules.ParseMessage([]byte("Subject: x\r\n\r\nb\r\n"))
	eng := rules.NewEngine()
	if !eng.Matches(r, msg) {
		t.Error("Matches skipped a disabled rule")
	}
	if eng.Evaluate([]*bongov1.FilterRule{r}, msg) != nil {
		t.Error("Evaluate must still skip a disabled rule")
	}
}

// TestRunRuleReportsCap pins the cap a run reports for the capped notice: the
// package maximum unless a lower limit is given.
func TestRunRuleReportsCap(t *testing.T) {
	tests := []struct {
		name       string
		limits     ruleRunLimits
		wantCap    int
		wantCapped bool
	}{
		{"default", ruleRunLimits{}, rules.MaxRunMessages, false},
		{"lower limit", ruleRunLimits{MaxChecked: 3}, 3, true},
	}
	e := newRunEnv(t)
	for _, s := range []string{"m1", "m2", "m3", "m4"} {
		e.add(t, s)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := preview(t, e, subjectRule("any", "m"), ruleRunOptions{Limits: tc.limits})
			if res.Cap != tc.wantCap || res.Capped != tc.wantCapped {
				t.Errorf("cap=%d capped=%v, want %d and %v", res.Cap, res.Capped, tc.wantCap, tc.wantCapped)
			}
		})
	}
}
