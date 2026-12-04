package pipeline

import (
	"fmt"
	"testing"
)

func TestBacklogLimitFullAtMax(t *testing.T) {
	s, err := NewSpoolStore(t.TempDir(), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	l := NewBacklogLimit(s, 3, discardLogger())
	off := NewBacklogLimit(s, 0, discardLogger())
	for i := range 3 {
		if l.Full() {
			t.Fatalf("full at %d waiting, limit 3", i)
		}
		if err := s.Enqueue(makeEnvelope(fmt.Sprintf("e%d", i), "a@example.com")); err != nil {
			t.Fatal(err)
		}
	}
	if !l.Full() {
		t.Fatal("not full at 3 waiting, limit 3")
	}
	if off.Full() {
		t.Fatal("a zero limit refused")
	}
	if env, err := s.Dequeue(); err != nil || env == nil {
		t.Fatalf("Dequeue = %v, %v", env, err)
	}
	if l.Full() {
		t.Fatal("still full at 2 waiting, limit 3")
	}
	var nilLimit *BacklogLimit
	if nilLimit.Full() {
		t.Fatal("nil limit refused")
	}
}
