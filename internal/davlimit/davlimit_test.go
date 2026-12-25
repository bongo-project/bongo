package davlimit

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func enter(t *testing.T, l *Limiter, user, method string) (*http.Request, func(), int) {
	t.Helper()
	rec := httptest.NewRecorder()
	r, done, ok := l.Enter(rec, httptest.NewRequest(method, "/x", nil), user)
	if !ok {
		return nil, nil, rec.Code
	}
	return r, done, 0
}

func TestSlotsArePerUserAndReturned(t *testing.T) {
	l := New()
	l.wait = 20 * time.Millisecond
	var dones []func()
	for range MaxPerUser {
		_, done, code := enter(t, l, "a", "GET")
		if code != 0 {
			t.Fatalf("refused with %d", code)
		}
		dones = append(dones, done)
	}
	if _, _, code := enter(t, l, "a", "GET"); code != http.StatusServiceUnavailable {
		t.Errorf("one request too many: %d, want 503", code)
	}
	if _, done, code := enter(t, l, "b", "GET"); code != 0 {
		t.Errorf("another user was refused with %d", code)
	} else {
		done()
	}
	// A waiting request gets the slot that comes free.
	l.wait = 5 * time.Second
	time.AfterFunc(20*time.Millisecond, dones[0])
	_, done, code := enter(t, l, "a", "GET")
	if code != 0 {
		t.Fatalf("waiting request refused with %d", code)
	}
	done()
	for _, d := range dones[1:] {
		d()
	}
	if len(l.users) != 0 || l.used != 0 {
		t.Errorf("left behind: %d users, %d used", len(l.users), l.used)
	}
}

func TestChargeLimits(t *testing.T) {
	code := func(err error) string {
		if err == nil {
			return ""
		}
		return err.Error()[:3]
	}
	l := New()
	a1, done1, _ := enter(t, l, "a", "GET")
	if got := code(Charge(a1.Context(), requestCost)); got != "507" {
		t.Errorf("over the request limit: %q, want 507", got)
	}
	if err := Charge(a1.Context(), requestCost-256); err != nil {
		t.Fatal(err)
	}
	a2, done2, _ := enter(t, l, "a", "GET")
	if err := Charge(a2.Context(), requestCost-256); err != nil {
		t.Fatal(err)
	}
	a3, done3, _ := enter(t, l, "a", "GET")
	if got := code(Charge(a3.Context(), 1)); got != "503" {
		t.Errorf("over the user limit: %q, want 503", got)
	}
	for _, u := range []string{"b", "c"} {
		r, done, _ := enter(t, l, u, "GET")
		defer done()
		if err := Charge(r.Context(), requestCost-256); err != nil {
			t.Fatal(err)
		}
	}
	d, doneD, _ := enter(t, l, "d", "GET")
	if got := code(Charge(d.Context(), 1)); got != "503" {
		t.Errorf("over the process limit: %q, want 503", got)
	}
	done1()
	if err := Charge(d.Context(), 1); err != nil {
		t.Errorf("a finished request still counts: %v", err)
	}
	// The user has other requests open, and gets their share back too.
	if err := Charge(a3.Context(), 1); err != nil {
		t.Errorf("a finished request still counts for its user: %v", err)
	}
	done2()
	done3()
	doneD()
	if err := Charge(context.Background(), 1<<40); err != nil {
		t.Errorf("a context without a request is not limited: %v", err)
	}
}

func TestInspect(t *testing.T) {
	const query = `<C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`
	multiget := func(n int) string {
		return `<C:calendar-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">` + strings.Repeat("<D:href>/a</D:href>", n)
	}
	tests := []struct {
		name, method, body string
		want               int
		data               bool
	}{
		{"empty propfind asks for everything", "PROPFIND", "", 0, true},
		{"etags only", "PROPFIND", `<D:propfind xmlns:D="DAV:"><D:prop><D:getetag/></D:prop></D:propfind>`, 0, false},
		{"allprop", "PROPFIND", `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, 0, true},
		{"query with data", "REPORT", query + `<D:prop><C:calendar-data/></D:prop></C:calendar-query>`, 0, true},
		{"hrefs at the limit", "REPORT", multiget(maxHrefs), 0, false},
		{"hrefs over the limit", "REPORT", multiget(maxHrefs + 1), 403, false},
		{"filters over the limit", "REPORT", query + strings.Repeat(`<C:comp-filter name="VTODO"/>`, maxFilters+1), 403, false},
		{"elements over the limit", "PROPFIND", `<D:propfind xmlns:D="DAV:"><D:prop>` + strings.Repeat("<D:a/>", maxElements), 403, false},
		{"long name", "PROPFIND", `<D:propfind xmlns:D="DAV:"><D:prop><D:` + strings.Repeat("a", maxNameLen+1) + `/>`, 403, false},
		{"long namespace", "PROPFIND", `<D:propfind xmlns:D="DAV:"><a xmlns="` + strings.Repeat("a", maxNameLen+1) + `"/>`, 403, false},
		{"object at the limit", "PUT", strings.Repeat("x", MaxObjectBytes), 0, true},
		{"object over the limit", "PUT", strings.Repeat("x", MaxObjectBytes+1), 413, true},
		{"object of many lines", "PUT", strings.Repeat("A:1\n", maxObjectCost/256), 413, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, done, _ := enter(t, New(), "a", tc.method)
			defer done()
			rec := httptest.NewRecorder()
			ok := Inspect(rec, r, []byte(tc.body))
			if ok != (tc.want == 0) || (!ok && rec.Code != tc.want) {
				t.Fatalf("ok = %v, status = %d, want %d", ok, rec.Code, tc.want)
			}
			if ok && WantsData(r.Context()) != tc.data {
				t.Errorf("WantsData = %v, want %v", !tc.data, tc.data)
			}
		})
	}
}

func TestCostCountsPropertiesNotFolds(t *testing.T) {
	folded := bytes.Repeat([]byte("0123456789\r\n "), 100)
	short := bytes.Repeat([]byte("A:1\r\n"), 260)
	if f, s := Cost(folded), Cost(short); f != int64(len(folded)) || s < 50*int64(len(short)) {
		t.Errorf("folded %d of %d bytes, short %d of %d bytes", f, len(folded), s, len(short))
	}
}
