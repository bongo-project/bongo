package templates

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/web/middleware"
)

func ruleT(ctx context.Context, key string) string { return t(ctx, key) }

var ruleLocales = []string{"en", "de", "es", "fr"}

func TestRuleConditionText(t *testing.T) {
	tests := []struct {
		name  string
		cond  ConditionInfo
		label []string // message keys whose translation must appear
		value string
	}{
		{"from contains", ConditionInfo{"from", "contains", "boss@example.com"}, []string{"rules.fieldFrom", "rules.opContains"}, "boss@example.com"},
		{"to not_contains", ConditionInfo{"to", "not_contains", "me"}, []string{"rules.fieldTo", "rules.opNotContains"}, "me"},
		{"cc equals", ConditionInfo{"cc", "equals", "a@b.c"}, []string{"rules.fieldCc", "rules.opEquals"}, "a@b.c"},
		{"subject matches", ConditionInfo{"subject", "matches", "^\\[ci\\] <b>"}, []string{"rules.fieldSubject", "rules.opMatches"}, "^\\[ci\\] <b>"},
		{"body contains", ConditionInfo{"body", "contains", "invoice"}, []string{"rules.fieldBody", "rules.opContains"}, "invoice"},
		{"attachment true", ConditionInfo{"has_attachment", "equals", "true"}, []string{"rules.fieldHasAttachment", "rules.opEquals", "common.yes"}, ""},
		{"attachment false", ConditionInfo{"has_attachment", "equals", "false"}, []string{"rules.fieldHasAttachment", "rules.opEquals", "common.no"}, ""},
		{"size greater", ConditionInfo{"size", "greater_than", "1048576"}, []string{"rules.fieldSize", "rules.opGreaterThan"}, "1048576"},
		{"size less", ConditionInfo{"size", "less_than", "512"}, []string{"rules.fieldSize", "rules.opLessThan"}, "512"},
		{"header", ConditionInfo{"header:X-List-Id", "contains", "dev.example"}, []string{"rules.fieldHeader", "rules.opContains"}, "dev.example"},
		{"header name", ConditionInfo{"header:X-List-Id", "contains", "dev.example"}, []string{"rules.fieldHeader"}, "X-List-Id"},
		{"header uppercase prefix", ConditionInfo{"HEADER:X-Spam", "equals", "yes"}, []string{"rules.fieldHeader", "rules.opEquals"}, "yes"},
		{"header name upper", ConditionInfo{"HEADER:X-Spam", "equals", "yes"}, []string{"rules.fieldHeader"}, "X-Spam"},
		{"mixed case field", ConditionInfo{"From", "Contains", "bob"}, []string{"rules.fieldFrom", "rules.opContains"}, "bob"},
		{"mixed case attachment", ConditionInfo{"Has_Attachment", "equals", "TRUE"}, []string{"rules.fieldHasAttachment", "common.yes"}, ""},
		{"unknown field", ConditionInfo{"weird", "contains", "zzz"}, []string{"rules.opContains"}, "weird"},
		{"unknown operator", ConditionInfo{"from", "sounds_like", "bob"}, []string{"rules.fieldFrom"}, "sounds_like"},
	}
	for _, loc := range ruleLocales {
		ctx := middleware.WithLocale(context.Background(), loc)
		for _, tc := range tests {
			t.Run(loc+"/"+tc.name, func(t *testing.T) {
				got := ruleConditionText(ctx, tc.cond)
				if strings.TrimSpace(got) == "" {
					t.Fatal("empty summary")
				}
				if strings.Contains(got, "rules.") || strings.Contains(got, "common.") {
					t.Errorf("message id leaked: %q", got)
				}
				if tc.value != "" && !strings.Contains(got, tc.value) {
					t.Errorf("%q lacks value %q", got, tc.value)
				}
				for _, k := range tc.label {
					if want := ruleT(ctx, k); !strings.Contains(got, want) {
						t.Errorf("%q lacks %s=%q", got, k, want)
					}
				}
				if strings.HasSuffix(strings.TrimSpace(got), ":") {
					t.Errorf("dangling colon: %q", got)
				}
			})
		}
	}
}

func TestRuleActionText(t *testing.T) {
	tests := []struct {
		name   string
		action ActionInfo
		key    string
		needs  []string
		never  []string
	}{
		{"move", ActionInfo{Type: "move", Target: "Archive"}, "rules.actionMove", []string{"Archive"}, nil},
		{"copy", ActionInfo{Type: "copy", Target: "Backup"}, "rules.actionCopy", []string{"Backup"}, nil},
		{"forward", ActionInfo{Type: "forward", Target: "a@b.example"}, "rules.actionForward", []string{"a@b.example"}, nil},
		{"flag empty", ActionInfo{Type: "flag"}, "rules.actionFlag", nil, nil},
		{"flag target", ActionInfo{Type: "flag", Target: "TGT9"}, "rules.actionFlag", nil, []string{"TGT9"}},
		{"mark_read", ActionInfo{Type: "mark_read", Target: "TGT9"}, "rules.actionMarkRead", nil, []string{"TGT9"}},
		{"delete", ActionInfo{Type: "delete", Target: "TGT9"}, "rules.actionDelete", nil, []string{"TGT9"}},
		{"tag several", ActionInfo{Type: "tag", Tags: []string{"news", "later"}}, "rules.actionTag", []string{"news, later"}, nil},
		{"tag none", ActionInfo{Type: "tag"}, "rules.actionTag", nil, nil},
		{"empty type", ActionInfo{}, "rules.actionNone", nil, nil},
		{"unknown type", ActionInfo{Type: "explode", Target: "TGT7"}, "", []string{"explode", "TGT7"}, nil},
		{"mixed case move", ActionInfo{Type: "Move", Target: "Archive"}, "rules.actionMove", []string{"Archive"}, nil},
		{"mixed case tag", ActionInfo{Type: "TAG", Tags: []string{"news"}}, "rules.actionTag", []string{"news"}, []string{"TAG"}},
	}
	for _, loc := range ruleLocales {
		ctx := middleware.WithLocale(context.Background(), loc)
		for _, tc := range tests {
			t.Run(loc+"/"+tc.name, func(t *testing.T) {
				got := ruleActionText(ctx, tc.action)
				if strings.TrimSpace(got) == "" {
					t.Fatal("empty summary")
				}
				if strings.Contains(got, "rules.") {
					t.Errorf("message id leaked: %q", got)
				}
				if tc.key != "" && !strings.Contains(got, ruleT(ctx, tc.key)) {
					t.Errorf("%q lacks %s", got, tc.key)
				}
				for _, n := range tc.never {
					if strings.Contains(got, n) {
						t.Errorf("%q must not show %q", got, n)
					}
				}
				for _, n := range tc.needs {
					if !strings.Contains(got, n) {
						t.Errorf("%q lacks %q", got, n)
					}
				}
				if strings.HasSuffix(strings.TrimSpace(got), ":") {
					t.Errorf("dangling colon: %q", got)
				}
			})
		}
	}
}

func renderRulesList(t *testing.T, rules []RuleInfo) string {
	t.Helper()
	var buf bytes.Buffer
	if err := RulesListPage(rules, "a@example.com", "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render: %v", err)
	}
	return buf.String()
}

func TestRulesListPageStructure(t *testing.T) {
	rules := []RuleInfo{
		{ID: "r1", Name: "Multi", Priority: 1, Enabled: true,
			Conditions: []ConditionInfo{{"from", "contains", "AAA1"}, {"subject", "contains", "BBB2"}, {"size", "greater_than", "CCC3"}},
			Actions:    []ActionInfo{{Type: "move", Target: "Archive"}, {Type: "flag"}}},
		{ID: "r2", Name: "<script>x</script>", Priority: 2, Enabled: false,
			Conditions: []ConditionInfo{{"body", "matches", "<img src=x>"}},
			Actions:    []ActionInfo{{Type: "tag", Tags: []string{"a<b"}}}},
	}
	out := renderRulesList(t, rules)
	and := ruleT(context.Background(), "rules.and")
	if n := strings.Count(out, `<span class="rule-and">`+and+`</span>`); n != 2 {
		t.Errorf("want 2 localised and separators, got %d", n)
	}
	dis, en := ruleT(context.Background(), "rules.stateDisabled"), ruleT(context.Background(), "common.enabled")
	if !strings.Contains(out, `<span class="sr-only">`+en+`</span>`) || !strings.Contains(out, `<span class="sr-only">`+dis+`</span>`) {
		t.Error("state labels wrong")
	}
	r1 := out[strings.Index(out, `data-id="r1"`):strings.Index(out, `data-id="r2"`)]
	if !strings.Contains(r1, `<span class="sr-only">`+en+`</span>`) || strings.Contains(r1, `<span class="sr-only">`+dis+`</span>`) {
		t.Error("r1 must read Enabled")
	}
	if !strings.Contains(out[strings.Index(out, `data-id="r2"`):], `<span class="sr-only">`+dis+`</span>`) {
		t.Error("r2 must read Disabled")
	}
	if n := strings.Count(out, `class="condition"`); n != 4 {
		t.Errorf("want 4 condition chips, got %d", n)
	}
	for _, v := range []string{"AAA1", "BBB2", "CCC3"} {
		if !strings.Contains(out, v) {
			t.Errorf("missing condition value %s", v)
		}
	}
	for _, want := range []string{
		`id="rules-list"`, `id="sortable-rules"`, `data-id="r1"`, `data-id="r2"`,
		`data-move-dir="down"`, `data-move-id="r1"`, `data-move-dir="up"`,
		`id="run-results-r1"`, `hx-post="/settings/rules/r1/run"`,
		`hx-target="#run-results-r1"`, `hx-vals='{"folder":"INBOX","preview":"1"}'`, `hx-delete="/settings/rules/r1"`,
		`hx-confirm=`, `hx-target="closest .rule-item"`, `href="/settings/rules/new"`,
		`class="page-head"`, `x-data="messageMore"`, `aria-controls="rule-menu-r1"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	r1menu := out[strings.Index(out, `hx-post="/settings/rules/r1/run"`):]
	r1menu = r1menu[:strings.Index(r1menu, "</button>")]
	if !strings.Contains(r1menu, `x-on:click="dismiss()"`) {
		t.Error("Preview item must close the menu")
	}
	if strings.Contains(out, "<script>x") || strings.Contains(out, "<img src=x>") || strings.Contains(out, "a<b") {
		t.Error("user input not escaped")
	}
	if strings.Contains(out, "rules.") {
		t.Error("message id leaked")
	}
	if strings.Count(out, `<input`) > 0 && strings.Contains(out, `type="checkbox"`) {
		t.Error("row must not render a toggle input (no backend)")
	}
}

func TestRulesListPageEmpty(t *testing.T) {
	out := renderRulesList(t, nil)
	if !strings.Contains(out, ruleT(context.Background(), "rules.noRulesYet")) || !strings.Contains(out, `href="/settings/rules/new"`) {
		t.Error("empty state lost")
	}
}

func renderT(t *testing.T, c interface {
	Render(context.Context, io.Writer) error
}) string {
	t.Helper()
	var buf bytes.Buffer
	if err := c.Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestRuleRunResult(t *testing.T) {
	ctx := context.Background()
	actions := []ActionInfo{{Type: "copy", Target: "Backup"}, {Type: "flag"}}
	view := RuleRunView{Checked: 5, Matched: 2, Changed: 2, Samples: []MailSample{{Subject: "S<b>", From: "F", Date: "D"}}}

	out := renderT(t, RuleRunResult("r1", "In\"box", true, view, actions, true))
	if !strings.Contains(out, `<div id="run-results-r1" class="rule-results" data-form-status>`) || strings.Contains(out, "<tr") {
		t.Errorf("unexpected markup: %s", out)
	}
	// Every action that would run is listed, in order.
	if !strings.Contains(out, ruleActionText(ctx, ActionInfo{Type: "copy", Target: "Backup"})+", "+ruleActionText(ctx, ActionInfo{Type: "flag"})) {
		t.Errorf("preview must list every action: %s", out)
	}
	if !strings.Contains(out, fmt.Sprintf(ruleT(ctx, "rules.runMatched"), 2, 5)) {
		t.Error("match count missing")
	}
	if !strings.Contains(out, fmt.Sprintf(ruleT(ctx, "rules.runConfirm"), 2)) || !strings.Contains(out, `hx-post="/settings/rules/r1/run"`) {
		t.Errorf("run form missing: %s", out)
	}
	if !strings.Contains(out, `name="folder" value="In&#34;box"`) {
		t.Errorf("hidden folder not escaped: %s", out)
	}
	if strings.Contains(out, "S<b>") {
		t.Error("sample not escaped")
	}
	if !strings.Contains(out, ruleT(ctx, "rules.runNoForward")) {
		t.Error("forward notice missing")
	}
	if strings.Contains(out, "rules.") {
		t.Error("message id leaked")
	}

	view.Changed = 0
	out = renderT(t, RuleRunResult("r1", "INBOX", true, view, actions, false))
	if strings.Contains(out, "<form") || !strings.Contains(out, ruleT(ctx, "rules.runNothing")) {
		t.Errorf("nothing to run must show no form: %s", out)
	}
	if strings.Contains(out, ruleT(ctx, "rules.runNoForward")) {
		t.Error("forward notice without a forward action")
	}

	view = RuleRunView{Checked: 9, Matched: 5, Changed: 3, Skipped: 1, Failed: 1, Remaining: 4, Cap: 9, Capped: true, Stopped: true}
	out = renderT(t, RuleRunResult("r1", "INBOX", false, view, actions, true))
	for _, want := range []string{
		fmt.Sprintf(ruleT(ctx, "rules.runDone"), 3), fmt.Sprintf(ruleT(ctx, "rules.runFailed"), 1),
		fmt.Sprintf(ruleT(ctx, "rules.runSkipped"), 1), fmt.Sprintf(ruleT(ctx, "rules.runRemaining"), 4),
		fmt.Sprintf(ruleT(ctx, "rules.runCapped"), 9), ruleT(ctx, "rules.runStopped"), ruleT(ctx, "rules.runNoForward"),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("run result lacks %q", want)
		}
	}
	if strings.Contains(out, "<form") {
		t.Error("a finished run offers no further run form")
	}
}

func TestRuleEditPageRunSection(t *testing.T) {
	ctx := context.Background()
	rule := RuleInfo{ID: "r1", Name: "n", Actions: []ActionInfo{{Type: "flag"}}}
	out := renderT(t, RuleFormPage(rule, []string{"INBOX", "Archive"}, []string{"INBOX", "Archive"}, false, "a@b.c", ""))
	formEnd := strings.Index(out, "</form>")
	run := strings.Index(out, ruleT(ctx, "rules.runNow"))
	if formEnd < 0 || run < formEnd {
		t.Fatalf("run section must follow the edit form (form ends %d, section at %d)", formEnd, run)
	}
	section := out[run:]
	for _, want := range []string{
		`hx-post="/settings/rules/r1/run"`, `name="preview" value="1"`,
		`<option value="INBOX" selected>`, `<option value="Archive">`,
		`id="run-results-r1"`, ruleT(ctx, "rules.runPreview"),
	} {
		if !strings.Contains(section, want) {
			t.Errorf("run section lacks %s", want)
		}
	}
	if strings.Count(out[:run], "<form") != strings.Count(out[:run], "</form>") {
		t.Error("the run section is nested inside another form")
	}
	if strings.Contains(out, `id="run-results-r1" hidden`) || strings.Contains(out, `hidden data-form-status`) {
		t.Error("run results placeholder must not be hidden, or refusals stay invisible")
	}
	fresh := renderT(t, RuleFormPage(rule, []string{"INBOX"}, nil, true, "a@b.c", ""))
	if strings.Contains(fresh, ruleT(ctx, "rules.runNow")) || strings.Contains(fresh, "/run") {
		t.Error("new-rule page must not offer a run")
	}
}

func TestRuleActionsText(t *testing.T) {
	ctx := context.Background()
	if got := ruleActionsText(ctx, nil); got != ruleT(ctx, "rules.actionNone") {
		t.Errorf("no actions = %q", got)
	}
	got := ruleActionsText(ctx, []ActionInfo{{Type: "move", Target: "Archive"}, {Type: "tag", Tags: []string{"a", "b"}}, {Type: "delete"}})
	want := ruleActionText(ctx, ActionInfo{Type: "move", Target: "Archive"}) + ", " +
		ruleActionText(ctx, ActionInfo{Type: "tag", Tags: []string{"a", "b"}}) + ", " +
		ruleActionText(ctx, ActionInfo{Type: "delete"})
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestRuleRunCappedNamesTheCap pins the capped notice in every locale: it
// names how many of the newest messages were checked, filled from the cap.
func TestRuleRunCappedNamesTheCap(t *testing.T) {
	tests := []struct {
		locale, want string
	}{
		{"en", "Checked the newest 5000 messages of this folder"},
		{"de", "Es wurden die neuesten 5000 Nachrichten dieses Ordners geprüft"},
		{"es", "Se comprobaron los 5000 mensajes más recientes de esta carpeta"},
		{"fr", "Les 5000 messages les plus récents de ce dossier ont été vérifiés"},
		{"pt_BR", "Foram verificadas as 5000 mensagens mais recentes desta pasta"},
	}
	for _, tc := range tests {
		t.Run(tc.locale, func(t *testing.T) {
			ctx := middleware.WithLocale(context.Background(), tc.locale)
			view := RuleRunView{Checked: rules.MaxRunMessages, Cap: rules.MaxRunMessages, Capped: true}
			var buf bytes.Buffer
			if err := RuleRunResult("r1", "INBOX", true, view, nil, false).Render(ctx, &buf); err != nil {
				t.Fatal(err)
			}
			if out := buf.String(); !strings.Contains(out, tc.want) {
				t.Errorf("capped notice missing %q: %s", tc.want, out)
			}
			view.Capped = false
			buf.Reset()
			if err := RuleRunResult("r1", "INBOX", true, view, nil, false).Render(ctx, &buf); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(buf.String(), tc.want) {
				t.Error("capped notice shown for a run that was not capped")
			}
		})
	}
}
