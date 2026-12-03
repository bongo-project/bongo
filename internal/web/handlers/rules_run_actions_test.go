package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func newActionEnv(t *testing.T) *runEnv {
	t.Helper()
	e := newRunEnv(t)
	e.h.SetMessageTagger(e.env.handler)
	return e
}

func actRule(actions ...*bongov1.FilterAction) *bongov1.FilterRule {
	r := subjectRule("any", "hit")
	rules.SetActions(r, actions)
	return r
}

func mv(target string) *bongov1.FilterAction {
	return &bongov1.FilterAction{Type: "move", Target: target}
}
func cp(target string) *bongov1.FilterAction {
	return &bongov1.FilterAction{Type: "copy", Target: target}
}
func act(typ string) *bongov1.FilterAction { return &bongov1.FilterAction{Type: typ} }
func tg(tags ...string) *bongov1.FilterAction {
	return &bongov1.FilterAction{Type: "tag", Tags: tags}
}

// runActions builds the applier for rule over folder and runs it.
func runActions(t *testing.T, e *runEnv, rule *bongov1.FilterRule, folder string, dry bool) (ruleRunResult, ruleRunPlan) {
	t.Helper()
	res, plan, err := tryRunActions(e, rule, folder, dry)
	if err != nil {
		t.Fatal(err)
	}
	return res, plan
}

func tryRunActions(e *runEnv, rule *bongov1.FilterRule, folder string, dry bool) (ruleRunResult, ruleRunPlan, error) {
	apply, plan, err := e.h.newRuleRunApplier("u1", folder, rule)
	if err != nil {
		return ruleRunResult{}, plan, err
	}
	res, err := e.h.runRule(context.Background(), "u1", rule, ruleRunOptions{Folder: folder, Preview: dry, Apply: apply})
	return res, plan, err
}

func (e *runEnv) guids(t *testing.T, folder string) []string {
	t.Helper()
	list, err := e.env.mailboxes.ListMessages("u1", folder)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range list {
		out = append(out, m.MailGuid)
	}
	slices.Sort(out)
	return out
}

func (e *runEnv) hasKey(key string) bool {
	_, err := e.env.ps.Get([]byte(key))
	return err == nil
}

func (e *runEnv) mailboxExists(t *testing.T, name string) bool {
	t.Helper()
	_, err := e.env.mailboxes.GetMailbox("u1", name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

func (e *runEnv) meta(t *testing.T, guid string) *bongov1.MailMeta {
	t.Helper()
	data, err := e.env.ps.Get([]byte("/user/u1/mail/" + guid))
	if err != nil {
		t.Fatal(err)
	}
	var m bongov1.MailMeta
	if err := proto.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestRuleRunMove(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit one")
	e.add(t, "miss")
	res, _ := runActions(t, e, actRule(mv("DMARC")), "INBOX", false)
	if res.Changed != 1 || res.Failed != 0 {
		t.Fatalf("changed=%d failed=%d, want 1 and 0", res.Changed, res.Failed)
	}
	if !e.hasKey("/user/u1/mailbox/DMARC/msg/0000000001") {
		t.Error("moved message key missing in target")
	}
	if got := e.guids(t, "DMARC"); !reflect.DeepEqual(got, []string{"g1"}) {
		t.Errorf("DMARC holds %v, want [g1]", got)
	}
	if got := e.guids(t, "INBOX"); !reflect.DeepEqual(got, []string{"g2"}) {
		t.Errorf("INBOX holds %v, want [g2]", got)
	}
	again, _ := runActions(t, e, actRule(mv("DMARC")), "INBOX", false)
	if again.Matched != 0 || again.Changed != 0 {
		t.Errorf("rerun matched=%d changed=%d, want 0", again.Matched, again.Changed)
	}
}

func TestRuleRunMoveToRunFolderIsNoop(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit")
	for _, target := range []string{"INBOX", "inbox"} {
		res, _ := runActions(t, e, actRule(mv(target)), "INBOX", false)
		if res.Matched != 1 || res.Changed != 0 || res.Failed != 0 {
			t.Errorf("%s: matched=%d changed=%d failed=%d", target, res.Matched, res.Changed, res.Failed)
		}
	}
	if got := e.guids(t, "INBOX"); !reflect.DeepEqual(got, []string{"g1"}) {
		t.Errorf("INBOX holds %v", got)
	}
}

func TestRuleRunCopy(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit one")
	e.add(t, "hit two")
	rule := actRule(cp("Archive2"))
	first, _ := runActions(t, e, rule, "INBOX", false)
	if first.Changed != 2 {
		t.Fatalf("first run changed=%d, want 2", first.Changed)
	}
	second, _ := runActions(t, e, rule, "INBOX", false)
	if second.Matched != 2 || second.Changed != 0 || second.Failed != 0 {
		t.Errorf("second run matched=%d changed=%d failed=%d, want 2, 0, 0", second.Matched, second.Changed, second.Failed)
	}
	if got := e.guids(t, "Archive2"); !reflect.DeepEqual(got, []string{"g1", "g2"}) {
		t.Errorf("target holds %v, want each guid once", got)
	}
	if got := e.guids(t, "INBOX"); len(got) != 2 {
		t.Errorf("INBOX holds %v, a copy must keep the original", got)
	}
}

func TestRuleRunCopyRefusals(t *testing.T) {
	tests := []struct {
		name   string
		folder string
		action *bongov1.FilterAction
		want   error
		absent string
	}{
		{"copy to run folder", "INBOX", cp("INBOX"), errRuleRunCopySelf, ""},
		{"copy to INBOX any case", "INBOX", cp("inbox"), errRuleRunCopySelf, ""},
		{"copy to other run folder", "Work", cp("Work"), errRuleRunCopySelf, ""},
		{"virtual copy target", "INBOX", cp("unread"), errRuleRunTarget, "unread"},
		{"other users copy target", "INBOX", cp("Other Users/x"), errRuleRunTarget, "Other Users/x"},
		{"virtual move target", "INBOX", mv("unread"), errRuleRunTarget, "unread"},
		{"shared move target", "INBOX", mv("Shared/x"), errRuleRunTarget, "Shared/x"},
		{"slash move target", "INBOX", mv("/x"), errRuleRunTarget, "/x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newActionEnv(t)
			if tc.folder != "INBOX" {
				if err := e.env.mailboxes.CreateMailbox("u1", tc.folder); err != nil {
					t.Fatal(err)
				}
			}
			e.add(t, "hit")
			before := snapshotUser(t, e)
			_, _, err := tryRunActions(e, actRule(tc.action), tc.folder, false)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.absent != "" && e.mailboxExists(t, tc.absent) {
				t.Errorf("refused target %q was created", tc.absent)
			}
			if !reflect.DeepEqual(before, snapshotUser(t, e)) {
				t.Error("a refused rule wrote something")
			}
		})
	}
}

func TestRuleRunFlagAndMarkRead(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit")
	rule := actRule(act("flag"), act("mark_read"))
	res, _ := runActions(t, e, rule, "INBOX", false)
	if res.Changed != 1 {
		t.Fatalf("changed=%d, want 1", res.Changed)
	}
	msgs, err := e.env.mailboxes.ListMessages("u1", "INBOX")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("list: %v %v", msgs, err)
	}
	if msgs[0].Flags&store.FlagFlagged == 0 || msgs[0].Flags&store.FlagSeen == 0 {
		t.Errorf("flags = %d, want Flagged and Seen", msgs[0].Flags)
	}
	again, _ := runActions(t, e, rule, "INBOX", false)
	if again.Matched != 1 || again.Changed != 0 {
		t.Errorf("rerun matched=%d changed=%d, want 1 and 0", again.Matched, again.Changed)
	}
}

func TestRuleRunTag(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit")
	rule := actRule(tg("dmarc", "reports"))
	res, _ := runActions(t, e, rule, "INBOX", false)
	if res.Changed != 1 || res.Failed != 0 {
		t.Fatalf("changed=%d failed=%d", res.Changed, res.Failed)
	}
	want := []string{"dmarc", "reports"}
	if got := e.meta(t, "g1").Tags; !reflect.DeepEqual(got, want) {
		t.Errorf("MailMeta tags = %v, want %v", got, want)
	}
	msgs, _ := e.env.mailboxes.ListMessages("u1", "INBOX")
	if len(msgs) != 1 || !reflect.DeepEqual(msgs[0].Tags, want) {
		t.Errorf("MailboxMessage tags = %v, want %v", msgs[0].Tags, want)
	}
	again, _ := runActions(t, e, rule, "INBOX", false)
	if again.Changed != 0 {
		t.Errorf("rerun changed=%d, want 0", again.Changed)
	}
}

func TestRuleRunTagWithoutTaggerFails(t *testing.T) {
	e := newRunEnv(t)
	e.add(t, "hit")
	res, _ := runActions(t, e, actRule(tg("dmarc"), mv("DMARC")), "INBOX", false)
	if res.Failed != 1 || res.Changed != 0 {
		t.Errorf("failed=%d changed=%d, want 1 and 0", res.Failed, res.Changed)
	}
	if e.mailboxExists(t, "DMARC") || len(e.guids(t, "INBOX")) != 1 {
		t.Error("the terminal move ran after a failed tag")
	}
}

func TestRuleRunTagCaps(t *testing.T) {
	t.Run("per user", func(t *testing.T) {
		e := newActionEnv(t)
		e.add(t, "hit")
		for i := range store.MaxTagsPerUser {
			e.putMeta(t, fmt.Sprintf("seed%d", i), &bongov1.MailMeta{Tags: []string{fmt.Sprintf("t%d", i)}})
		}
		res, _ := runActions(t, e, actRule(tg("brandnew"), mv("DMARC")), "INBOX", false)
		if res.Failed != 1 || res.Changed != 0 {
			t.Fatalf("failed=%d changed=%d, want 1 and 0", res.Failed, res.Changed)
		}
		if e.mailboxExists(t, "DMARC") || len(e.guids(t, "INBOX")) != 1 {
			t.Error("the move ran after a refused tag")
		}
		if len(e.meta(t, "g1").Tags) != 0 {
			t.Error("tags were written past the per-user cap")
		}
		// A tag the user already has costs nothing against the cap.
		ok, _ := runActions(t, e, actRule(tg("t0")), "INBOX", false)
		if ok.Failed != 0 || ok.Changed != 1 {
			t.Errorf("existing tag: failed=%d changed=%d, want 0 and 1", ok.Failed, ok.Changed)
		}
	})
	t.Run("per message", func(t *testing.T) {
		e := newActionEnv(t)
		e.add(t, "hit")
		meta := e.meta(t, "g1")
		for i := range store.MaxTagsPerMessage {
			meta.Tags = append(meta.Tags, fmt.Sprintf("m%d", i))
		}
		e.putMeta(t, "g1", meta)
		rule := actRule(tg("onemore"), mv("DMARC"))
		for _, dry := range []bool{true, false} {
			res, _ := runActions(t, e, rule, "INBOX", dry)
			if res.Failed != 1 || res.Changed != 0 {
				t.Fatalf("dry=%v failed=%d changed=%d, want 1 and 0", dry, res.Failed, res.Changed)
			}
		}
		if e.mailboxExists(t, "DMARC") || len(e.guids(t, "INBOX")) != 1 {
			t.Error("the move ran after a refused tag")
		}
	})
}

func TestRuleRunDelete(t *testing.T) {
	t.Run("moves to Trash and creates it", func(t *testing.T) {
		e := newActionEnv(t)
		e.add(t, "hit")
		if e.mailboxExists(t, "Trash") {
			t.Fatal("Trash exists before the run")
		}
		res, _ := runActions(t, e, actRule(act("delete")), "INBOX", false)
		if res.Changed != 1 {
			t.Fatalf("changed=%d, want 1", res.Changed)
		}
		if !e.hasKey("/user/u1/mailbox/Trash/msg/0000000001") {
			t.Error("message not in Trash")
		}
		if len(e.guids(t, "INBOX")) != 0 {
			t.Error("message still in INBOX")
		}
	})
	t.Run("in Trash does nothing", func(t *testing.T) {
		e := newActionEnv(t)
		if err := e.env.mailboxes.CreateMailbox("u1", "Trash"); err != nil {
			t.Fatal(err)
		}
		e.add(t, "hit")
		if err := e.env.mailboxes.MoveMessage("u1", "INBOX", 1, "Trash"); err != nil {
			t.Fatal(err)
		}
		res, _ := runActions(t, e, actRule(act("delete")), "Trash", false)
		if res.Matched != 1 || res.Changed != 0 || res.Failed != 0 {
			t.Errorf("matched=%d changed=%d failed=%d", res.Matched, res.Changed, res.Failed)
		}
		msgs, _ := e.env.mailboxes.ListMessages("u1", "Trash")
		if len(msgs) != 1 || msgs[0].Flags&store.FlagDeleted != 0 {
			t.Errorf("Trash = %v, want the message kept and not flagged deleted", msgs)
		}
	})
}

// The guarantee is that the run applier has no forward branch: a forward
// action only sets plan.HasForward. The queue assertion below is structural,
// since this env wires no forward queuer and an attempted forward would have
// nowhere to go either.
func TestRuleRunForwardNeverRuns(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit")
	rule := actRule(&bongov1.FilterAction{Type: "forward", Target: "x@example.org"})
	res, plan := runActions(t, e, rule, "INBOX", false)
	if !plan.HasForward {
		t.Error("plan.HasForward = false")
	}
	if res.Matched != 1 || res.Changed != 0 {
		t.Errorf("matched=%d changed=%d, want 1 and 0", res.Matched, res.Changed)
	}
	it, err := e.env.ps.PrefixScan([]byte("/queue/"))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	if it.Next() {
		t.Errorf("outbound queue holds %q after a forward rule", it.Key())
	}
	// A forward next to a real action still does the real action only.
	mixed, plan := runActions(t, e, actRule(&bongov1.FilterAction{Type: "forward", Target: "x@example.org"}, act("flag")), "INBOX", false)
	if !plan.HasForward || mixed.Changed != 1 {
		t.Errorf("mixed: HasForward=%v changed=%d", plan.HasForward, mixed.Changed)
	}
}

func TestRuleRunTagThenMoveKeepsTag(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit")
	res, _ := runActions(t, e, actRule(tg("dmarc"), act("flag"), mv("DMARC")), "INBOX", false)
	if res.Changed != 1 || res.Failed != 0 {
		t.Fatalf("changed=%d failed=%d", res.Changed, res.Failed)
	}
	if got := e.meta(t, "g1").Tags; !reflect.DeepEqual(got, []string{"dmarc"}) {
		t.Errorf("MailMeta tags = %v", got)
	}
	msgs, _ := e.env.mailboxes.ListMessages("u1", "DMARC")
	if len(msgs) != 1 || !reflect.DeepEqual(msgs[0].Tags, []string{"dmarc"}) {
		t.Fatalf("DMARC messages = %v, want one tagged dmarc", msgs)
	}
	if msgs[0].Flags&store.FlagFlagged == 0 {
		t.Error("the flag did not travel with the move")
	}
}

func TestRuleRunTerminalOrder(t *testing.T) {
	// want lists every folder that must exist after the run and how many
	// messages it holds; any other folder must not exist.
	tests := []struct {
		name    string
		actions []*bongov1.FilterAction
		want    map[string]int
	}{
		{"delete then move: delete wins", []*bongov1.FilterAction{act("delete"), mv("Work")}, map[string]int{"INBOX": 0, "Trash": 1}},
		{"move then delete: move wins", []*bongov1.FilterAction{mv("Work"), act("delete")}, map[string]int{"INBOX": 0, "Work": 1}},
		{"copy into the move target is dropped", []*bongov1.FilterAction{cp("Work"), mv("Work")}, map[string]int{"INBOX": 0, "Work": 1}},
		{"duplicate copies once", []*bongov1.FilterAction{cp("Copies"), cp("Copies")}, map[string]int{"INBOX": 1, "Copies": 1}},
		{"copy then move", []*bongov1.FilterAction{cp("Copies"), mv("Work")}, map[string]int{"INBOX": 0, "Work": 1, "Copies": 1}},
		{"copy into Trash with delete is dropped", []*bongov1.FilterAction{cp("Trash"), act("delete")}, map[string]int{"INBOX": 0, "Trash": 1}},
		{"delete then copy into Trash is dropped", []*bongov1.FilterAction{act("delete"), cp("Trash"), cp("Copies")}, map[string]int{"INBOX": 0, "Trash": 1, "Copies": 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newActionEnv(t)
			e.add(t, "hit")
			res, _ := runActions(t, e, actRule(tc.actions...), "INBOX", false)
			if res.Failed != 0 || res.Changed != 1 {
				t.Fatalf("changed=%d failed=%d", res.Changed, res.Failed)
			}
			for _, name := range []string{"INBOX", "Work", "Trash", "Copies"} {
				n, wantExists := tc.want[name]
				if e.mailboxExists(t, name) != wantExists {
					t.Errorf("folder %s exists = %v, want %v", name, !wantExists, wantExists)
					continue
				}
				if wantExists && len(e.guids(t, name)) != n {
					t.Errorf("folder %s holds %d, want %d", name, len(e.guids(t, name)), n)
				}
			}
		})
	}
}

// A target spelled "inbox" in any case is INBOX: the run never creates a
// separate literal folder of that name.
func TestRuleRunInboxTargetIsCanonical(t *testing.T) {
	tests := []struct {
		name    string
		actions []*bongov1.FilterAction
		want    map[string]int
	}{
		{"move to inbox", []*bongov1.FilterAction{mv("inbox")}, map[string]int{"INBOX": 1, "Work": 0}},
		{"copy to Inbox", []*bongov1.FilterAction{cp("Inbox")}, map[string]int{"INBOX": 1, "Work": 1}},
		{"copy to inBox then move to INBOX copies once", []*bongov1.FilterAction{cp("inBox"), mv("INBOX")}, map[string]int{"INBOX": 1, "Work": 0}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newActionEnv(t)
			if err := e.env.mailboxes.CreateMailbox("u1", "Work"); err != nil {
				t.Fatal(err)
			}
			e.add(t, "hit")
			if err := e.env.mailboxes.MoveMessage("u1", "INBOX", 1, "Work"); err != nil {
				t.Fatal(err)
			}
			res, _ := runActions(t, e, actRule(tc.actions...), "Work", false)
			if res.Failed != 0 || res.Changed != 1 {
				t.Fatalf("changed=%d failed=%d", res.Changed, res.Failed)
			}
			for name, n := range tc.want {
				if got := len(e.guids(t, name)); got != n {
					t.Errorf("folder %s holds %d, want %d", name, got, n)
				}
			}
			for _, name := range []string{"inbox", "Inbox", "inBox"} {
				if e.mailboxExists(t, name) {
					t.Errorf("a literal %q folder was created", name)
				}
			}
		})
	}
}

func TestRuleRunFromJunk(t *testing.T) {
	e := newActionEnv(t)
	if err := e.env.mailboxes.CreateMailbox("u1", "Junk"); err != nil {
		t.Fatal(err)
	}
	e.add(t, "hit")
	if err := e.env.mailboxes.MoveMessage("u1", "INBOX", 1, "Junk"); err != nil {
		t.Fatal(err)
	}
	res, _ := runActions(t, e, actRule(mv("Work")), "Junk", false)
	if res.Changed != 1 {
		t.Fatalf("changed=%d, want 1", res.Changed)
	}
	if got := e.guids(t, "Work"); !reflect.DeepEqual(got, []string{"g1"}) {
		t.Errorf("Work holds %v, want [g1]", got)
	}
}

func TestRuleRunPreviewMatchesRun(t *testing.T) {
	rules := map[string]*bongov1.FilterRule{
		"move":         actRule(mv("DMARC")),
		"copy":         actRule(cp("Copies")),
		"flag":         actRule(act("flag")),
		"tag and move": actRule(tg("dmarc"), mv("DMARC")),
		"delete":       actRule(act("delete")),
	}
	for name, rule := range rules {
		t.Run(name, func(t *testing.T) {
			e := newActionEnv(t)
			for range 3 {
				e.add(t, "hit")
			}
			e.add(t, "miss")
			before := snapshotUser(t, e)
			dry, _ := runActions(t, e, rule, "INBOX", true)
			if !reflect.DeepEqual(before, snapshotUser(t, e)) {
				t.Fatal("preview wrote to the store")
			}
			wet, _ := runActions(t, e, rule, "INBOX", false)
			if dry.Changed != wet.Changed || dry.Matched != wet.Matched || dry.Failed != wet.Failed {
				t.Errorf("preview %+v differs from run %+v", dry, wet)
			}
			if wet.Changed != 3 {
				t.Errorf("changed=%d, want 3", wet.Changed)
			}
		})
	}
}

func TestRuleRunNoMatchCreatesNothing(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "miss")
	before := snapshotUser(t, e)
	res, _ := runActions(t, e, actRule(mv("DMARC"), cp("Copies")), "INBOX", false)
	if res.Matched != 0 {
		t.Fatalf("matched=%d", res.Matched)
	}
	if !reflect.DeepEqual(before, snapshotUser(t, e)) {
		t.Error("a run with no matches wrote something")
	}
}

func TestRuleRunStaleMessageFails(t *testing.T) {
	e := newActionEnv(t)
	e.add(t, "hit")
	apply, _, err := e.h.newRuleRunApplier("u1", "INBOX", actRule(act("flag"), mv("DMARC")))
	if err != nil {
		t.Fatal(err)
	}
	msg := &bongov1.MailboxMessage{Uid: 99, MailGuid: "g1"}
	changed, err := apply(context.Background(), msg, &bongov1.MailMeta{}, false)
	if err == nil || changed {
		t.Fatalf("changed=%v err=%v, want a failure", changed, err)
	}
	if e.mailboxExists(t, "DMARC") {
		t.Error("the move target was created for a message that is gone")
	}
}

// A run with failures logs one warning carrying the count and the class of
// the first error only, so no folder or tag name, subject or address reaches
// the log.
func TestRuleRunLogsFailuresOnce(t *testing.T) {
	tests := []struct {
		name     string
		rule     *bongov1.FilterRule
		failing  bool // writes through the mailbox store fail
		wantWarn bool
		wantErr  string
	}{
		{"invalid tag name", actRule(tg("Secret Tag!")), false, true, "error_class=tag"},
		{"move to a folder that cannot be written", actRule(mv("Secret Folder")), true, true, "error_class=move"},
		{"copy to a folder that cannot be written", actRule(cp("Secret Folder")), true, true, "error_class=copy"},
		{"flag that cannot be written", actRule(act("flag")), true, true, "error_class=flag"},
		{"no failures", actRule(act("flag")), false, false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newActionEnv(t)
			e.add(t, "hit")
			e.add(t, "hit")
			if tc.failing {
				e.h.mailboxes = store.NewMailboxStore(e.env.ps, &failAfterApplier{inner: e.env.applier})
			}
			logs := &bytes.Buffer{}
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&lockedBuf{b: logs}, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })

			res, _ := runActions(t, e, tc.rule, "INBOX", false)
			out := logs.String()
			n := strings.Count(out, "rules: run had failures")
			if !tc.wantWarn {
				if n != 0 || res.Failed != 0 {
					t.Fatalf("failed=%d, warnings=%d in %s", res.Failed, n, out)
				}
				return
			}
			if res.Failed != 2 || n != 1 {
				t.Fatalf("failed=%d, warnings=%d, want 2 and 1: %s", res.Failed, n, out)
			}
			for _, want := range []string{"level=WARN", "user_id=u1", "failed=2", tc.wantErr} {
				if !strings.Contains(out, want) {
					t.Errorf("log missing %q: %s", want, out)
				}
			}
			for _, leak := range []string{"Secret", "stored@example.com", "a@example.com", "subject", "error="} {
				if strings.Contains(out, leak) {
					t.Errorf("log carries %q: %s", leak, out)
				}
			}
		})
	}
}

func TestRuleRunErrorClass(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"read", errRuleRunRead, "read"},
		{"move", runFailure(runFailMove, errors.New("rules run: move: INBOX/Secret")), "move"},
		{"copy", runFailure(runFailCopy, errors.New("x")), "copy"},
		{"flag", runFailure(runFailFlag, errors.New("x")), "flag"},
		{"tag", runFailure(runFailTag, errRuleRunTagName), "tag"},
		{"delete", runFailure(runFailDelete, errors.New("x")), "delete"},
		{"deadline in a step", runFailure(runFailMove, fmt.Errorf("rules run: move: %w", context.DeadlineExceeded)), "timeout"},
		{"cancelled", context.Canceled, "timeout"},
		{"unclassified", errors.New("rules run: target: Secret"), "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ruleRunErrorClass(tt.err); got != tt.want {
				t.Errorf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRuleRunLogsCountsWithoutFolder pins the one INFO line a run writes: it
// carries the counts and the duration, and never the run folder's name, a
// subject or a sender.
func TestRuleRunLogsCountsWithoutFolder(t *testing.T) {
	const folder = "Secret Folder"
	tests := []struct {
		name        string
		preview     bool
		wantChanged float64
	}{
		{"preview", true, 2},
		{"run", false, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newActionEnv(t)
			if err := e.env.mailboxes.CreateMailbox("u1", folder); err != nil {
				t.Fatal(err)
			}
			for i, subject := range []string{"hit Confidential", "hit Confidential", "other Confidential"} {
				raw := "From: sender@example.com\r\nSubject: " + subject + "\r\n\r\nbody\r\n"
				hash, err := e.blobs.Put([]byte(raw))
				if err != nil {
					t.Fatal(err)
				}
				meta := &bongov1.MailMeta{From: "sender@example.com", Subject: subject, ReceivedAt: 1700000000,
					RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(raw))}}
				e.putMeta(t, fmt.Sprintf("s%d", i), meta)
				if _, err := e.env.mailboxes.DeliverMessage("u1", folder, meta, 0); err != nil {
					t.Fatal(err)
				}
			}
			logs := &bytes.Buffer{}
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&lockedBuf{b: logs}, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })

			if _, _, err := tryRunActions(e, actRule(act("flag")), folder, tc.preview); err != nil {
				t.Fatal(err)
			}
			out := logs.String()
			var line map[string]any
			n := 0
			for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
				var rec map[string]any
				if err := json.Unmarshal([]byte(l), &rec); err != nil {
					t.Fatalf("log line %q: %v", l, err)
				}
				if rec["msg"] == "rules: run" {
					line = rec
					n++
				}
			}
			if n != 1 {
				t.Fatalf("%d 'rules: run' lines, want 1: %s", n, out)
			}
			want := map[string]any{
				"level": "INFO", "user_id": "u1", "rule_id": "r", "preview": tc.preview,
				"checked": float64(3), "matched": float64(2), "changed": tc.wantChanged, "failed": float64(0),
			}
			for k, v := range want {
				if line[k] != v {
					t.Errorf("%s = %v, want %v", k, line[k], v)
				}
			}
			if _, ok := line["duration"].(float64); !ok {
				t.Errorf("duration missing or not a number: %v", line["duration"])
			}
			for _, leak := range []string{"Secret", "Folder", "Confidential", "sender@example.com", "folder"} {
				if strings.Contains(out, leak) {
					t.Errorf("log carries %q: %s", leak, out)
				}
			}
		})
	}
}
