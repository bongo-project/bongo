package pipeline

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// enqueueAt writes envelope id to incoming/ with the given queue time.
func enqueueAt(t *testing.T, s *SpoolStore, base, id string, at time.Time) {
	t.Helper()
	if err := s.Enqueue(makeEnvelope(id, "sender@example.com")); err != nil {
		t.Fatalf("Enqueue %s: %v", id, err)
	}
	if err := os.Chtimes(filepath.Join(base, "incoming", id+envSuffix), at, at); err != nil {
		t.Fatal(err)
	}
}

// Draining a backlog must not scan incoming/ once per message: that made a
// backlog of n messages cost n squared stats and stalled delivery in the
// v0.19.0 load test. A backlog of n costs about n/dequeueBatch scans.
func TestDequeueScansABacklogOncePerBatch(t *testing.T) {
	base := t.TempDir()
	s, err := NewSpoolStore(base, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	const n = 2*dequeueBatch + 100
	start := time.Now().Add(-time.Hour)
	for i := range n {
		enqueueAt(t, s, base, fmt.Sprintf("env-%05d", i), start.Add(time.Duration(i)*time.Millisecond))
	}
	before := s.scans.Load()
	got := 0
	for {
		env, err := s.Dequeue()
		if err != nil {
			t.Fatalf("Dequeue: %v", err)
		}
		if env == nil {
			break
		}
		got++
	}
	if got != n {
		t.Fatalf("dequeued %d envelopes, want %d", got, n)
	}
	// Three batches, plus the scan that finds the queue empty.
	if scans := s.scans.Load() - before; scans > n/dequeueBatch+2 {
		t.Fatalf("draining %d envelopes took %d scans, want at most %d", n, scans, n/dequeueBatch+2)
	}
}

// Oldest-first order holds across batch boundaries, whatever the IDs.
func TestDequeueKeepsQueueOrderAcrossBatches(t *testing.T) {
	base := t.TempDir()
	s, err := NewSpoolStore(base, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	const n = dequeueBatch + dequeueBatch/2
	start := time.Now().Add(-time.Hour)
	r := rand.New(rand.NewPCG(1, 2))
	want := make([]string, n)
	for i := range n {
		// A random ID prefix, so name order is not queue order.
		want[i] = fmt.Sprintf("%08x-%05d", r.Uint32(), i)
		enqueueAt(t, s, base, want[i], start.Add(time.Duration(i)*time.Millisecond))
	}
	for i, id := range want {
		env, err := s.Dequeue()
		if err != nil {
			t.Fatalf("Dequeue: %v", err)
		}
		if env == nil || env.Id != id {
			t.Fatalf("Dequeue #%d = %v, want %s", i, env, id)
		}
	}
}

// An envelope removed from incoming/ after the scan that batched it is
// skipped, not an error.
func TestDequeueSkipsAnEnvelopeGoneSinceTheScan(t *testing.T) {
	base := t.TempDir()
	s, err := NewSpoolStore(base, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Hour)
	for i, id := range []string{"a", "b", "c"} {
		enqueueAt(t, s, base, id, start.Add(time.Duration(i)*time.Second))
	}
	if env, err := s.Dequeue(); err != nil || env == nil || env.Id != "a" {
		t.Fatalf("Dequeue = %v, %v, want a", env, err)
	}
	if err := s.Remove("incoming", "b"); err != nil {
		t.Fatal(err)
	}
	if env, err := s.Dequeue(); err != nil || env == nil || env.Id != "c" {
		t.Fatalf("Dequeue = %v, %v, want c", env, err)
	}
}

// IncomingDepth counts what is waiting in incoming/, including what an
// earlier run left there.
func TestIncomingDepthTracksTheQueue(t *testing.T) {
	base := t.TempDir()
	s, err := NewSpoolStore(base, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		if err := s.Enqueue(makeEnvelope(id, "sender@example.com")); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.IncomingDepth(); got != 4 {
		t.Fatalf("after 4 enqueues depth = %d, want 4", got)
	}
	env, err := s.Dequeue()
	if err != nil || env == nil {
		t.Fatalf("Dequeue = %v, %v", env, err)
	}
	if got := s.IncomingDepth(); got != 3 {
		t.Fatalf("after a dequeue depth = %d, want 3", got)
	}
	if err := s.Move(env.Id, "processing", "incoming"); err != nil {
		t.Fatal(err)
	}
	if got := s.IncomingDepth(); got != 4 {
		t.Fatalf("after a move back depth = %d, want 4", got)
	}
	if err := s.Move(env.Id, "incoming", "quarantine"); err != nil {
		t.Fatal(err)
	}
	if got := s.IncomingDepth(); got != 3 {
		t.Fatalf("after a move out depth = %d, want 3", got)
	}

	// A new store over the same directory counts what is there.
	s2, err := NewSpoolStore(base, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.IncomingDepth(); got != 3 {
		t.Fatalf("reopened depth = %d, want 3", got)
	}
}
