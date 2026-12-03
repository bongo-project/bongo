package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/diskusage"
	"github.com/bongo-project/bongo/internal/i18n"
)

func countingSampler(walks *atomic.Int32, blobsKnown bool) *diskusage.Sampler {
	return diskusage.New(diskusage.Sources{
		PebbleTotal: func() int64 { return 3 << 20 },
		RaftLog:     func() int64 { return 1 << 20 },
		RaftEntries: func() (uint64, bool) { return 77, true },
		Blobs:       func() (int, int64, bool) { return 9, 5 << 20, blobsKnown },
		SQLiteDir:   "metadata",
		SearchDir:   "search",
		Walk: func(_ context.Context, dir string) (int64, error) {
			walks.Add(1)
			return 2 << 20, nil
		},
		Now: func() time.Time { return time.Now().Add(-4 * time.Minute) },
	}, nil)
}

func TestDashboardDiskUsage(t *testing.T) {
	var walks atomic.Int32
	sampler := countingSampler(&walks, true)

	env := newAdminScopeTestEnv(t)
	env.h.SetDiskUsage(sampler.Latest)

	get := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		env.h.Dashboard(w, r)
		return w
	}
	global := func() *http.Request {
		return withGlobalAdmin(httptest.NewRequest(http.MethodGet, "/admin", nil), env.globalAdminID)
	}

	// Before the first sample the page says so and shows no figures.
	body := get(global()).Body.String()
	if !strings.Contains(body, i18n.T("en", "admin.disk.notYetMeasured")) {
		t.Error("no sample yet but the page does not say so")
	}

	sampler.Sample(context.Background())
	sampled := walks.Load()

	body = get(global()).Body.String()
	get(global())
	for _, key := range []string{"admin.disk.pebble", "admin.disk.blobs", "admin.disk.sqlite", "admin.disk.search", "admin.disk.raftLog", "admin.disk.raftSnapshots", "admin.disk.spool"} {
		if !strings.Contains(body, i18n.T("en", key)) {
			t.Errorf("global admin does not see %s", key)
		}
	}
	if !strings.Contains(body, "Measured 4 minutes ago") {
		t.Error("sample age missing")
	}
	if !strings.Contains(body, "77") {
		t.Error("raft log entry count missing")
	}
	if walks.Load() != sampled {
		t.Errorf("dashboard requests walked: %d walks after Sample, %d after requests", sampled, walks.Load())
	}

	// A domain admin is redirected and sees no figure.
	w := get(withDomainAdmin1(httptest.NewRequest(http.MethodGet, "/admin", nil), env.domainAdmin1ID))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("domain admin status = %d, want redirect", w.Code)
	}
	if strings.Contains(w.Body.String(), i18n.T("en", "admin.disk.pebble")) {
		t.Error("a domain admin was shown disk figures")
	}
}

func TestDashboardDiskBlobsUnknown(t *testing.T) {
	var walks atomic.Int32
	sampler := countingSampler(&walks, false)
	sampler.Sample(context.Background())
	env := newAdminScopeTestEnv(t)
	env.h.SetDiskUsage(sampler.Latest)
	w := httptest.NewRecorder()
	env.h.Dashboard(w, withGlobalAdmin(httptest.NewRequest(http.MethodGet, "/admin", nil), env.globalAdminID))
	if !strings.Contains(w.Body.String(), i18n.T("en", "admin.disk.notYetMeasured")) {
		t.Error("blobs not seeded but no 'not yet measured' shown")
	}
}
