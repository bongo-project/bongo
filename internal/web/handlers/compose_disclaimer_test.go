package handlers

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const discMarker = "DISCLAIMER-LINE-ONE"

// enableDisclaimer stores example.com's disclaimer and wires the planner.
func enableDisclaimer(t *testing.T, env *composeSendAsEnv, allRecipients bool) *store.DisclaimerStore {
	t.Helper()
	ds := store.NewDisclaimerStore(env.ps, env.applier)
	if err := ds.Put("example.com", &bongov1.DomainDisclaimer{Enabled: true, Text: discMarker, AllRecipients: allRecipients}, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ps.Get(store.DisclaimerKey("example.com")); err != nil {
		t.Fatalf("disclaimer key not stored: %v", err)
	}
	env.handler.SetDisclaimers(&store.DisclaimerPlanner{Policies: ds, Pebble: env.ps})
	return ds
}

func discFields(to, bcc string) url.Values {
	return url.Values{"to": {to}, "bcc": {bcc}, "subject": {"s"}, "body": {"hello there"}}
}

func queuedRaw(t *testing.T, env *composeSendAsEnv) string {
	t.Helper()
	pending, _ := env.qs.ListPending(50)
	if len(pending) != 1 {
		t.Fatalf("pending=%d want 1", len(pending))
	}
	return blobText(t, env, pending[0].BlobHash)
}

func TestComposeDisclaimerExternalOnlySplitsCopies(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	enableDisclaimer(t, env, false)
	w := postSendForm(env, uid, email, sendID(), discFields("bob@example.com, ext@external.example", ""))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status=%d: %s", w.Code, w.Body.String())
	}
	relay := queuedRaw(t, env)
	local := blobText(t, env, envelopeFor(t, env, "bob@example.com").BlobHash)
	sent := sentRaw(t, env, uid)
	if !strings.Contains(relay, discMarker) || !strings.Contains(relay, "X-Bongo-Disclaimer: example.com") {
		t.Errorf("relay copy lacks the disclaimer:\n%s", relay)
	}
	if strings.Contains(local, discMarker) || strings.Contains(local, "X-Bongo-Disclaimer") {
		t.Errorf("local copy must stay as written:\n%s", local)
	}
	if !strings.Contains(sent, discMarker) {
		t.Errorf("Sent copy must record what left the server:\n%s", sent)
	}
}

func TestComposeDisclaimerAllRecipients(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	enableDisclaimer(t, env, true)
	w := postSendForm(env, uid, email, sendID(), discFields("bob@example.com, ext@external.example", ""))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status=%d: %s", w.Code, w.Body.String())
	}
	for name, raw := range map[string]string{
		"relay": queuedRaw(t, env),
		"local": blobText(t, env, envelopeFor(t, env, "bob@example.com").BlobHash),
		"sent":  sentRaw(t, env, uid),
	} {
		if !strings.Contains(raw, discMarker) {
			t.Errorf("%s copy lacks the disclaimer", name)
		}
	}
}

func TestComposeDisclaimerLocalOnlyUnchanged(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	enableDisclaimer(t, env, false)
	w := postSendForm(env, uid, email, sendID(), discFields("bob@example.com", ""))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status=%d: %s", w.Code, w.Body.String())
	}
	local := envelopeFor(t, env, "bob@example.com").BlobHash
	if strings.Contains(blobText(t, env, local), discMarker) || strings.Contains(sentRaw(t, env, uid), discMarker) {
		t.Fatal("a message with no external recipient must not change")
	}
	msgs, _ := env.mailboxes.ListMessages(uid, "Sent")
	meta := env.handler.loadMailMeta(uid, msgs[0].MailGuid)
	if meta.RawMessage.Hash != local {
		t.Errorf("Sent blob %s and local blob %s should be one", meta.RawMessage.Hash, local)
	}
}

func TestComposeDisclaimerBccVariant(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	enableDisclaimer(t, env, false)
	w := postSendForm(env, uid, email, sendID(), discFields("bob@example.com", "hidden@external.example"))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status=%d: %s", w.Code, w.Body.String())
	}
	relay := queuedRaw(t, env)
	if !strings.Contains(relay, discMarker) || hasBccHeader(relay) {
		t.Errorf("relay copy: disclaimer and no Bcc expected:\n%s", relay)
	}
	sent := sentRaw(t, env, uid)
	if !strings.Contains(sent, discMarker) || !hasBccHeader(sent) {
		t.Errorf("Sent copy needs the disclaimer and the Bcc header:\n%s", sent)
	}
	if local := blobText(t, env, envelopeFor(t, env, "bob@example.com").BlobHash); strings.Contains(local, discMarker) || hasBccHeader(local) {
		t.Errorf("local copy:\n%s", local)
	}
}

func TestComposeDisclaimerReadErrorRefusesSend(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	enableDisclaimer(t, env, false)
	// A value that is not a protobuf makes the read fail.
	if err := env.applier.ApplyCommand(&bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: store.DisclaimerKey("example.com"), Value: []byte{0xff, 0xff, 0xff}}, 0); err != nil {
		t.Fatal(err)
	}
	w := postSendForm(env, uid, email, sendID(), discFields("bob@example.com, ext@external.example", ""))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d, want 500", w.Code)
	}
	if n := len(env.spool.envelopes()); n != 0 {
		t.Errorf("spool envelopes = %d", n)
	}
	if pending, _ := env.qs.ListPending(10); len(pending) != 0 {
		t.Errorf("queue entries = %d", len(pending))
	}
	if sent, _ := env.mailboxes.ListMessages(uid, "Sent"); len(sent) != 0 {
		t.Errorf("Sent copies = %d", len(sent))
	}
}

func TestComposeDisclaimerEditedBetweenRetries(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	ds := enableDisclaimer(t, env, false)
	id := sendID()
	fields := discFields("bob@example.com, ext@external.example", "")
	if w := postSendForm(env, uid, email, id, fields); w.Code != http.StatusSeeOther {
		t.Fatalf("first send: %d %s", w.Code, w.Body.String())
	}
	if err := ds.Put("example.com", &bongov1.DomainDisclaimer{Enabled: true, Text: "EDITED-TEXT"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if w := postSendForm(env, uid, email, id, fields); w.Code != http.StatusSeeOther {
		t.Fatalf("retry after the admin edit: %d %s", w.Code, w.Body.String())
	}
}

func TestComposeDisclaimerNoPlannerNoChange(t *testing.T) {
	env, uid, email := newPipelineEnv(t)
	w := postSendForm(env, uid, email, sendID(), discFields("ext@external.example", ""))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status=%d", w.Code)
	}
	if strings.Contains(queuedRaw(t, env), "X-Bongo-Disclaimer") {
		t.Fatal("no disclaimer configured")
	}
}
