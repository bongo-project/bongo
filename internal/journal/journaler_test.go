package journal

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// applier applies commands to Pebble the way the FSM does for the families a
// journal write uses. Mailbox deliveries must go through
// IsMailboxSyntheticCommand, or they would be stored as a literal key and a
// negative assertion would pass for the wrong reason.
type applier struct {
	mu   sync.Mutex
	ps   *store.PebbleStore
	fail error
}

func (a *applier) ApplyCommand(cmd *bongov1.RaftCommand, _ time.Duration) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail != nil {
		return a.fail
	}
	if cmd.Op == bongov1.Op_OP_PUT && store.IsMailboxSyntheticCommand(cmd.Key) {
		_, err := store.ApplyMailboxCommand(a.ps, cmd)
		return err
	}
	if cmd.Op == bongov1.Op_OP_DELETE {
		return a.ps.Delete(cmd.Key)
	}
	return a.ps.Set(cmd.Key, cmd.Value)
}

type fakeQueue struct {
	mu   sync.Mutex
	msgs map[string]*bongov1.OutboundMessage
	fail error
}

func (q *fakeQueue) Enqueue(m *bongov1.OutboundMessage) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.fail != nil {
		return q.fail
	}
	if q.msgs == nil {
		q.msgs = map[string]*bongov1.OutboundMessage{}
	}
	q.msgs[m.Id] = m
	return nil
}

func (q *fakeQueue) Get(id string) (*bongov1.OutboundMessage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if m, ok := q.msgs[id]; ok {
		return m, nil
	}
	return nil, errors.New("not found")
}

type resolverMap map[string]string

func (r resolverMap) ResolveRecipient(a string) (string, error) {
	if id, ok := r[strings.ToLower(a)]; ok {
		return id, nil
	}
	return "", errors.New("not local")
}

type env struct {
	ps       *store.PebbleStore
	blobs    *store.BlobStore
	app      *applier
	queue    *fakeQueue
	j        *Journaler
	settings map[string]*bongov1.JournalSetting
	reads    map[string]int
	users    map[string]string // user id -> primary domain
	logs     *bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ps, err := store.NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	blobs, err := store.NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{
		ps: ps, blobs: blobs, app: &applier{ps: ps}, queue: &fakeQueue{},
		settings: map[string]*bongov1.JournalSetting{}, reads: map[string]int{},
		users: map[string]string{"alice": "a.example", "bob": "a.example", "carol": "b.example", "jA": "a.example"},
		logs:  &bytes.Buffer{},
	}
	e.j = New(Deps{
		Settings: func(d string) (*bongov1.JournalSetting, error) {
			e.reads[d]++
			return e.settings[d], nil
		},
		Resolver: resolverMap{
			"alice@a.example": "alice", "bob@a.example": "bob", "bob@alias.example": "bob",
			"carol@b.example": "carol", "journal@a.example": "jA",
		},
		UserDomain: func(id string) (string, bool, error) {
			d, ok := e.users[id]
			return d, ok, nil
		},
		Blobs: blobs, Applier: e.app, Pebble: ps, Queue: e.queue,
		Logger: slog.New(slog.NewTextHandler(e.logs, nil)),
		Now:    func() time.Time { return time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC) },
	})
	return e
}

func (e *env) put(t *testing.T, raw string) string {
	t.Helper()
	h, err := e.blobs.Put([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

const sample = "From: alice@a.example\r\nTo: bob@a.example\r\nSubject: Quarterly plan\r\nMessage-ID: <q@a.example>\r\n\r\nHello\r\n"

// journalMessages returns the journal account's stored messages.
func (e *env) journalMessages(t *testing.T, user string) []*bongov1.MailMeta {
	t.Helper()
	iter, err := e.ps.PrefixScan([]byte("/user/" + user + "/mail/"))
	if err != nil {
		t.Fatal(err)
	}
	defer iter.Close()
	var out []*bongov1.MailMeta
	for iter.Next() {
		v, _ := iter.Value()
		var m bongov1.MailMeta
		if err := proto.Unmarshal(v, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, &m)
	}
	return out
}

func TestJournalLocalSharesTheOriginalBlob(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	orig := e.put(t, sample)

	err := e.j.Journal(context.Background(), Message{
		EnvelopeSender: "alice@a.example", AuthUserID: "alice",
		Local: []string{"bob@a.example"}, External: []string{"bcc@out.example"},
		Groups: []string{"team@a.example"}, BlobHash: orig,
	})
	if err != nil {
		t.Fatalf("Journal: %v", err)
	}
	msgs := e.journalMessages(t, "jA")
	// The mail key must exist: a literal-key store would leave none.
	if len(msgs) != 1 {
		t.Fatalf("journal account holds %d messages, want 1", len(msgs))
	}
	m := msgs[0]
	if len(m.Attachments) != 1 || m.Attachments[0].Hash != orig {
		t.Fatalf("attachment %v, want the original blob %s", m.Attachments, orig)
	}
	full, err := store.RawMessageBytes(e.blobs, m)
	if err != nil {
		t.Fatalf("RawMessageBytes: %v", err)
	}
	if int64(len(full)) != m.RawMessage.Size {
		t.Errorf("size %d, meta says %d", len(full), m.RawMessage.Size)
	}
	// Reproduce the report independently: prefix + original + suffix.
	rep, err := mail.ReadMessage(bytes.NewReader(full))
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ := mime.ParseMediaType(rep.Header.Get("Content-Type"))
	mr := multipart.NewReader(rep.Body, params["boundary"])
	p1, _ := mr.NextRawPart()
	text, _ := io.ReadAll(p1)
	for _, want := range []string{"Sender: alice@a.example", "  bob@a.example", "  bcc@out.example", "  team@a.example", "<q@a.example>", "Direction: outbound"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("report text lacks %q:\n%s", want, text)
		}
	}
	p2, _ := mr.NextRawPart()
	got, _ := io.ReadAll(p2)
	if string(got) != sample {
		t.Errorf("embedded message differs from the original: %q", got)
	}
	if rep.Header.Get("Subject") != "Journal report: Quarterly plan" {
		t.Errorf("subject %q", rep.Header.Get("Subject"))
	}
	if e.reads["a.example"] != 1 {
		t.Errorf("setting read %d times, want once per call", e.reads["a.example"])
	}
}

func TestJournalWithinDomainIsOneReport(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	err := e.j.Journal(context.Background(), Message{
		EnvelopeSender: "alice@a.example", AuthUserID: "alice",
		Local: []string{"bob@a.example", "alice@a.example"}, BlobHash: e.put(t, sample),
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(e.journalMessages(t, "jA")); n != 1 {
		t.Fatalf("%d reports, want 1", n)
	}
}

func TestJournalNothingToDo(t *testing.T) {
	e := newEnv(t)
	orig := e.put(t, sample)
	// No setting at all.
	if err := e.j.Journal(context.Background(), Message{AuthUserID: "alice", Local: []string{"bob@a.example"}, BlobHash: orig}); err != nil {
		t.Fatal(err)
	}
	// A nil journaler is off.
	var nilJ *Journaler
	if err := nilJ.Journal(context.Background(), Message{}); err != nil {
		t.Fatal(err)
	}
	if n := len(e.journalMessages(t, "jA")); n != 0 {
		t.Fatalf("%d reports without a setting", n)
	}
}

func TestJournalMailToOrFromJournalAccountIsNotJournaled(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	orig := e.put(t, sample)
	ctx := context.Background()
	if err := e.j.Journal(ctx, Message{AuthUserID: "alice", Local: []string{"journal@a.example"}, BlobHash: orig}); err != nil {
		t.Fatal(err)
	}
	// From the journal account, with a forged-looking envelope: decided by id.
	if err := e.j.Journal(ctx, Message{EnvelopeSender: "x@y.example", AuthUserID: "jA", Local: []string{"bob@a.example"}, BlobHash: orig}); err != nil {
		t.Fatal(err)
	}
	if n := len(e.journalMessages(t, "jA")); n != 0 {
		t.Fatalf("%d reports, want none", n)
	}
	// A forged MAIL FROM equal to the journal address from outside is journaled.
	if err := e.j.Journal(ctx, Message{EnvelopeSender: "journal@a.example", Local: []string{"bob@a.example"}, BlobHash: orig}); err != nil {
		t.Fatal(err)
	}
	if n := len(e.journalMessages(t, "jA")); n != 1 {
		t.Fatalf("%d reports for a forged sender, want 1", n)
	}
}

func TestJournalMissingAccountIsAnError(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "gone"}
	err := e.j.Journal(context.Background(), Message{Local: []string{"bob@a.example"}, BlobHash: e.put(t, sample)})
	if !errors.Is(err, ErrAccountMissing) {
		t.Fatalf("err = %v, want ErrAccountMissing", err)
	}
	if !strings.Contains(e.logs.String(), "journal: journal account missing") || !strings.Contains(e.logs.String(), "level=ERROR") {
		t.Fatalf("no ERROR log naming the missing account:\n%s", e.logs)
	}
}

func TestJournalWriteFailures(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	e.settings["b.example"] = &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
	orig := e.put(t, sample)

	e.app.fail = errors.New("raft down")
	err := e.j.Journal(context.Background(), Message{Local: []string{"bob@a.example"}, BlobHash: orig})
	if err == nil {
		t.Fatal("a failed local write must be an error")
	}
	e.app.fail = nil

	e.queue.fail = errors.New("queue down")
	err = e.j.Journal(context.Background(), Message{Local: []string{"carol@b.example"}, BlobHash: orig})
	if err == nil {
		t.Fatal("a failed queue write must be an error")
	}

	// A missing original blob is an error too.
	err = e.j.Journal(context.Background(), Message{Local: []string{"bob@a.example"}, BlobHash: strings.Repeat("0", 64)})
	if err == nil {
		t.Fatal("a missing original must be an error")
	}
}

func TestJournalExternalSharesOriginalThroughLayout(t *testing.T) {
	e := newEnv(t)
	e.settings["b.example"] = &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
	orig := e.put(t, sample)
	err := e.j.Journal(context.Background(), Message{EnvelopeSender: "x@out.example", Local: []string{"carol@b.example"}, BlobHash: orig})
	if err != nil {
		t.Fatal(err)
	}
	if len(e.queue.msgs) != 1 {
		t.Fatalf("%d queue entries, want 1", len(e.queue.msgs))
	}
	for _, m := range e.queue.msgs {
		if m.SenderEmail != "" || m.SenderId != "" {
			t.Errorf("reverse-path %q / %q, want the null sender", m.SenderEmail, m.SenderId)
		}
		if len(m.Recipients) != 1 || m.Recipients[0] != "archive@vendor.example" {
			t.Errorf("recipients %v", m.Recipients)
		}
		if len(m.Attachments) != 1 || m.Attachments[0].Hash != orig {
			t.Errorf("attachments %v", m.Attachments)
		}
		full, err := store.RawMessageBytes(e.blobs, &bongov1.MailMeta{
			RawMessage: &bongov1.BlobRef{Hash: m.BlobHash}, Attachments: m.Attachments, Layout: m.Layout,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(full, []byte(sample)) || !bytes.HasPrefix(full, []byte("From: postmaster@b.example\r\n")) {
			t.Errorf("external report is not the expected message:\n%s", full)
		}
	}
}

func TestJournalExternalBinaryFallsBackToBase64(t *testing.T) {
	e := newEnv(t)
	e.settings["b.example"] = &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
	binary := "Subject: bin\r\n\r\n" + strings.Repeat("z", 2000) + "\r\n"
	orig := e.put(t, binary)
	if err := e.j.Journal(context.Background(), Message{Local: []string{"carol@b.example"}, BlobHash: orig}); err != nil {
		t.Fatal(err)
	}
	for _, m := range e.queue.msgs {
		if len(m.Layout) != 0 {
			t.Error("binary fallback must be a whole new blob")
		}
		rc, err := e.blobs.Get(m.BlobHash)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(rc)
		rc.Close()
		rep, err := mail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		_, params, _ := mime.ParseMediaType(rep.Header.Get("Content-Type"))
		mr := multipart.NewReader(rep.Body, params["boundary"])
		_, _ = mr.NextRawPart()
		p2, err := mr.NextRawPart()
		if err != nil {
			t.Fatal(err)
		}
		if ct := p2.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/octet-stream") || p2.Header.Get("Content-Transfer-Encoding") != "base64" {
			t.Errorf("part headers: %q %q", ct, p2.Header.Get("Content-Transfer-Encoding"))
		}
		enc, _ := io.ReadAll(p2)
		dec, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(enc), "\r\n", ""))
		if err != nil || string(dec) != binary {
			t.Errorf("decoded copy differs: %v", err)
		}
	}
}

func TestJournalLocalBinaryKeepsMessagePart(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	raw := "Subject: bin\r\n\r\nline\x00with nul\r\n"
	if err := e.j.Journal(context.Background(), Message{Local: []string{"bob@a.example"}, BlobHash: e.put(t, raw)}); err != nil {
		t.Fatal(err)
	}
	msgs := e.journalMessages(t, "jA")
	if len(msgs) != 1 {
		t.Fatalf("%d messages", len(msgs))
	}
	full, err := store.RawMessageBytes(e.blobs, msgs[0])
	if err != nil || !bytes.Contains(full, []byte("Content-Transfer-Encoding: binary\r\n")) || !bytes.Contains(full, []byte(raw)) {
		t.Fatalf("local binary report wrong: %v\n%q", err, full)
	}
}

func TestJournalRetryWritesOneReport(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	e.settings["b.example"] = &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
	orig := e.put(t, sample)
	done := map[string]bool{}
	m := Message{
		AuthUserID: "alice", Local: []string{"bob@a.example", "carol@b.example"}, BlobHash: orig,
		ID: func(d string) string {
			return map[string]string{"a.example": "00000000-0000-0000-0000-00000000000a", "b.example": "00000000-0000-0000-0000-00000000000b"}[d]
		},
		Done: func(d string) (bool, error) { return done[d], nil },
		Mark: func(d string) error { done[d] = true; return nil },
	}
	// First attempt: the queue fails, so the b.example report is not marked.
	e.queue.fail = errors.New("queue down")
	if err := e.j.Journal(context.Background(), m); err == nil {
		t.Fatal("want an error")
	}
	if !done["a.example"] || done["b.example"] {
		t.Fatalf("marks %v", done)
	}
	e.queue.fail = nil
	if err := e.j.Journal(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	// A third attempt after a crash between write and mark: still one report.
	delete(done, "a.example")
	if err := e.j.Journal(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if n := len(e.journalMessages(t, "jA")); n != 1 {
		t.Fatalf("%d local reports after retries, want 1", n)
	}
	if len(e.queue.msgs) != 1 {
		t.Fatalf("%d queued reports after retries, want 1", len(e.queue.msgs))
	}
}

func TestJournalAliasDomainRecipientMapsToPrimaryDomain(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	if err := e.j.Journal(context.Background(), Message{Local: []string{"bob@alias.example"}, BlobHash: e.put(t, sample)}); err != nil {
		t.Fatal(err)
	}
	msgs := e.journalMessages(t, "jA")
	if len(msgs) != 1 {
		t.Fatalf("%d reports, want 1", len(msgs))
	}
}

func TestJournalContextCancelled(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.j.Journal(ctx, Message{}); err == nil {
		t.Fatal("cancelled context must fail")
	}
}

type errResolver struct{ err error }

func (r errResolver) ResolveRecipient(string) (string, error) { return "", r.err }

func TestJournalResolverStoreErrorFailsTheCall(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"store failure", fmt.Errorf("resolve recipient: reading: %w", errors.New("pebble: closed")), true},
		{"not local", errors.New("resolve recipient: x: not a local address"), false},
		{"unavailable", fmt.Errorf("x: %w", store.ErrRecipientUnavailable), false},
		{"group", &store.GroupRecipientError{Email: "g@a.example", GroupID: "g"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
			e.j.d.Resolver = errResolver{tc.err}
			err := e.j.Journal(context.Background(), Message{Local: []string{"bob@a.example"}, BlobHash: e.put(t, sample)})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestJournalGroupsAreScopedPerDomain(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	e.settings["b.example"] = &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
	err := e.j.Journal(context.Background(), Message{
		Local:    []string{"bob@a.example", "carol@b.example"},
		Groups:   []string{"list@a.example", "list@b.example"},
		BlobHash: e.put(t, sample),
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := e.journalMessages(t, "jA")
	if len(msgs) != 1 {
		t.Fatalf("%d reports, want 1", len(msgs))
	}
	full, _ := store.RawMessageBytes(e.blobs, msgs[0])
	if !bytes.Contains(full, []byte("list@a.example")) || bytes.Contains(full, []byte("list@b.example")) {
		t.Errorf("report groups not scoped to its domain:\n%s", full)
	}
}

// A group on an alias domain of D is one of D's groups: it is named in D's
// report even when the sender is outside D. A failed alias read fails the
// call rather than dropping the group.
func TestJournalGroupsOnAliasDomainBelongToTheTarget(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	aliasReads := 0
	e.j.d.AliasOf = func(d string) (string, bool, error) {
		aliasReads++
		if d == "alias.example" {
			return "a.example", true, nil
		}
		return "", false, nil
	}
	msg := Message{
		Local:    []string{"bob@a.example"},
		Groups:   []string{"list@alias.example", "list@b.example", "team@alias.example"},
		BlobHash: e.put(t, sample),
	}
	if err := e.j.Journal(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	msgs := e.journalMessages(t, "jA")
	if len(msgs) != 1 {
		t.Fatalf("%d reports, want 1", len(msgs))
	}
	full, _ := store.RawMessageBytes(e.blobs, msgs[0])
	if !bytes.Contains(full, []byte("list@alias.example")) || !bytes.Contains(full, []byte("team@alias.example")) {
		t.Errorf("alias-domain groups left out of the target's report:\n%s", full)
	}
	if bytes.Contains(full, []byte("list@b.example")) {
		t.Errorf("another domain's group named:\n%s", full)
	}
	if aliasReads > 3 {
		t.Errorf("alias read %d times for three domains", aliasReads)
	}

	e.j.d.AliasOf = func(string) (string, bool, error) { return "", false, errors.New("pebble: closed") }
	if err := e.j.Journal(context.Background(), msg); err == nil {
		t.Error("an alias read failure must fail the call")
	}
}

func TestWrapBase64CloseReleasesEncoder(t *testing.T) {
	exited := make(chan struct{})
	r := wrapBase64(bytes.NewReader(bytes.Repeat([]byte("x"), 1<<20)), func() { close(exited) })
	buf := make([]byte, 10)
	if _, err := r.Read(buf); err != nil {
		t.Fatal(err)
	}
	// The encoder is blocked writing the rest of the 1 MiB into the pipe; only
	// Close can release it.
	select {
	case <-exited:
		t.Fatal("encoder finished before the reader was drained or closed")
	case <-time.After(50 * time.Millisecond):
	}
	_ = r.Close()
	if _, err := io.ReadAll(r); err == nil {
		t.Error("read after close should fail")
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("encoder goroutine still running after Close")
	}
}

// A retry key used before must not leave a different message, or the same one
// to other recipients, without a report.
func TestJournalReusedKeyDoesNotHideAnotherMessage(t *testing.T) {
	for _, local := range []bool{true, false} {
		e := newEnv(t)
		e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
		if local {
			e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
		}
		first := Message{
			AuthUserID: "alice", EnvelopeSender: "alice@a.example", Local: []string{"bob@a.example", "carol@b.example"}, BlobHash: e.put(t, sample),
			ID: func(string) string { return "00000000-0000-0000-0000-00000000000a" },
		}
		reordered, content, rcpt, sender := first, first, first, first
		reordered.Local = []string{"carol@b.example", "bob@a.example"}
		content.BlobHash = e.put(t, sample+"changed\r\n")
		rcpt.External = []string{"rival@out.example"}
		sender.EnvelopeSender = "other@a.example"
		for i, m := range []struct {
			name string
			msg  Message
			want int
		}{
			{"first", first, 1}, {"same again", first, 1}, {"same in another order", reordered, 1},
			{"other content", content, 2}, {"other recipients", rcpt, 3}, {"other sender", sender, 4},
		} {
			if err := e.j.Journal(context.Background(), m.msg); err != nil {
				t.Fatal(err)
			}
			got := len(e.queue.msgs)
			if local {
				got = len(e.journalMessages(t, "jA"))
			}
			if got != m.want {
				t.Errorf("local %v, step %d (%s): %d reports, want %d", local, i, m.name, got, m.want)
			}
		}
	}
}

// An account whose own address is on an alias domain falls under the setting of
// the target domain, as sender and as recipient.
func TestJournalAccountOnAliasDomain(t *testing.T) {
	for name, msg := range map[string]Message{
		"sender":    {AuthUserID: "dave", External: []string{"x@out.example"}},
		"recipient": {Local: []string{"dave@alias.example"}},
	} {
		e := newEnv(t)
		e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
		e.users["dave"] = "alias.example"
		e.j.d.Resolver.(resolverMap)["dave@alias.example"] = "dave"
		e.j.d.AliasOf = func(d string) (string, bool, error) { return "a.example", d == "alias.example", nil }
		msg.BlobHash = e.put(t, sample)
		if err := e.j.Journal(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		if n := len(e.journalMessages(t, "jA")); n != 1 {
			t.Errorf("%s: %d reports, want 1", name, n)
		}
		e.j.d.AliasOf = func(string) (string, bool, error) { return "", false, errors.New("pebble: closed") }
		if err := e.j.Journal(context.Background(), msg); err == nil {
			t.Errorf("%s: a failed alias read did not fail the message", name)
		}
	}
}

// The members of another domain's group are not listed in the sender's journal;
// the group is. A member of the sender's own domain, one addressed directly and
// the members of an own group are.
func TestJournalHidesMembersOfForeignGroups(t *testing.T) {
	e := newEnv(t)
	e.settings["a.example"] = &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	e.settings["b.example"] = &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
	send := func(m Message) string {
		t.Helper()
		before := map[string]bool{}
		for _, r := range e.journalMessages(t, "jA") {
			before[r.Guid] = true
		}
		m.AuthUserID, m.EnvelopeSender, m.BlobHash = "alice", "alice@a.example", e.put(t, sample)
		if err := e.j.Journal(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		for _, r := range e.journalMessages(t, "jA") {
			if !before[r.Guid] {
				full, _ := store.RawMessageBytes(e.blobs, r)
				return string(full)
			}
		}
		t.Fatal("no report in the sender's domain")
		return ""
	}
	foreign := Message{Local: []string{"carol@b.example"}, Groups: []string{"all@b.example"}, GroupMembers: map[string][]string{"all@b.example": {"carol@b.example"}}}
	if got := send(foreign); strings.Contains(got, "carol@b.example") || !strings.Contains(got, "all@b.example") {
		t.Errorf("foreign group: %s", got)
	}
	if len(e.queue.msgs) != 1 {
		t.Errorf("%d reports for the group's own domain, want 1", len(e.queue.msgs))
	}
	direct := foreign
	direct.GroupMembers = nil
	if got := send(direct); !strings.Contains(got, "carol@b.example") {
		t.Errorf("a directly addressed recipient is missing: %s", got)
	}
	both := foreign
	both.Local = []string{"carol@b.example", "bob@a.example"}
	both.Groups = []string{"all@b.example", "own@a.example"}
	both.GroupMembers = map[string][]string{"all@b.example": {"carol@b.example", "bob@a.example"}, "own@a.example": {"Carol@b.example"}}
	if got := send(both); !strings.Contains(got, "carol@b.example") || !strings.Contains(got, "bob@a.example") {
		t.Errorf("own group or own user is missing: %s", got)
	}

	// With the members hidden, the groups tell two reports apart.
	key := func(string) string { return "00000000-0000-0000-0000-00000000000c" }
	n := len(e.journalMessages(t, "jA"))
	for _, g := range []string{"all@b.example", "other@b.example", "other@b.example"} {
		m := Message{AuthUserID: "alice", Local: []string{"carol@b.example"}, Groups: []string{g}, GroupMembers: map[string][]string{g: {"carol@b.example"}}, BlobHash: e.put(t, sample), ID: key}
		if err := e.j.Journal(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(e.journalMessages(t, "jA")) - n; got != 2 {
		t.Errorf("%d reports for two groups under one key, want 2", got)
	}
}
