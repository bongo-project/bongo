package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPickRecipients(t *testing.T) {
	list := []string{"a@x.test", "b@x.test", "c@x.test", "d@x.test", "e@x.test"}
	tests := []struct {
		name  string
		rcpts []string
		seq   int64
		k     int
		want  []string
	}{
		{"one starts at seq", list, 2, 1, []string{"c@x.test"}},
		{"three in a row", list, 1, 3, []string{"b@x.test", "c@x.test", "d@x.test"}},
		{"wraps round", list, 4, 3, []string{"e@x.test", "a@x.test", "b@x.test"}},
		{"seq past the list", list, 7, 2, []string{"c@x.test", "d@x.test"}},
		{"all of them", list, 3, 5, []string{"d@x.test", "e@x.test", "a@x.test", "b@x.test", "c@x.test"}},
		{"repeats collapse", []string{"a@x.test", "A@x.test", "b@x.test"}, 0, 2, []string{"a@x.test", "b@x.test"}},
		{"more than there are", list, 0, 6, nil},
		{"repeats leave too few", []string{"a@x.test", "A@x.test"}, 0, 2, nil},
		{"zero", list, 0, 0, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := pickRecipients(tc.rcpts, tc.seq, tc.k)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("pickRecipients = %v, want %v", got, tc.want)
			}
			seen := map[string]bool{}
			for _, a := range got {
				if seen[strings.ToLower(a)] {
					t.Errorf("%s twice in %v", a, got)
				}
				seen[strings.ToLower(a)] = true
			}
		})
	}
}

func TestValidateRcptsPerMessage(t *testing.T) {
	base := func() Config {
		return Config{
			Targets: []string{"127.0.0.1:25"}, Senders: []string{"a@" + testDomain},
			Recipients: []string{"b@" + testDomain, "c@" + testDomain, "C@" + testDomain},
			SMTP:       smtpConfig{Rate: 1, Duration: time.Second, Workers: 1, Timeout: time.Second, Summary: "s.json", RcptsPerMessage: 1},
		}
	}
	tests := []struct {
		name string
		k    int
		want string // empty means accepted
	}{
		{"one", 1, ""},
		{"zero value means one", 0, ""},
		{"as many as distinct", 2, ""},
		{"more than distinct", 3, "more than the 2 distinct"},
		{"negative", -1, "at least 1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			cfg.SMTP.RcptsPerMessage = tc.k
			_, err := validateSMTP(cfg)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestRcptsPerMessageFlagRefusesZero(t *testing.T) {
	for _, v := range []string{"0", "-2", "x"} {
		var cfg Config
		fs := newFlagSet("smtp", &cfg, &strings.Builder{})
		if err := fs.Parse([]string{"--rcpts-per-message", v}); err == nil {
			t.Errorf("--rcpts-per-message %s was accepted", v)
		}
	}
	var cfg Config
	fs := newFlagSet("smtp", &cfg, &strings.Builder{})
	if err := fs.Parse(nil); err != nil || cfg.SMTP.RcptsPerMessage != 1 {
		t.Errorf("default = %d, %v; want 1", cfg.SMTP.RcptsPerMessage, err)
	}
}

// The generator sends K RCPT commands for each message, to K distinct
// addresses, and the server sees exactly those.
func TestSMTPSendsKRecipients(t *testing.T) {
	ts := newTestServer(t)
	cfg := testConfig(t, ts.addr, "ok", smtpConfig{Rate: 20, Duration: time.Second, Workers: 1, RcptsPerMessage: 3})
	cfg.Recipients = []string{"ok1@" + testDomain, "ok2@" + testDomain, "ok3@" + testDomain, "ok4@" + testDomain}
	sum := runTest(t, cfg, looseOpts())
	if sum.Counts.OK == 0 {
		t.Fatalf("nothing accepted: %+v", sum.Counts)
	}
	msgs := ts.received()
	if int64(len(msgs)) != sum.Counts.OK {
		t.Fatalf("server saw %d messages, summary says %d accepted", len(msgs), sum.Counts.OK)
	}
	for _, m := range msgs {
		if len(m.rcpts) != 3 {
			t.Fatalf("RCPT commands = %v, want 3", m.rcpts)
		}
		seen := map[string]bool{}
		for _, a := range m.rcpts {
			if seen[a] {
				t.Fatalf("recipient %s repeated in %v", a, m.rcpts)
			}
			seen[a] = true
		}
	}
}
