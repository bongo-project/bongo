package queue

import (
	"fmt"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// directApplier applies Raft commands directly to Pebble (no Raft, for testing).
type directApplier struct {
	store *store.PebbleStore
}

func (a *directApplier) ApplyCommand(cmd *bongov1.RaftCommand, _ time.Duration) error {
	// Mirror the FSM's dispatch (internal/cluster/fsm.go applyProto): a queue
	// transition arrives as one composite command and must be interpreted, not
	// written through as a literal key. Without this the tests would exercise a
	// different code path from production.
	if cmd.Op == bongov1.Op_OP_PUT && store.IsQueueSyntheticCommand(cmd.Key) {
		return store.ApplyQueueCommand(a.store, cmd)
	}
	switch cmd.Op {
	case bongov1.Op_OP_PUT:
		return a.store.Set(cmd.Key, cmd.Value)
	case bongov1.Op_OP_DELETE:
		return a.store.Delete(cmd.Key)
	}
	return nil
}

func newTestQueueStore(t *testing.T) *QueueStore {
	t.Helper()
	dir := t.TempDir()
	ps, err := store.NewPebbleStore(dir + "/pebble")
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { ps.Close() })

	return NewQueueStore(ps, &directApplier{store: ps})
}

func TestEnqueueAndGetReady(t *testing.T) {
	qs := newTestQueueStore(t)

	msg := &bongov1.OutboundMessage{
		Id:          "msg-001",
		SenderEmail: "alice@example.com",
		Recipients:  []string{"bob@external.example"},
		BlobHash:    "abc123",
	}

	if err := qs.Enqueue(msg); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Should be ready immediately.
	ready, err := qs.GetReady(time.Now().Add(1*time.Second), 100)
	if err != nil {
		t.Fatalf("GetReady: %v", err)
	}
	if len(ready) != 1 {
		t.Fatalf("expected 1 ready message, got %d", len(ready))
	}
	if ready[0].Id != "msg-001" {
		t.Errorf("id = %q, want %q", ready[0].Id, "msg-001")
	}
	if ready[0].Status != bongov1.MessageStatus_MESSAGE_STATUS_PENDING {
		t.Errorf("status = %v, want PENDING", ready[0].Status)
	}
}

func TestMarkDelivered(t *testing.T) {
	qs := newTestQueueStore(t)

	msg := &bongov1.OutboundMessage{
		Id:          "msg-002",
		SenderEmail: "alice@example.com",
		Recipients:  []string{"bob@external.example"},
		BlobHash:    "abc123",
	}
	if err := qs.Enqueue(msg); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	if err := qs.MarkDelivered("msg-002"); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}

	// Should be gone.
	ready, err := qs.GetReady(time.Now().Add(1*time.Second), 100)
	if err != nil {
		t.Fatalf("GetReady: %v", err)
	}
	if len(ready) != 0 {
		t.Errorf("expected 0 ready messages after delivery, got %d", len(ready))
	}
}

func TestMarkFailed(t *testing.T) {
	qs := newTestQueueStore(t)

	msg := &bongov1.OutboundMessage{
		Id:          "msg-003",
		SenderEmail: "alice@example.com",
		Recipients:  []string{"bob@external.example"},
		BlobHash:    "abc123",
	}
	if err := qs.Enqueue(msg); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Get the message and mark failed.
	ready, _ := qs.GetReady(time.Now().Add(1*time.Second), 100)
	if len(ready) != 1 {
		t.Fatalf("expected 1 ready, got %d", len(ready))
	}

	if err := qs.MarkFailed(ready[0], time.Now().Add(2*time.Minute).Unix()); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}

	// Should not be ready now (backoff pushes it into the future).
	nowReady, _ := qs.GetReady(time.Now(), 100)
	if len(nowReady) != 0 {
		t.Errorf("expected 0 ready after failure, got %d", len(nowReady))
	}

	// Verify attempt count incremented.
	retrieved, err := qs.Get("msg-003")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if retrieved.AttemptCount != 1 {
		t.Errorf("attempt_count = %d, want 1", retrieved.AttemptCount)
	}
	if retrieved.Status != bongov1.MessageStatus_MESSAGE_STATUS_FAILED {
		t.Errorf("status = %v, want FAILED", retrieved.Status)
	}
}

func TestMarkBounced(t *testing.T) {
	qs := newTestQueueStore(t)

	msg := &bongov1.OutboundMessage{
		Id:          "msg-004",
		SenderEmail: "alice@example.com",
		Recipients:  []string{"bob@external.example"},
		BlobHash:    "abc123",
	}
	if err := qs.Enqueue(msg); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	ready, _ := qs.GetReady(time.Now().Add(1*time.Second), 100)
	if len(ready) != 1 {
		t.Fatalf("expected 1 ready, got %d", len(ready))
	}

	if err := qs.MarkBounced(ready[0]); err != nil {
		t.Fatalf("MarkBounced: %v", err)
	}

	// Should be gone from pending.
	nowReady, _ := qs.GetReady(time.Now().Add(1*time.Second), 100)
	if len(nowReady) != 0 {
		t.Errorf("expected 0 pending after bounce, got %d", len(nowReady))
	}

	// Should appear in stats as bounced.
	stats, err := qs.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.FailedCount != 1 {
		t.Errorf("bounced count = %d, want 1", stats.FailedCount)
	}
}

func TestRetryDelay(t *testing.T) {
	tests := []struct {
		attempt int32
		max     time.Duration
		want    time.Duration
	}{
		{-1, time.Hour, time.Minute},
		{0, time.Hour, time.Minute},
		{1, time.Hour, 2 * time.Minute},
		{2, time.Hour, 4 * time.Minute},
		{5, time.Hour, 32 * time.Minute},
		{6, time.Hour, time.Hour},
		{10, time.Hour, time.Hour},
		{10, 24 * time.Hour, 17*time.Hour + 4*time.Minute},
		{11, 24 * time.Hour, 24 * time.Hour},
		{29, 1000 * time.Hour, 1000 * time.Hour},
		{63, time.Hour, time.Hour},
		{200, time.Hour, time.Hour},
		{200, 30 * time.Minute, 30 * time.Minute},
	}
	for _, tt := range tests {
		if got := retryDelay(tt.attempt, tt.max); got != tt.want {
			t.Errorf("retryDelay(%d, %v) = %v, want %v", tt.attempt, tt.max, got, tt.want)
		}
	}
}

func TestStats(t *testing.T) {
	qs := newTestQueueStore(t)

	// Enqueue 3 messages.
	for i := 0; i < 3; i++ {
		msg := &bongov1.OutboundMessage{
			Id:          fmt.Sprintf("msg-%d", i),
			SenderEmail: "alice@example.com",
			Recipients:  []string{"bob@external.example"},
			BlobHash:    "abc123",
		}
		if err := qs.Enqueue(msg); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	stats, err := qs.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.PendingCount != 3 {
		t.Errorf("pending = %d, want 3", stats.PendingCount)
	}
	if stats.FailedCount != 0 {
		t.Errorf("bounced = %d, want 0", stats.FailedCount)
	}
}

// TestStatsOldestPendingIgnoresRetryOrder: pending keys sort by next retry
// time, so during a relay outage a message created long ago but backed off to
// a later retry sorts after a new one. The oldest-pending age must still be
// the oldest message's, or the stuck-queue gauge reads a few seconds while the
// backlog is half an hour old.
func TestStatsOldestPendingIgnoresRetryOrder(t *testing.T) {
	qs := newTestQueueStore(t)
	now := time.Now().Unix()

	msgs := []*bongov1.OutboundMessage{
		{Id: "new", CreatedAt: now - 5, NextRetryAt: now},
		{Id: "old", CreatedAt: now - 1800, NextRetryAt: now + 1800},
		{Id: "mid", CreatedAt: now - 600, NextRetryAt: now + 120},
	}
	for _, m := range msgs {
		m.SenderEmail = "alice@example.com"
		m.Recipients = []string{"bob@external.example"}
		m.BlobHash = "abc123"
		if err := qs.Enqueue(m); err != nil {
			t.Fatalf("Enqueue %s: %v", m.Id, err)
		}
	}

	stats, err := qs.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.PendingCount != 3 {
		t.Errorf("pending = %d, want 3", stats.PendingCount)
	}
	if got := stats.OldestPendingSeconds; got < 1800 || got > 1810 {
		t.Errorf("oldest pending = %ds, want about 1800s (the oldest message's age)", got)
	}
}

func TestRetryNow(t *testing.T) {
	qs := newTestQueueStore(t)

	msg := &bongov1.OutboundMessage{
		Id:          "msg-retry",
		SenderEmail: "alice@example.com",
		Recipients:  []string{"bob@external.example"},
		BlobHash:    "abc123",
	}
	if err := qs.Enqueue(msg); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Mark failed to push into the future.
	ready, _ := qs.GetReady(time.Now().Add(1*time.Second), 100)
	if err := qs.MarkFailed(ready[0], time.Now().Add(2*time.Minute).Unix()); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}

	// Not ready now.
	nowReady, _ := qs.GetReady(time.Now(), 100)
	if len(nowReady) != 0 {
		t.Fatalf("expected 0 ready after fail, got %d", len(nowReady))
	}

	// RetryNow should make it ready again.
	if err := qs.RetryNow("msg-retry"); err != nil {
		t.Fatalf("RetryNow: %v", err)
	}

	nowReady, _ = qs.GetReady(time.Now().Add(1*time.Second), 100)
	if len(nowReady) != 1 {
		t.Errorf("expected 1 ready after retry, got %d", len(nowReady))
	}
}

func TestDeleteFromQueue(t *testing.T) {
	qs := newTestQueueStore(t)

	msg := &bongov1.OutboundMessage{
		Id:          "msg-del",
		SenderEmail: "alice@example.com",
		Recipients:  []string{"bob@external.example"},
		BlobHash:    "abc123",
	}
	if err := qs.Enqueue(msg); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	if err := qs.Delete("msg-del"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	ready, _ := qs.GetReady(time.Now().Add(1*time.Second), 100)
	if len(ready) != 0 {
		t.Errorf("expected 0 after delete, got %d", len(ready))
	}
}
