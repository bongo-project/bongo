package domaincache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetCachesAndSharesOneFill(t *testing.T) {
	c := New[int](time.Minute, 4, time.Second)
	var calls atomic.Int32
	release := make(chan struct{})
	fill := func(context.Context) (int, error) {
		calls.Add(1)
		<-release
		return 7, nil
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			v, err := c.Get(context.Background(), "a", fill)
			if err != nil || v != 7 {
				t.Errorf("Get = %d, %v", v, err)
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if _, err := c.Get(context.Background(), "a", fill); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("fill ran %d times, want 1", n)
	}
}

func TestTTLAndErrorsNotCached(t *testing.T) {
	c := New[int](time.Minute, 4, time.Second)
	now := time.Unix(1_700_000_000, 0)
	c.SetClock(func() time.Time { return now })
	var calls int
	fail := false
	fill := func(context.Context) (int, error) {
		calls++
		if fail {
			return 0, errors.New("down")
		}
		return calls, nil
	}
	tests := []struct {
		name    string
		advance time.Duration
		fail    bool
		wantErr bool
		want    int
	}{
		{"first fill", 0, false, false, 1},
		{"inside ttl", time.Minute - time.Second, false, false, 1},
		{"expired, source down", 2 * time.Second, true, true, 0},
		{"error not cached", 0, false, false, 3},
	}
	for _, tc := range tests {
		now = now.Add(tc.advance)
		fail = tc.fail
		v, err := c.Get(context.Background(), "a", fill)
		if (err != nil) != tc.wantErr || v != tc.want {
			t.Fatalf("%s: Get = %d, %v", tc.name, v, err)
		}
	}
}

func TestBounded(t *testing.T) {
	c := New[int](time.Minute, 8, time.Second)
	for i := range 30 {
		if _, err := c.Get(context.Background(), fmt.Sprint(i), func(context.Context) (int, error) { return i, nil }); err != nil {
			t.Fatal(err)
		}
		if n := c.Len(); n > 8 {
			t.Fatalf("cache holds %d keys, max 8", n)
		}
	}
}

func TestPanicReleasesTheKey(t *testing.T) {
	c := New[int](time.Minute, 4, time.Second)
	_, err := c.Get(context.Background(), "a", func(context.Context) (int, error) { panic("boom") })
	if !errors.Is(err, ErrFillPanic) {
		t.Fatalf("err = %v, want ErrFillPanic", err)
	}
	v, err := c.Get(context.Background(), "a", func(context.Context) (int, error) { return 5, nil })
	if err != nil || v != 5 {
		t.Fatalf("after panic: %d, %v", v, err)
	}
}

func TestHangingFillTimesOutAndReleasesTheKey(t *testing.T) {
	const timeout = 100 * time.Millisecond
	c := New[int](time.Minute, 4, timeout)
	hang := make(chan struct{})
	defer close(hang)
	sawCtx := make(chan struct{})
	start := time.Now()
	_, err := c.Get(context.Background(), "a", func(ctx context.Context) (int, error) {
		<-ctx.Done()
		close(sawCtx)
		<-hang // ignores its context after noticing it
		return 1, nil
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d < timeout {
		t.Fatalf("returned after %v, before the %v fill timeout", d, timeout)
	}
	<-sawCtx // the fill's context was cancelled at the deadline
	v, err := c.Get(context.Background(), "a", func(context.Context) (int, error) { return 9, nil })
	if err != nil || v != 9 {
		t.Fatalf("after timeout: %d, %v", v, err)
	}
}

func TestWaiterHonoursItsContext(t *testing.T) {
	c := New[int](time.Minute, 4, time.Hour)
	hang := make(chan struct{})
	defer close(hang)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Get(ctx, "a", func(context.Context) (int, error) { <-hang; return 0, nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}
