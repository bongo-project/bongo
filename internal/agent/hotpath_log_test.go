package agent

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/mail"
	"github.com/bongo-project/bongo/internal/observability"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// capturedRecord is one log record kept by hotpathCapture.
type capturedRecord struct {
	level slog.Level
	msg   string
	attrs map[string]slog.Value
}

// hotpathCapture records every log record at every level.
type hotpathCapture struct {
	mu   *sync.Mutex
	recs *[]capturedRecord
	pre  []slog.Attr
}

func newHotpathCapture() *hotpathCapture {
	return &hotpathCapture{mu: &sync.Mutex{}, recs: &[]capturedRecord{}}
}

func (c *hotpathCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *hotpathCapture) Handle(_ context.Context, r slog.Record) error {
	rec := capturedRecord{level: r.Level, msg: r.Message, attrs: map[string]slog.Value{}}
	for _, a := range c.pre {
		rec.attrs[a.Key] = a.Value
	}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value
		return true
	})
	c.mu.Lock()
	*c.recs = append(*c.recs, rec)
	c.mu.Unlock()
	return nil
}

func (c *hotpathCapture) WithAttrs(as []slog.Attr) slog.Handler {
	n := *c
	n.pre = append(append([]slog.Attr(nil), c.pre...), as...)
	return &n
}

func (c *hotpathCapture) WithGroup(string) slog.Handler { return c }

func (c *hotpathCapture) reset() {
	c.mu.Lock()
	*c.recs = nil
	c.mu.Unlock()
}

func (c *hotpathCapture) snapshot() []capturedRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedRecord(nil), *c.recs...)
}

// hotpathPrefixes are the log message prefixes of the accept, pipeline and
// delivery path. One accepted message may log at most one INFO record whose
// message starts with one of them.
var hotpathPrefixes = []string{
	"smtp:", "spool:", "pipeline:", "antispam", "dmarc:", "antivirus:",
	"spamassassin:", "attachment-policy:", "rules:", "deliver:", "dedup",
	"journal:", "groups:", "disclaimer", "fsm:", "index", "relay:", "queue:",
}

func isHotpath(msg string) bool {
	for _, p := range hotpathPrefixes {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	return false
}

// hotpathResolver answers SPF lookups from a fixed table so the test never
// reaches the network. A name it does not know has no records.
type hotpathResolver struct {
	mu      sync.Mutex
	txt     map[string][]string
	queries []string
}

func (r *hotpathResolver) LookupTXT(_ context.Context, domain string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, domain)
	return r.txt[domain], nil
}

func (r *hotpathResolver) LookupIP(context.Context, string) ([]net.IP, error) { return nil, nil }

func (r *hotpathResolver) LookupMX(context.Context, string) ([]*net.MX, error) { return nil, nil }

func (r *hotpathResolver) asked(domain string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.queries {
		if q == domain {
			return true
		}
	}
	return false
}

// TestAcceptedMessageLogsOneInfoLine drives real mail through a dev agent and
// checks that one accepted message writes at most one INFO line on the hot
// path, however many local recipients it has, while the routine per-message
// lines still exist at DEBUG.
func TestAcceptedMessageLogsOneInfoLine(t *testing.T) {
	tests := []struct {
		name       string
		recipients []string
		submission bool
		journal    bool
		disclaimer bool
	}{
		{name: "mx one recipient", recipients: []string{"bob"}},
		{name: "mx two recipients", recipients: []string{"bob", "carol"}},
		{name: "submission one recipient", recipients: []string{"bob"}, submission: true},
		{name: "mx two recipients with journaling", recipients: []string{"bob", "carol"}, journal: true},
		{name: "submission with a domain disclaimer", recipients: []string{"bob", "carol"}, submission: true, disclaimer: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capt := newHotpathCapture()
			cfg := config.Defaults()
			isolatePorts(t, cfg)
			cfg.Server.Role = "dev"
			cfg.POP3.Enabled = false
			cfg.IMAP.Enabled = false
			cfg.SMTP.Enabled = true
			cfg.SMTP.Hostname = "mx.hotpath.test"

			a, err := NewAgent(cfg, slog.New(capt))
			if err != nil {
				t.Fatalf("NewAgent: %v", err)
			}
			// SPF runs against a fixed table: the MX sender's domain allows
			// the loopback client, every other name has no record.
			dns := &hotpathResolver{txt: map[string][]string{
				"remote.invalid": {"v=spf1 ip4:127.0.0.1 -all"},
			}}
			a.spfChecker = mail.NewSPFCheckerWithResolver(dns)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("Run returned error: %v", err)
				}
			})
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) && !a.Ready() {
				time.Sleep(20 * time.Millisecond)
			}
			if !a.Ready() {
				t.Fatal("agent did not become ready")
			}

			ids := map[string]string{}
			for _, u := range append([]string{"alice"}, tt.recipients...) {
				id, err := auth.CreateUser(a, a.Metadata, u+"@hotpath.test", u, "pass1234", false)
				if err != nil {
					t.Fatal(err)
				}
				ids[u] = id
			}
			if tt.journal {
				id, err := auth.CreateUser(a, a.Metadata, "journal@hotpath.test", "Journal", "pass1234", false)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.JournalStore.Put("hotpath.test", &bongov1.JournalSetting{Enabled: true, Address: "journal@hotpath.test", UserId: id}, "admin"); err != nil {
					t.Fatal(err)
				}
			}
			if tt.disclaimer {
				d := &bongov1.DomainDisclaimer{Enabled: true, Text: "Hotpath disclaimer.", AllRecipients: true}
				if err := a.Disclaimers.Put("hotpath.test", d, "admin"); err != nil {
					t.Fatal(err)
				}
			}
			appliedBefore := testutil.ToFloat64(observability.DisclaimerAppliedTotal)

			from := "sender@remote.invalid"
			addr := a.SMTP.MXAddr()
			if tt.submission {
				from = "alice@hotpath.test"
				addr = a.SMTP.SubmissionAddr()
			}
			c, err := gosmtp.Dial(addr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer c.Close()
			if tt.submission {
				if err := c.Auth(sasl.NewPlainClient("", "alice@hotpath.test", "pass1234")); err != nil {
					t.Fatalf("AUTH: %v", err)
				}
			}
			// The window opens here: after the agent is ready, the users
			// exist and, for submission, AUTH has succeeded.
			capt.reset()
			if err := c.Mail(from, nil); err != nil {
				t.Fatal(err)
			}
			for _, u := range tt.recipients {
				if err := c.Rcpt(u+"@hotpath.test", nil); err != nil {
					t.Fatalf("RCPT %s: %v", u, err)
				}
			}
			w, err := c.Data()
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: hotpath\r\n\r\nhello\r\n", from, tt.recipients[0]+"@hotpath.test")
			if _, err := io.WriteString(w, body); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("DATA: %v", err)
			}

			// End the window on observed signals: the mail is stored for
			// every recipient and the runner logged each envelope as processed.
			waitUntil := time.Now().Add(20 * time.Second)
			for {
				stored := 0
				for _, u := range tt.recipients {
					msgs, err := a.Mailboxes.ListMessages(ids[u], "INBOX")
					if err == nil && len(msgs) > 0 {
						stored++
					}
				}
				processed := 0
				for _, r := range capt.snapshot() {
					if r.msg == "pipeline: message processed" {
						processed++
					}
				}
				if stored == len(tt.recipients) && processed >= len(tt.recipients) {
					break
				}
				if time.Now().After(waitUntil) {
					t.Fatalf("mail not fully delivered: stored %d/%d, processed %d", stored, len(tt.recipients), processed)
				}
				time.Sleep(20 * time.Millisecond)
			}

			recs := capt.snapshot()
			var infos []capturedRecord
			debug := map[string]int{}
			for _, r := range recs {
				if !isHotpath(r.msg) {
					continue
				}
				switch r.level {
				case slog.LevelInfo:
					infos = append(infos, r)
				case slog.LevelDebug:
					debug[r.msg]++
				}
			}
			if len(infos) > 1 {
				var lines []string
				for _, r := range infos {
					lines = append(lines, fmt.Sprintf("%s %v", r.msg, r.attrs))
				}
				t.Fatalf("%d INFO records for one accepted message, want at most 1:\n%s", len(infos), strings.Join(lines, "\n"))
			}
			if len(infos) != 1 || infos[0].msg != "smtp: message accepted" {
				t.Fatalf("INFO records = %v, want the single smtp: message accepted line", infos)
			}
			acc := infos[0]
			if v, ok := acc.attrs["size"]; !ok || v.Int64() <= 0 {
				t.Errorf("accepted line size = %v, want > 0", v)
			}
			if v := acc.attrs["local_count"]; v.Int64() != int64(len(tt.recipients)) {
				t.Errorf("accepted line local_count = %v, want %d", v, len(tt.recipients))
			}
			if v := acc.attrs["envelope_ids"]; v.Kind() != slog.KindAny || fmt.Sprint(v.Any()) == "[]" {
				t.Errorf("accepted line envelope_ids = %v, want the envelope ids", v)
			}
			if tt.submission {
				if v := acc.attrs["user_id"]; v.String() != ids["alice"] {
					t.Errorf("accepted line user_id = %q, want %q", v.String(), ids["alice"])
				}
			}
			// SPF ran for mail from another server, through the table, and its
			// result is DEBUG. It does not run for an authenticated submission.
			var spf []capturedRecord
			for _, r := range recs {
				if r.msg == "smtp: SPF result" {
					spf = append(spf, r)
				}
			}
			if tt.submission {
				if len(spf) != 0 {
					t.Errorf("smtp: SPF result records = %v, want none on submission", spf)
				}
			} else {
				if !dns.asked("remote.invalid") {
					t.Error("SPF did not look up remote.invalid")
				}
				if len(spf) != 1 || spf[0].level != slog.LevelDebug {
					t.Errorf("smtp: SPF result records = %v, want one at DEBUG", spf)
				} else if spf[0].attrs["result"].String() != "pass" {
					t.Errorf("SPF result = %v, want pass", spf[0].attrs["result"])
				}
			}
			if tt.disclaimer {
				if got := testutil.ToFloat64(observability.DisclaimerAppliedTotal) - appliedBefore; got < 1 {
					t.Errorf("disclaimer applied %v times, want the disclaimer path", got)
				}
				if v := acc.attrs["blob_hash"]; v.String() == "" {
					t.Error("accepted line blob_hash empty on the disclaimer path")
				}
			}
			// Demoted, not deleted.
			if debug["smtp: message enqueued"] != 1 {
				t.Errorf("smtp: message enqueued at DEBUG %d times, want 1", debug["smtp: message enqueued"])
			}
			if debug["pipeline: message processed"] != len(tt.recipients) {
				t.Errorf("pipeline: message processed at DEBUG %d times, want %d", debug["pipeline: message processed"], len(tt.recipients))
			}
			if debug["deliver: mail stored"] != len(tt.recipients) {
				t.Errorf("deliver: mail stored at DEBUG %d times, want %d", debug["deliver: mail stored"], len(tt.recipients))
			}
		})
	}
}
