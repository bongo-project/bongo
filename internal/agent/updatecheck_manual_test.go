package agent

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/netx"
	"github.com/bongo-project/bongo/internal/updatecheck"
	"github.com/bongo-project/bongo/internal/web/handlers"
)

func TestManualUpdateCheck(t *testing.T) {
	kv, p := newMemKV(), &fakePoster{}
	u := newTestChecker(kv, p, io.Discard)
	ctx := context.Background()

	// Right after the start, before the first scheduled check.
	if err := u.stepManual(ctx, simStart); err != nil || p.count() != 1 {
		t.Fatalf("first: %v, %d requests", err, p.count())
	}
	if rec, ok := u.readRecord(); !ok || rec.Result != updatecheck.ResultOK || rec.Latest != "0.17.1" {
		t.Errorf("record = %+v, %v", rec, ok)
	}
	if err := u.stepManual(ctx, simStart.Add(59*time.Second)); !errors.Is(err, handlers.ErrUpdateCheckTooSoon) {
		t.Errorf("within a minute: %v", err)
	}
	// The limit is in the store, so a restart does not lift it.
	if err := newTestChecker(kv, p, io.Discard).stepManual(ctx, simStart.Add(30*time.Second)); !errors.Is(err, handlers.ErrUpdateCheckTooSoon) {
		t.Errorf("after a restart: %v", err)
	}
	if p.count() != 1 {
		t.Fatalf("a refused check sent a request (%d)", p.count())
	}
	if err := u.stepManual(ctx, simStart.Add(time.Minute)); err != nil || p.count() != 2 {
		t.Errorf("after a minute: %v, %d requests", err, p.count())
	}
	// The scheduled check moves to a day after the manual one.
	simulate(u, simStart.Add(2*time.Minute), 23*time.Hour, nil)
	if p.count() != 2 {
		t.Errorf("a scheduled check ran within a day of the manual one")
	}
	simulate(u, simStart.Add(24*time.Hour), 3*time.Hour, nil)
	if p.count() != 3 {
		t.Errorf("requests after a day = %d, want 3", p.count())
	}

	// A failed request is a check that was made: the record says why it failed.
	p.reply = func(int) ([]byte, error) { return nil, netx.ErrRedirect }
	if err := u.stepManual(ctx, simStart.Add(48*time.Hour)); err != nil {
		t.Errorf("failed request: %v", err)
	}
	if rec, _ := u.readRecord(); rec.Result != updatecheck.ResultRedirect || rec.Latest != "0.17.1" {
		t.Errorf("record after a failure = %+v", rec)
	}
}

func TestManualUpdateCheckRefusals(t *testing.T) {
	for name, set := range map[string]func(*updateChecker){
		"turned off":         func(u *updateChecker) { u.enabled = false },
		"not the leader":     func(u *updateChecker) { u.leader = func() (string, bool) { return "", false } },
		"not a release":      func(u *updateChecker) { u.version = "v0.17.0-3-gabcdef" },
		"barrier not passed": func(u *updateChecker) { u.barrier = func(time.Duration) error { return errors.New("no quorum") } },
	} {
		t.Run(name, func(t *testing.T) {
			p := &fakePoster{}
			u := newTestChecker(newMemKV(), p, io.Discard)
			set(u)
			if err := u.stepManual(context.Background(), simStart); !errors.Is(err, handlers.ErrUpdateCheckUnavailable) {
				t.Errorf("err = %v", err)
			}
			if p.count() != 0 {
				t.Error("a request was sent")
			}
		})
	}
}

func TestCheckNowGoesThroughTheWorker(t *testing.T) {
	p := &fakePoster{}
	u := newTestChecker(newMemKV(), p, io.Discard)
	u.manual = make(chan chan error)

	// No worker: the caller does not wait for ever.
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := u.checkNow(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("without a worker: %v", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.run(ctx); close(done) }()
	if err := u.checkNow(ctx); err != nil || p.count() != 1 {
		t.Errorf("checkNow: %v, %d requests", err, p.count())
	}
	if err := u.checkNow(ctx); !errors.Is(err, handlers.ErrUpdateCheckTooSoon) {
		t.Errorf("second checkNow: %v", err)
	}
	stop()
	<-done
}
