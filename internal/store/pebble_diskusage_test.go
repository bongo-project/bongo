package store

import (
	"fmt"
	"testing"
)

// TestPebbleDiskSpaceUsage: the figure counts the write-ahead log as well as
// the tables, so a database that has flushed nothing still reports what its
// log holds, and a flush turns the live log into a table. The total is not
// asserted to fall at the flush: Pebble also counts a closed log as obsolete
// until it reuses or deletes the file.
func TestPebbleDiskSpaceUsage(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	if got := ps.DiskSpaceUsage(); got <= 0 {
		t.Fatalf("an open database reports %d bytes", got)
	}
	before := ps.DiskSpaceUsage()
	val := make([]byte, 400)
	for i := range 40 {
		if err := ps.Set([]byte(fmt.Sprintf("/user/u/mail/%04d", i)), val); err != nil {
			t.Fatal(err)
		}
	}
	m := ps.metrics()
	if m.Total().Size != 0 {
		t.Fatalf("no table expected before a flush, have %d bytes", m.Total().Size)
	}
	after := ps.DiskSpaceUsage()
	if after-before < 40*400 {
		t.Errorf("usage grew by %d bytes for 40 writes of 400, want at least %d from the log alone", after-before, 40*400)
	}
	liveLog := m.WAL.PhysicalSize
	if err := ps.DB().Flush(); err != nil {
		t.Fatal(err)
	}
	m = ps.metrics()
	if m.Total().Size == 0 {
		t.Error("a flush wrote no table")
	}
	if m.WAL.PhysicalSize >= liveLog {
		t.Errorf("live log is %d bytes after the flush, %d before; want it smaller", m.WAL.PhysicalSize, liveLog)
	}
}

func TestPebbleDiskSpaceUsageAfterClose(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Close(); err != nil {
		t.Fatal(err)
	}
	if got := ps.DiskSpaceUsage(); got != 0 {
		t.Errorf("closed store reports %d", got)
	}
	if got := ps.EstimateRangeDiskUsage([]byte("a"), []byte("z")); got != 0 {
		t.Errorf("closed store estimates %d", got)
	}
}
