package deliver

import (
	"context"
	"strings"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// prefixOf is the synthetic command prefix of a key, or the key's first three
// path segments for an ordinary write. It keeps the assertions on what was
// written, not only on how many commands there were.
func prefixOf(key string) string {
	if strings.HasPrefix(key, "/__") {
		if i := strings.Index(key[3:], "__/"); i >= 0 {
			return key[:3+i+3]
		}
	}
	return key
}

// TestRaftWritesPerDelivery pins the number of Raft log entries one accepted
// message costs on the delivery path. The figure is the one the load
// benchmark reports as writes per message; a write added to the path fails
// here instead of showing up only in a benchmark.
func TestRaftWritesPerDelivery(t *testing.T) {
	const deliver = "/__mailbox_deliver__/"
	tests := []struct {
		name  string
		rcpts []string
		env   *bongov1.QueueEnvelope
		// forward turns on account-level forwarding for alice without a copy.
		forwardNoCopy bool
		vacation      bool
		want          []string // command prefixes, in order
	}{
		{
			name:  "one recipient",
			rcpts: []string{"alice@example.com"},
			want:  []string{deliver},
		},
		{
			name:  "three distinct recipients",
			rcpts: []string{"alice@example.com", "carol@example.com", "dave@example.com"},
			want:  []string{deliver, deliver, deliver},
		},
		{
			name:  "one recipient and two copy mailboxes",
			rcpts: []string{"alice@example.com"},
			env:   &bongov1.QueueEnvelope{CopyMailboxes: []string{"Backup", "Archive"}},
			want:  []string{deliver, deliver, deliver},
		},
		{
			name:  "delete with one copy",
			rcpts: []string{"alice@example.com"},
			env:   &bongov1.QueueEnvelope{DiscardNormal: true, CopyMailboxes: []string{"Backup"}},
			want:  []string{deliver},
		},
		{
			name:          "forward without a kept copy",
			rcpts:         []string{"alice@example.com"},
			forwardNoCopy: true,
			want:          nil,
		},
		{
			name:     "vacation reply",
			rcpts:    []string{"alice@example.com"},
			vacation: true,
			want:     []string{deliver, "/user/user-alice/vacation/sent/"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newVacHarness(t)
			h.proc.SetForwardTargets(allowAllTargets{})
			h.prefs.prefs["user-alice"].VacationEnabled = tc.vacation
			if tc.forwardNoCopy {
				h.prefs.prefs["user-alice"].ForwardAddress = "away@example.net"
				h.prefs.prefs["user-alice"].ForwardKeepCopy = false
			}
			h.proc.resolver.(*mockResolver).mapping["dave@example.com"] = "user-dave"

			env := tc.env
			if env == nil {
				env = &bongov1.QueueEnvelope{}
			}
			env.Id = "env-" + strings.ReplaceAll(tc.name, " ", "-")
			env.Sender = "bob@example.net"
			env.SpfResult = "pass"
			env.Recipients = tc.rcpts
			env.ReceivedAt = h.now.Unix()
			env.BlobHash = "h"
			raw := "From: bob@example.net\r\nTo: " + strings.Join(tc.rcpts, ", ") +
				"\r\nSubject: Lunch?\r\nMessage-ID: <orig-1@example.net>\r\nDate: Mon, 01 Jan 2024 12:00:00 +0000\r\n\r\nHello\r\n"
			if _, err := h.proc.Process(context.Background(), env, strings.NewReader(raw)); err != nil {
				t.Fatalf("Process: %v", err)
			}

			h.applier.mu.Lock()
			defer h.applier.mu.Unlock()
			var got []string
			for _, c := range h.applier.commands {
				k := string(c.Key)
				if strings.Contains(k, "/vacation/sent/") {
					k = k[:strings.Index(k, "/vacation/sent/")+len("/vacation/sent/")]
				} else {
					k = prefixOf(k)
				}
				got = append(got, k)
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("raft commands = %v, want %v", got, tc.want)
			}
		})
	}
}
