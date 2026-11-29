package handlers

import (
	"bytes"
	"strings"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestExportCalendarICSIncludesEventsAndTasks(t *testing.T) {
	events := []*bongov1.Event{{Guid: "e1", Title: "Standup", StartTime: 1700000000, EndTime: 1700003600}}
	tasks := []*bongov1.Task{
		{Guid: "t1", Summary: "Synthesised task"},
		{Guid: "t2", Summary: "Raw task", IcalRaw: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nBEGIN:VTODO\r\nUID:t2\r\nDTSTAMP:20260101T000000Z\r\nSUMMARY:Raw task\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")},
	}
	b, err := ExportCalendarICS(events, tasks)
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	for _, want := range []string{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "SUMMARY:Standup", "SUMMARY:Synthesised task", "SUMMARY:Raw task"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "BEGIN:VTODO"); n != 2 {
		t.Errorf("%d VTODO components, want 2", n)
	}
}

func TestWriteContactsVCard(t *testing.T) {
	contacts := []*bongov1.Contact{
		{DisplayName: "Raw", VcardRaw: []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Raw\r\nEND:VCARD")},
		{DisplayName: "Quick", Email: "q@example.com"},
	}
	var buf bytes.Buffer
	if err := WriteContactsVCard(&buf, contacts); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Count(out, "BEGIN:VCARD") != 2 || !strings.Contains(out, "FN:Quick") || !strings.Contains(out, "END:VCARD\nBEGIN:VCARD") {
		t.Errorf("vCard output = %q", out)
	}
}
