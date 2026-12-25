package agent

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/davlimit"
)

func (e *davBodyEnv) request(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(davTestUser, davTestPass)
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// One stored object named many times cannot grow the answer beyond its limit,
// a listing without data shows the ETag that a GET shows, and an object over
// the size limit is refused.
func TestDAVAnswersAreBounded(t *testing.T) {
	ics := func(pad string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//X//EN\r\nBEGIN:VEVENT\r\nUID:cap1\r\nDTSTAMP:20300101T000000Z\r\n" +
			"DTSTART:20300506T090000Z\r\nSUMMARY:x\r\nDESCRIPTION:" + pad + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	vcf := func(pad string) string {
		return "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:cap1\r\nFN:X\r\nNOTE:" + pad + "\r\nEND:VCARD\r\n"
	}
	tests := []struct {
		name          string
		env           func(*testing.T) *davBodyEnv
		object        func(string) string
		ns, set, data string
	}{
		{"caldav", newCalDAVBodyEnv, ics, "caldav", "calendar-multiget", "calendar-data"},
		{"carddav", newCardDAVBodyEnv, vcf, "carddav", "addressbook-multiget", "address-data"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.env(t)
			if code := e.put(t, tc.object(strings.Repeat("x", davlimit.MaxObjectBytes)), false); code != http.StatusRequestEntityTooLarge {
				t.Errorf("large object: %d, want 413", code)
			}
			const size = 1 << 20
			if code := e.put(t, tc.object(strings.Repeat("x", size)), false); code != http.StatusCreated {
				t.Fatalf("PUT = %d", code)
			}
			coll := e.putPath[:strings.LastIndex(e.putPath, "/")+1]
			code, body := e.request(t, "REPORT", coll, `<C:`+tc.set+` xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:`+tc.ns+`"><D:prop><C:`+tc.data+`/></D:prop>`+
				strings.Repeat("<D:href>"+e.putPath+"</D:href>", 200)+`</C:`+tc.set+`>`)
			if code != http.StatusMultiStatus {
				t.Fatalf("multiget = %d", code)
			}
			if len(body) > 70*size || len(body) < 50*size || !strings.Contains(body, "507") {
				t.Errorf("answer of %d bytes", len(body))
			}

			_, list := e.request(t, "PROPFIND", coll, `<D:propfind xmlns:D="DAV:"><D:prop><D:getetag/></D:prop></D:propfind>`)
			req, _ := http.NewRequest("GET", e.srv.URL+e.putPath, nil)
			req.SetBasicAuth(davTestUser, davTestPass)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			etag := strings.Trim(resp.Header.Get("ETag"), `"`)
			if etag == "" || !strings.Contains(list, etag) || strings.Contains(list, "xxxx") {
				t.Errorf("listing lacks ETag %q or holds data", etag)
			}
			if code, all := e.request(t, "PROPFIND", coll, ""); code != http.StatusMultiStatus || !strings.Contains(all, "cap1") {
				t.Errorf("PROPFIND without a body = %d", code)
			}

			// Objects of many short lines cost far more than their bytes. A
			// listing with their data is refused, one without it is not.
			for i := range 5 {
				obj := tc.object("x\r\n" + strings.Repeat("X-A:1\r\n", 55000) + "X-B:1")
				path := strings.Replace(e.putPath, "cap1", fmt.Sprint("many", i), 1)
				req, _ := http.NewRequest("PUT", e.srv.URL+path, strings.NewReader(obj))
				req.SetBasicAuth(davTestUser, davTestPass)
				req.Header.Set("Content-Type", e.contentType)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusCreated {
					t.Fatalf("PUT %d = %d", i, resp.StatusCode)
				}
			}
			if code, _ := e.request(t, "PROPFIND", coll, ""); code != http.StatusInsufficientStorage {
				t.Errorf("listing with data = %d, want 507", code)
			}
			if code, _ := e.request(t, "PROPFIND", coll, `<D:propfind xmlns:D="DAV:"><D:prop><D:getetag/></D:prop></D:propfind>`); code != http.StatusMultiStatus {
				t.Errorf("listing without data = %d, want 207", code)
			}
		})
	}
}
