package membudget

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestTryAcquire(t *testing.T) {
	b := New(100, 60)
	if !b.TryAcquire("a", 60) || b.TryAcquire("a", 1) {
		t.Error("a user's limit is not kept")
	}
	if b.TryAcquire("b", 41) || !b.TryAcquire("b", 40) {
		t.Error("the total is not kept")
	}
	if b.TryAcquire("c", -1) {
		t.Error("negative size taken")
	}
	b.Release("a", 60)
	b.Release("b", 40)
	if b.Used() != 0 || len(b.users) != 0 {
		t.Errorf("used %d by %v after everything was released", b.Used(), b.users)
	}
	defer func() {
		if recover() == nil {
			t.Error("a double release went unnoticed")
		}
	}()
	b.Release("a", 1)
}

func TestAcquireWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(100, 60)
		// More than the user's limit takes all of it.
		release, err := b.Acquire(context.Background(), "a", 1000)
		if err != nil || b.Used() != 60 {
			t.Fatalf("used %d, %v", b.Used(), err)
		}
		time.AfterFunc(Wait/2, release)
		start := time.Now()
		second, err := b.Acquire(context.Background(), "a", 10)
		if err != nil || time.Since(start) != Wait/2 {
			t.Fatalf("got room after %v, %v", time.Since(start), err)
		}
		release() // again: does nothing
		if b.Used() != 10 {
			t.Errorf("used %d, want 10", b.Used())
		}
		if _, err := b.Acquire(context.Background(), "a", 60); !errors.Is(err, ErrBusy) {
			t.Errorf("err = %v, want ErrBusy", err)
		}
		if other, err := b.Acquire(context.Background(), "b", 60); err != nil {
			t.Errorf("another user waits: %v", err)
		} else {
			other()
		}
		second()
	})
}

func TestAcquireNeverOverLimit(t *testing.T) {
	b := New(10, 10)
	var held atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			release, err := b.Acquire(context.Background(), "a", 4)
			if err != nil {
				t.Error(err)
				return
			}
			if held.Add(4) > 10 {
				t.Error("over the limit")
			}
			time.Sleep(time.Millisecond)
			held.Add(-4)
			release()
		})
	}
	wg.Wait()
	if b.Used() != 0 {
		t.Errorf("used %d at the end", b.Used())
	}
}
