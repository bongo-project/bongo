package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	bongosmtp "github.com/bongo-project/bongo/internal/smtp"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// tarpitRelay holds every delivery to a tarpit domain until release is closed
// or its context ends, and reports the others.
type tarpitRelay struct {
	release chan struct{}
	others  chan string

	mu         sync.Mutex
	held, most int
}

func (r *tarpitRelay) Deliver(ctx context.Context, _ string, to []string, _ []byte) ([]string, error) {
	if !strings.Contains(strings.ToLower(to[0]), "tarpit") {
		r.others <- to[0]
		return nil, nil
	}
	r.mu.Lock()
	r.held++
	r.most = max(r.most, r.held)
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.held--; r.mu.Unlock() }()
	select {
	case <-r.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *tarpitRelay) wait(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-r.others:
		if got != want {
			t.Fatalf("delivered to %s, want %s", got, want)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("no delivery to %s: slow domains hold the queue", want)
	}
}

func TestSlowDeliveriesDoNotHoldTheQueue(t *testing.T) {
	for name, msg := range map[string]func(i int) *bongov1.OutboundMessage{
		"one sender, many domains": func(i int) *bongov1.OutboundMessage {
			return &bongov1.OutboundMessage{SenderId: "u-mallory", SenderEmail: fmt.Sprintf("alias%d@example.com", i), Recipients: []string{fmt.Sprintf("x@tarpit%d.test", i)}}
		},
		"many senders, one domain": func(i int) *bongov1.OutboundMessage {
			return &bongov1.OutboundMessage{SenderId: fmt.Sprintf("u%d", i), Recipients: []string{"x@Tarpit.test"}}
		},
		"reports without a sender": func(i int) *bongov1.OutboundMessage {
			return &bongov1.OutboundMessage{Recipients: []string{fmt.Sprintf("x@tarpit%d.test", i)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, qs, blobs := newWorkerTestEnv(t, true)
			relay := &tarpitRelay{release: make(chan struct{}), others: make(chan string, 10)}
			w.relay, w.concurrency, w.pollInterval = relay, 5, 10*time.Millisecond
			hash, err := blobs.Put([]byte("From: a@example.com\r\n\r\nHi"))
			if err != nil {
				t.Fatal(err)
			}
			enqueue := func(id string, m *bongov1.OutboundMessage) {
				t.Helper()
				m.Id, m.BlobHash = id, hash
				if err := qs.Enqueue(m); err != nil {
					t.Fatal(err)
				}
			}
			// More than one batch, all ahead of the mail of others.
			for i := range batchSize + 20 {
				enqueue(fmt.Sprintf("a-%03d", i), msg(i))
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); w.Run(ctx) }()
			t.Cleanup(func() { cancel(); <-done }) // before the store closes
			for i := range 3 {
				enqueue(fmt.Sprintf("b-%d", i), &bongov1.OutboundMessage{SenderId: "u-alice", Recipients: []string{fmt.Sprintf("bob%d@fine.test", i)}})
				relay.wait(t, fmt.Sprintf("bob%d@fine.test", i))
			}
			relay.mu.Lock()
			most := relay.most
			relay.mu.Unlock()
			if most > 3 {
				t.Errorf("%d of 5 slots held by slow deliveries, want at most 3", most)
			}
			close(relay.release)
			cancel()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("Run did not return")
			}
		})
	}
}

// A message is attempted once at a time, however often the queue is read.
func TestRunningMessageIsNotStartedAgain(t *testing.T) {
	w, qs, blobs := newWorkerTestEnv(t, true)
	hash, err := blobs.Put([]byte("From: a@example.com\r\n\r\nHi"))
	if err != nil {
		t.Fatal(err)
	}
	relay := &tarpitRelay{release: make(chan struct{}), others: make(chan string, 1)}
	w.relay = relay
	if err := qs.Enqueue(&bongov1.OutboundMessage{Id: "m", BlobHash: hash, SenderId: "u", Recipients: []string{"x@tarpit.test"}}); err != nil {
		t.Fatal(err)
	}
	d := newDispatcher(w)
	for range 5 {
		d.refresh()
		d.start(t.Context())
	}
	if n := d.load["from u"]; n != 1 || len(d.ready) != 0 {
		t.Errorf("%d attempts at once, %d waiting", n, len(d.ready))
	}
	close(relay.release)
	d.wait()
	if d.collect(); len(d.running) != 0 || len(d.load) != 0 {
		t.Errorf("slots kept after the end: %v %v", d.running, d.load)
	}
}

type partialRelay struct{ got [][]string }

func (r *partialRelay) Deliver(_ context.Context, _ string, to []string, _ []byte) ([]string, error) {
	r.got = append(r.got, slices.Clone(to))
	if len(r.got) > 1 {
		return nil, nil
	}
	return nil, &bongosmtp.PartialError{Delivered: []string{"a@good.test"}, Err: errors.New("b.test is down")}
}

func TestRetryGoesOnlyToThoseWithoutTheMessage(t *testing.T) {
	w, qs, blobs := newWorkerTestEnv(t, true)
	relay := &partialRelay{}
	w.relay = relay
	hash, err := blobs.Put([]byte("From: a@example.com\r\n\r\nHi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := qs.Enqueue(&bongov1.OutboundMessage{Id: "m", BlobHash: hash, SenderId: "u", Recipients: []string{"a@good.test", "b@bad.test"}}); err != nil {
		t.Fatal(err)
	}
	w.poll(t.Context())
	stored, err := qs.Get("m")
	if err != nil || !slices.Equal(stored.Recipients, []string{"b@bad.test"}) || stored.StatusReason != "b.test is down" {
		t.Fatalf("stored %v, err %v", stored, err)
	}
	if len(stored.FailedRecipients) != 0 {
		t.Errorf("a delivered recipient is recorded as failed: %v", stored.FailedRecipients)
	}
	w.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	w.poll(t.Context())
	if len(relay.got) != 2 || !slices.Equal(relay.got[1], []string{"b@bad.test"}) {
		t.Errorf("attempts %v", relay.got)
	}
}
