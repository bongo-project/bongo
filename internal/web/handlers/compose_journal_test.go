package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/journal"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

type failingJournaler struct{ calls int }

func (f *failingJournaler) Journal(context.Context, journal.Message) error {
	f.calls++
	return errors.New("journal account missing: secret detail")
}

// wireRealJournaler gives the handler a real journaler that copies example.com
// mail to the local account u-jrnl.
func wireRealJournaler(t *testing.T, env *composeSendAsEnv) {
	t.Helper()
	env.addLocalUser(t, "u-jrnl", "journal@example.com")
	js := store.NewJournalStore(env.ps, env.applier)
	if err := js.Put("example.com", &bongov1.JournalSetting{Enabled: true, Address: "journal@example.com", UserId: "u-jrnl"}, "admin"); err != nil {
		t.Fatal(err)
	}
	env.handler.SetJournaler(journal.New(journal.Deps{
		Settings: js.Get,
		Resolver: store.NewRecipientResolver(env.addresses, env.ps, env.meta.System),
		UserDomain: func(id string) (string, bool, error) {
			return store.UserPrimaryDomain(env.ps, id)
		},
		Blobs: env.blobs, Applier: env.applier, Pebble: env.ps, Queue: env.qs,
	}))
}

func TestComposeJournalFailureSendsNothing(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	j := &failingJournaler{}
	env.handler.SetJournaler(j)

	w := postSendForm(env, uid, email, sendID(), idemFields("hello"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: %s", w.Code, w.Body.String())
	}
	if j.calls != 1 {
		t.Errorf("journaler called %d times", j.calls)
	}
	body := strings.ToLower(w.Body.String())
	if strings.Contains(body, "journal") || strings.Contains(body, "secret") {
		t.Errorf("the error reveals journaling: %q", w.Body.String())
	}
	if n := len(env.spool.envelopes()); n != 0 {
		t.Errorf("spool holds %d envelopes", n)
	}
	if p, _ := env.qs.ListPending(50); len(p) != 0 {
		t.Errorf("queue holds %d entries", len(p))
	}
	if sent, _ := env.mailboxes.ListMessages(uid, "Sent"); len(sent) != 0 {
		t.Errorf("Sent holds %d messages", len(sent))
	}
}

func TestComposeJournalIncludesBccAndWritesOneReport(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	wireRealJournaler(t, env)
	fields := idemFields("hello")
	fields.Set("bcc", "hidden@external.example")
	w := postSendForm(env, uid, email, sendID(), fields)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	msgs, _ := env.mailboxes.ListMessages("u-jrnl", "INBOX")
	if len(msgs) != 1 {
		t.Fatalf("journal account holds %d messages, want 1", len(msgs))
	}
	data, err := env.ps.Get([]byte("/user/u-jrnl/mail/" + msgs[0].MailGuid))
	if err != nil {
		t.Fatal(err)
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	full, err := store.RawMessageBytes(env.blobs, &meta)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Sender: alice@example.com", "  bob@example.com", "  carol@example.com", "  ext@external.example", "  hidden@external.example", "Direction: outbound"} {
		if !strings.Contains(string(full), want) {
			t.Errorf("report lacks %q:\n%s", want, full)
		}
	}
	// The embedded original never names the Bcc recipient.
	if strings.Count(string(full), "hidden@external.example") != 1 {
		t.Errorf("the Bcc address must appear only in the report text")
	}
}

func TestComposeJournalRetryWritesOneReport(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	wireRealJournaler(t, env)
	id := sendID()
	env.spool.failOn = 2

	if w := postSendForm(env, uid, email, id, idemFields("hello")); w.Code != http.StatusInternalServerError {
		t.Fatalf("first attempt status=%d want 500: %s", w.Code, w.Body.String())
	}
	if w := postSendForm(env, uid, email, id, idemFields("hello")); w.Code != http.StatusSeeOther {
		t.Fatalf("retry status=%d want 303: %s", w.Code, w.Body.String())
	}
	if w := postSendForm(env, uid, email, id, idemFields("hello")); w.Code != http.StatusSeeOther {
		t.Fatalf("replay status=%d want 303", w.Code)
	}
	if msgs, _ := env.mailboxes.ListMessages("u-jrnl", "INBOX"); len(msgs) != 1 {
		t.Fatalf("journal account holds %d reports after a retry and a replay, want 1", len(msgs))
	}
}

func TestComposeNoJournalerSendsAsBefore(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	if w := postSendForm(env, uid, email, sendID(), idemFields("hello")); w.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func TestDeliverGeneratedJournalFailureReachesNobody(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	env.handler.SetJournaler(&failingJournaler{})
	raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: invite\r\nMessage-ID: <g@example.com>\r\n\r\nhi\r\n")
	notReached, err := env.handler.DeliverGenerated(uid, email, email, []string{"bob@example.com", "ext@external.example"}, raw)
	if err == nil || len(notReached) != 2 {
		t.Fatalf("notReached=%v err=%v, want both recipients not reached", notReached, err)
	}
	if n := len(env.spool.envelopes()); n != 0 {
		t.Errorf("spool holds %d envelopes", n)
	}
	if p, _ := env.qs.ListPending(50); len(p) != 0 {
		t.Errorf("queue holds %d entries", len(p))
	}
}

func TestDeliverGeneratedJournalsOnce(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	wireRealJournaler(t, env)
	raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: invite\r\nMessage-ID: <g@example.com>\r\n\r\nhi\r\n")
	if _, err := env.handler.DeliverGenerated(uid, email, email, []string{"bob@example.com", "ext@external.example"}, raw); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := env.mailboxes.ListMessages("u-jrnl", "INBOX"); len(msgs) != 1 {
		t.Fatalf("journal account holds %d reports, want 1", len(msgs))
	}
}

func TestDeliverNoticeIsNotJournaled(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	wireRealJournaler(t, env)
	raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: reminder\r\nMessage-ID: <n@example.com>\r\n\r\nhi\r\n")
	if _, err := env.handler.DeliverNotice(uid, email, email, []string{"bob@example.com", "ext@external.example"}, raw); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := env.mailboxes.ListMessages("u-jrnl", "INBOX"); len(msgs) != 0 {
		t.Fatalf("journal account holds %d reports for a notice, want 0", len(msgs))
	}
	if n := len(env.spool.envelopes()); n != 1 {
		t.Errorf("spool holds %d envelopes, want 1", n)
	}
}

func TestDeliverNoticeSurvivesJournalFailure(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	env.handler.SetJournaler(&failingJournaler{})
	raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: reminder\r\nMessage-ID: <n@example.com>\r\n\r\nhi\r\n")
	notReached, err := env.handler.DeliverNotice(uid, email, email, []string{"bob@example.com"}, raw)
	if err != nil || len(notReached) != 0 {
		t.Fatalf("notReached=%v err=%v, want the notice delivered", notReached, err)
	}
}
