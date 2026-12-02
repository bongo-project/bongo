package diskspace

import (
	"errors"
	"log/slog"
	"testing"
)

// newInodeMonitor builds a monitor with one directory and injected byte and
// inode figures.
func newInodeMonitor(minBytes, minInodes uint64, freeBytes uint64, inodes uint64, inodeErr error) (*Monitor, *recordHandler) {
	h := &recordHandler{}
	m := New([]string{"/data"}, minBytes, slog.New(h))
	m.freeFn = func(string) (uint64, error) { return freeBytes, nil }
	m.SetMinFreeInodes(minInodes)
	m.SetFreeInodesFunc(func(string) (uint64, error) { return inodes, inodeErr })
	return m, h
}

func TestSampleInodeThreshold(t *testing.T) {
	tests := []struct {
		name       string
		minBytes   uint64
		minInodes  uint64
		freeBytes  uint64
		inodes     uint64
		inodeErr   error
		wantLow    bool
		wantInodes bool
	}{
		{"both fine", 100, 1000, 500, 5000, nil, false, false},
		{"bytes low only", 100, 1000, 50, 5000, nil, true, false},
		{"inodes low only", 100, 1000, 500, 999, nil, true, true},
		{"both low", 100, 1000, 50, 10, nil, true, true},
		{"inodes at threshold is not low", 100, 1000, 500, 1000, nil, false, false},
		{"inode check disabled", 100, 0, 500, 0, nil, false, false},
		{"bytes check disabled, inodes low", 0, 1000, 0, 10, nil, true, true},
		{"unsupported fails open", 100, 1000, 500, 0, ErrInodesUnsupported, false, false},
		{"error fails open", 100, 1000, 500, 0, errors.New("statfs: boom"), false, false},
		{"error fails open but bytes still count", 100, 1000, 50, 0, errors.New("boom"), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newInodeMonitor(tt.minBytes, tt.minInodes, tt.freeBytes, tt.inodes, tt.inodeErr)
			m.sample()
			if m.Low() != tt.wantLow {
				t.Fatalf("Low() = %v, want %v", m.Low(), tt.wantLow)
			}
			if m.LowInodes() != tt.wantInodes {
				t.Fatalf("LowInodes() = %v, want %v", m.LowInodes(), tt.wantInodes)
			}
		})
	}
}

func TestSampleInodeLowLogCarriesFigures(t *testing.T) {
	m, h := newInodeMonitor(100, 1000, 500, 12, nil)
	m.sample()
	m.sample() // no second line while it stays low
	n := 0
	for _, msg := range h.messages() {
		if msg == "WARN storage low" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("storage low logged %d times: %v", n, h.messages())
	}
	if h.attr["free_inodes"] != uint64(12) || h.attr["threshold_inodes"] != uint64(1000) {
		t.Fatalf("log attributes = %v", h.attr)
	}
}

func TestSampleInodeRecovery(t *testing.T) {
	m, _ := newInodeMonitor(100, 1000, 500, 12, nil)
	m.sample()
	if !m.LowInodes() {
		t.Fatal("not low")
	}
	m.SetFreeInodesFunc(func(string) (uint64, error) { return 5000, nil })
	m.sample()
	if m.Low() || m.LowInodes() {
		t.Fatal("still low after recovery")
	}
}

func TestNilMonitorInodes(t *testing.T) {
	var m *Monitor
	if m.LowInodes() {
		t.Fatal("nil monitor reported low inodes")
	}
}

func TestFreeInodesRealDir(t *testing.T) {
	n, err := FreeInodes(t.TempDir())
	if err != nil {
		if errors.Is(err, ErrInodesUnsupported) {
			t.Skip("filesystem reports no inode count")
		}
		t.Fatalf("FreeInodes: %v", err)
	}
	if n == 0 {
		t.Fatal("FreeInodes reported zero on a temp dir")
	}
}

// A node already low on one resource logs the other when it runs short too,
// and logs each condition clearing while the other holds; the overall low and
// recovered lines stay one per change.
func TestSampleLogsEachConditionTransition(t *testing.T) {
	var freeBytes, inodes uint64 = 50, 5000 // bytes low, inodes fine
	h := &recordHandler{}
	m := New([]string{"/data"}, 100, slog.New(h))
	m.freeFn = func(string) (uint64, error) { return freeBytes, nil }
	m.SetMinFreeInodes(1000)
	m.SetFreeInodesFunc(func(string) (uint64, error) { return inodes, nil })

	steps := []struct {
		name         string
		bytes, nodes uint64
		want         []string
	}{
		{"bytes run low", 50, 5000, []string{"WARN storage low"}},
		{"bytes stay low", 50, 5000, nil},
		{"inodes run low too", 50, 10, []string{"WARN storage low: free inodes below threshold too"}},
		{"both stay low", 50, 10, nil},
		{"bytes clear, inodes hold", 500, 10, []string{"INFO storage free space no longer below threshold, still low on inodes"}},
		{"bytes run low again", 50, 10, []string{"WARN storage low: free space below threshold too"}},
		{"inodes clear, bytes hold", 50, 5000, []string{"INFO storage free inodes no longer below threshold, still low on space"}},
		{"all clear", 500, 5000, []string{"INFO storage recovered"}},
		{"inodes run low first", 500, 10, []string{"WARN storage low"}},
		{"then bytes", 50, 10, []string{"WARN storage low: free space below threshold too"}},
	}
	seen := 0
	for _, st := range steps {
		freeBytes, inodes = st.bytes, st.nodes
		m.sample()
		msgs := h.messages()
		got := msgs[seen:]
		seen = len(msgs)
		if len(got) != len(st.want) {
			t.Fatalf("%s: logged %v, want %v", st.name, got, st.want)
		}
		for i := range got {
			if got[i] != st.want[i] {
				t.Fatalf("%s: logged %v, want %v", st.name, got, st.want)
			}
		}
		if !m.Low() {
			if st.name != "all clear" {
				t.Fatalf("%s: not low", st.name)
			}
		}
	}
	if h.attr["free_mb"] == nil || h.attr["threshold_mb"] == nil {
		t.Fatalf("the late free-space line lacks its figures: %v", h.attr)
	}
}
