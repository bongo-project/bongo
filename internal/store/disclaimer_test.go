package store

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/disclaimer"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func newDisclaimerEnv(t *testing.T) (*PebbleStore, *DisclaimerStore) {
	t.Helper()
	ps, err := NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { ps.Close() })
	return ps, NewDisclaimerStore(ps, &directApplier{store: ps})
}

func TestDisclaimerKey(t *testing.T) {
	if got := string(DisclaimerKey(" Example.COM ")); got != "/system/domain/example.com/disclaimer" {
		t.Fatalf("key = %q", got)
	}
}

func TestNormalizeDisclaimer(t *testing.T) {
	tests := []struct {
		name  string
		in    *bongov1.DomainDisclaimer
		field string // expected error field, "" for success
	}{
		{"ok", &bongov1.DomainDisclaimer{Enabled: true, Text: "Hello\r\nworld\r\n\r\n\r\n\r\nbye "}, ""},
		{"empty enabled", &bongov1.DomainDisclaimer{Enabled: true}, "empty"},
		{"empty disabled", &bongov1.DomainDisclaimer{}, ""},
		{"control char", &bongov1.DomainDisclaimer{Text: "a\x00b"}, "text"},
		{"escape char", &bongov1.DomainDisclaimer{Text: "a\x1bb"}, "text"},
		{"too long", &bongov1.DomainDisclaimer{Text: strings.Repeat("a", MaxDisclaimerBytes+1)}, "text"},
		{"too many lines", &bongov1.DomainDisclaimer{Text: strings.Repeat("a\n", MaxDisclaimerLines+1)}, "text"},
		{"html too long", &bongov1.DomainDisclaimer{Html: "<p>" + strings.Repeat("a", MaxDisclaimerBytes) + "</p>"}, "html"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NormalizeDisclaimer(tt.in)
			if tt.field == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			var fe *DisclaimerFieldError
			if !errors.As(err, &fe) || fe.Field != tt.field {
				t.Fatalf("err = %v, want field %q", err, tt.field)
			}
		})
	}
}

func TestNormalizeDisclaimerText(t *testing.T) {
	d := &bongov1.DomainDisclaimer{Enabled: true, Text: " a\r\nb\r\n\r\n\r\n\r\nc \n"}
	if err := NormalizeDisclaimer(d); err != nil {
		t.Fatal(err)
	}
	if d.Text != "a\nb\n\nc" {
		t.Fatalf("text = %q", d.Text)
	}
}

func TestNormalizeDisclaimerSanitisesHTML(t *testing.T) {
	d := &bongov1.DomainDisclaimer{Enabled: true, Html: `<p onclick="x()">Hi <script>alert(1)</script><img src=x onerror="alert(2)"><a href="javascript:alert(3)">link</a> <b>bold</b></p>`}
	if err := NormalizeDisclaimer(d); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"script", "onerror", "onclick", "javascript:", "alert"} {
		if strings.Contains(strings.ToLower(d.Html), bad) {
			t.Fatalf("%q survived: %s", bad, d.Html)
		}
	}
	if !strings.Contains(d.Html, "<b>bold</b>") {
		t.Fatalf("formatting lost: %s", d.Html)
	}
}

func TestDisclaimerStorePutGet(t *testing.T) {
	ps, s := newDisclaimerEnv(t)
	if d, err := s.Get("example.com"); err != nil || d != nil {
		t.Fatalf("missing: %v %v", d, err)
	}
	in := &bongov1.DomainDisclaimer{Enabled: true, Text: "plain", Html: `<p>x<script>bad()</script></p>`}
	if err := s.Put("Example.com", in, "admin1"); err != nil {
		t.Fatal(err)
	}
	raw, err := ps.Get(DisclaimerKey("example.com"))
	if err != nil {
		t.Fatalf("key not written: %v", err)
	}
	var stored bongov1.DomainDisclaimer
	if err := proto.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored.Html, "script") || stored.UpdatedBy != "admin1" || stored.UpdatedAt == 0 || stored.AllRecipients {
		t.Fatalf("stored = %+v", &stored)
	}
	if in.Html != `<p>x<script>bad()</script></p>` {
		t.Fatal("Put changed its input")
	}
	if err := s.Put("example.com", &bongov1.DomainDisclaimer{Enabled: true}, "a"); err == nil {
		t.Fatal("empty enabled disclaimer stored")
	}
}

func TestDisclaimerText(t *testing.T) {
	got := DisclaimerText(&bongov1.DomainDisclaimer{Html: "<p>One</p><p>Two <b>three</b></p>"})
	if got.Plain != "One\n\nTwo three" {
		t.Fatalf("plain = %q", got.Plain)
	}
}

func TestDisclaimerPlanCopies(t *testing.T) {
	pl := &DisclaimerPlan{Domain: "example.org", Text: DisclaimerText(&bongov1.DomainDisclaimer{Text: "DISC"})}
	raw := []byte("From: a@example.org\r\nSubject: s\r\n\r\nbody\r\n")
	c := pl.Apply(raw, true)
	if !c.Result.Applied || string(c.Local) != string(raw) || !strings.Contains(string(c.Relay), "DISC") || !strings.Contains(string(c.Sent), "DISC") || !c.Differs() {
		t.Fatalf("external-only: %+v", c.Result)
	}
	pl.AllRecipients = true
	c = pl.Apply(raw, true)
	if !strings.Contains(string(c.Local), "DISC") || c.Differs() {
		t.Fatal("all recipients: local copy must carry it")
	}
	pl.AllRecipients = false
	c = pl.Apply(raw, false)
	if c.Differs() || strings.Contains(string(c.Sent), "DISC") {
		t.Fatal("no external recipient must leave Sent alone")
	}
}

func TestDisclaimerHTMLKeepsBreaks(t *testing.T) {
	got := DisclaimerText(&bongov1.DomainDisclaimer{Html: "<p>First  paragraph,\nline one<br>line two</p><p>Second &amp; last</p>"})
	if got.Plain != "First paragraph, line one\nline two\n\nSecond & last" {
		t.Fatalf("plain = %q", got.Plain)
	}
}

func TestNormalizeDisclaimerBalancesHTML(t *testing.T) {
	d := &bongov1.DomainDisclaimer{Enabled: true, Html: "</div></body></html><b>x"}
	if err := NormalizeDisclaimer(d); err != nil {
		t.Fatal(err)
	}
	if d.Html != "<b>x</b>" {
		t.Fatalf("html = %q", d.Html)
	}
	msg := "From: a@example.org\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><div>hi</div></body></html>\r\n"
	out, res := disclaimer.Apply([]byte(msg), DisclaimerText(d), "example.org")
	if !res.Applied {
		t.Fatal(res.Reason)
	}
	dec := strings.ReplaceAll(strings.ReplaceAll(string(out), "=\r\n", ""), "=3D", "=")
	if !strings.Contains(dec, `<div class="bongo-disclaimer"><b>x</b></div></body>`) {
		t.Fatalf("wrapper broken:\n%s", dec)
	}
	if strings.Count(strings.ToLower(dec), "</body>") != 1 || strings.Count(dec, "</div>") != 2 {
		t.Fatalf("stray closing tags:\n%s", dec)
	}
}

func TestDisclaimerPlanFollowsAliasDomain(t *testing.T) {
	ps, s := newDisclaimerEnv(t)
	prof, err := proto.Marshal(&bongov1.UserProfile{Email: "ann@Alias.example"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/user/u1/profile"), prof); err != nil {
		t.Fatal(err)
	}
	if err := ps.Set(DomainAliasOfKey("alias.example"), []byte("main.example")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put("main.example", &bongov1.DomainDisclaimer{Enabled: true, AllRecipients: true, Text: "MAIN"}, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Put("alias.example", &bongov1.DomainDisclaimer{Enabled: true, AllRecipients: true, Text: "ALIAS"}, "a"); err != nil {
		t.Fatal(err)
	}
	p := &DisclaimerPlanner{Policies: s, Pebble: ps}
	pl, err := p.Plan("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	if pl == nil || pl.Domain != "main.example" || pl.Text.Plain != "MAIN" {
		t.Fatalf("plan = %+v", pl)
	}
}
