package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
)

// TestStartDiskUsageWiring: the sampler built from a node's real stores
// classifies what is on disk, and a node without storage starts nothing.
func TestStartDiskUsageWiring(t *testing.T) {
	a := &Agent{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), dataDir: t.TempDir()}
	a.startDiskUsage(context.Background())
	if a.diskUsage != nil {
		t.Fatal("sampler started without storage")
	}
	if _, ok := a.diskUsageSnapshot(); ok {
		t.Fatal("snapshot without a sampler")
	}

	ps, err := store.NewPebbleStore(filepath.Join(a.dataDir, "pebble"))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	if err := os.MkdirAll(filepath.Join(a.dataDir, "search", "u"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.dataDir, "search", "u", "seg"), make([]byte, 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	a.Store = ps
	ctx, cancel := context.WithCancel(context.Background())
	a.startDiskUsage(ctx)
	if a.diskUsage == nil || a.diskUsageCancel == nil {
		t.Fatal("sampler not started")
	}
	a.diskUsage.Sample(ctx)
	snap, ok := a.diskUsageSnapshot()
	if !ok {
		t.Fatal("no snapshot after Sample")
	}
	if snap.Search < 5000 {
		t.Errorf("search = %d, want at least 5000", snap.Search)
	}
	if snap.Pebble <= 0 {
		t.Errorf("pebble = %d, want the database size", snap.Pebble)
	}
	cancel()
	a.diskUsageCancel()
	a.bgWG.Wait()
}
