package handlers

import (
	"archive/zip"
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/bongo-project/bongo/internal/export"
	"github.com/bongo-project/bongo/internal/store"
)

// An empty calendar is a valid VCALENDAR with no children; go-ical refuses
// to encode one, so ExportCalendarICS writes it itself.
func TestExportCalendarICSEmpty(t *testing.T) {
	b, err := ExportCalendarICS(nil, nil)
	if err != nil {
		t.Fatalf("ExportCalendarICS(empty) = %v", err)
	}
	cal, err := ical.NewDecoder(bytes.NewReader(b)).Decode()
	if err != nil {
		t.Fatalf("decode %q: %v", b, err)
	}
	if cal.Name != ical.CompCalendar || len(cal.Children) != 0 {
		t.Errorf("got %s with %d children, want an empty VCALENDAR", cal.Name, len(cal.Children))
	}
	if v, _ := cal.Props.Text(ical.PropVersion); v != "2.0" {
		t.Errorf("VERSION = %q, want 2.0", v)
	}
}

// A new account has an empty default and an empty tasks calendar
// (CalendarStore.EnsureDefault); exporting it must succeed and include both,
// with the real encoder wired as the agent wires it.
func TestExportAccountWithEmptyDefaultCalendars(t *testing.T) {
	base := newAdminScopeTestEnv(t)
	uid := base.d1UserID
	cals := store.NewCalendarStore(base.ps, base.applier)
	if _, err := cals.EnsureDefault(uid); err != nil {
		t.Fatalf("EnsureDefault: %v", err)
	}
	mgr := export.New(export.Config{
		DataDir:     t.TempDir(),
		Pebble:      base.ps,
		Calendars:   cals,
		Events:      store.NewEventStore(base.ps, base.applier),
		Tasks:       store.NewTaskStore(base.ps, base.applier),
		CalendarICS: ExportCalendarICS,
	})
	t.Cleanup(mgr.Close)

	id, err := mgr.Start(uid, uid)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var rec *export.Record
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, r := range mgr.List(uid, uid) {
			if r.ID == id && r.Status != export.StatusBuilding {
				rec = &r
			}
		}
		if rec != nil {
			break
		}
	}
	if rec == nil {
		t.Fatal("export did not finish")
	}
	if rec.Status != export.StatusReady {
		t.Fatalf("export ended %s, want ready", rec.Status)
	}

	f, _, err := mgr.Open(uid, id, uid)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(f, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	var ics int
	for _, zf := range zr.File {
		if !strings.HasSuffix(zf.Name, ".ics") {
			continue
		}
		ics++
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		if _, err := ical.NewDecoder(bytes.NewReader(b)).Decode(); err != nil {
			t.Errorf("%s does not decode: %v", zf.Name, err)
		}
	}
	if ics < 2 {
		t.Errorf("archive holds %d calendar files, want the default and tasks calendars", ics)
	}
}
