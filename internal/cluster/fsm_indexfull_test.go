package cluster

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type recordCapture struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (c *recordCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *recordCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recs = append(c.recs, r)
	return nil
}
func (c *recordCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *recordCapture) WithGroup(string) slog.Handler      { return c }

func attrInt(r slog.Record, name string) (int64, bool) {
	var v int64
	var ok bool
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == name {
			v, ok = a.Value.Int64(), true
			return false
		}
		return true
	})
	return v, ok
}

func TestNoteIndexQueueFullRateLimit(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name           string
		offsets        []time.Duration
		wantSuppressed []int64
	}{
		{"burst then next interval", []time.Duration{0, 10 * time.Second, 30 * time.Second, 61 * time.Second}, []int64{0, 2}},
		{"single call", []time.Duration{0}, []int64{0}},
		{"each past the interval", []time.Duration{0, 61 * time.Second, 122 * time.Second}, []int64{0, 0, 0}},
		{"counter resets after a logged line", []time.Duration{0, time.Second, 61 * time.Second, 62 * time.Second, 123 * time.Second}, []int64{0, 1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capt := &recordCapture{}
			f := &FSM{logger: slog.New(capt)}
			var cur time.Time
			f.now = func() time.Time { return cur }
			for _, off := range tt.offsets {
				cur = t0.Add(off)
				f.noteIndexQueueFull("/user/u/mail/g")
			}
			if len(capt.recs) != len(tt.wantSuppressed) {
				t.Fatalf("got %d warnings, want %d", len(capt.recs), len(tt.wantSuppressed))
			}
			for i, r := range capt.recs {
				if r.Level != slog.LevelWarn {
					t.Errorf("record %d level = %v, want warn", i, r.Level)
				}
				got, ok := attrInt(r, "suppressed")
				if !ok || got != tt.wantSuppressed[i] {
					t.Errorf("record %d suppressed = %d (present %v), want %d", i, got, ok, tt.wantSuppressed[i])
				}
			}
		})
	}
}
