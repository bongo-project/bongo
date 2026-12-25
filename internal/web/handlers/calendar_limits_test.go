package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/imip"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestFreeBusyRangeAndRate(t *testing.T) {
	env := newQuotaEnv(t)
	h := NewCalendarHandler(env.events, env.calendars, nil)
	lim := &countLimiter{left: 1}
	h.SetFreeBusyLimiter(lim)
	get := func(start, end string) int {
		req := httptest.NewRequest("GET", "/calendar/freebusy?user=u1&start="+start+"&end="+end, nil)
		rr := httptest.NewRecorder()
		h.FreeBusy(rr, req.WithContext(middleware.WithUserContext(req.Context(), "u1", "u1@x.com")))
		return rr.Code
	}
	year := fmt.Sprint(maxFreeBusySeconds)
	for _, tc := range [][2]string{
		{"0", "253402300799"}, {"0", fmt.Sprint(maxFreeBusySeconds + 1)}, {"5", "5"}, {"6", "5"},
		{"-9223372036854775808", "9223372036854775807"},
	} {
		if code := get(tc[0], tc[1]); code != http.StatusBadRequest {
			t.Errorf("%s to %s: %d, want 400", tc[0], tc[1], code)
		}
	}
	if code := get("0", year); code != 200 {
		t.Errorf("one year: %d, want 200", code)
	}
	if code := get("0", year); code != http.StatusTooManyRequests {
		t.Errorf("over the rate: %d, want 429", code)
	}
}

// The sender of an invitation chooses its times; the conflict check looks at
// the first days only.
func TestInviteConflictsLookAtTheFirstDays(t *testing.T) {
	env := newQuotaEnv(t)
	h := NewCalendarHandler(env.events, env.calendars, nil)
	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for title, days := range map[string]int{"near": 30, "far": 32} {
		at := start.AddDate(0, 0, days).Unix()
		if _, err := env.events.Create("u1", &bongov1.Event{Title: title, StartTime: at, EndTime: at + 3600}); err != nil {
			t.Fatal(err)
		}
	}
	st := &inviteState{inv: &imip.Invite{UID: "x", Event: &bongov1.Event{StartTime: start.Unix(), EndTime: start.AddDate(7000, 0, 0).Unix()}}}
	got := h.inviteConflicts("u1", st, time.UTC)
	if len(got) != 1 || got[0].Title != "near" {
		t.Errorf("conflicts = %+v, want the near event only", got)
	}
}

// Fifty far instants of an hourly series cost one bounded walk of its rule.
func TestApplyReplyFarInstantsAreCheap(t *testing.T) {
	e := newReplyEnv(t)
	e.seed(t, seed{rrule: "FREQ=HOURLY", seq: 1})
	var far []replyOverride
	for i := range 50 {
		rid := time.Date(9000+i, 1, 1, 9, 0, 0, 0, time.UTC).Format("20060102T150405Z")
		far = append(far, replyOverride{rid: rid, seq: 1, attendees: bobAnswer("DECLINED")})
	}
	ev := e.get(t, quotaUser)
	began := time.Now()
	store.FindOccurrence(ev, far[0].rid)
	one := time.Since(began)
	began = time.Now()
	e.apply(replyBob, replyOpts{noMaster: true, overrides: far})
	if all := time.Since(began); all > 10*one+time.Second {
		t.Errorf("fifty lookups took %v, one takes %v", all, one)
	}
	if n := e.writes.n.Load(); n != 0 {
		t.Errorf("writes = %d, want none", n)
	}
}

func TestFeedCache(t *testing.T) {
	ctx := context.Background()
	builds := 0
	build := func(size int) func(context.Context) (*builtFeed, error) {
		return func(context.Context) (*builtFeed, error) {
			builds++
			return &builtFeed{body: make([]byte, size), etag: fmt.Sprint(builds)}, nil
		}
	}
	key := func(cal string) feedKey { return feedKey{"o", cal, false} }

	c := newFeedCache(time.Hour)
	first, _ := c.get(ctx, key("a"), build(10))
	again, _ := c.get(ctx, key("a"), build(10))
	if builds != 1 || again.etag != first.etag {
		t.Errorf("built %d times, want once", builds)
	}
	if busy, _ := c.get(ctx, feedKey{"o", "a", true}, build(10)); busy.etag == first.etag {
		t.Error("the busy-only feed was answered with the full one")
	}
	if _, err := c.get(ctx, key("bad"), func(context.Context) (*builtFeed, error) { return nil, errFeedTooLarge }); !errors.Is(err, errFeedTooLarge) {
		t.Errorf("err = %v", err)
	}

	// Over the size limit the oldest goes.
	c = newFeedCache(time.Hour)
	for _, cal := range []string{"a", "b", "c"} {
		if _, err := c.get(ctx, key(cal), build(maxFeedCacheBytes/2)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	if c.fresh(key("a")) != nil || c.fresh(key("c")) == nil || c.bytes != maxFeedCacheBytes {
		t.Errorf("kept %d feeds, %d bytes", len(c.feeds), c.bytes)
	}
	// One that does not fit is served and not kept.
	if f, err := c.get(ctx, key("big"), build(maxFeedCacheBytes+1)); err != nil || f == nil || c.fresh(key("big")) != nil {
		t.Errorf("large feed: %v", err)
	}

	// Out of date.
	c = newFeedCache(0)
	builds = 0
	_, _ = c.get(ctx, key("a"), build(10))
	_, _ = c.get(ctx, key("a"), build(10))
	if builds != 2 || c.bytes != 10 {
		t.Errorf("built %d times, %d bytes kept", builds, c.bytes)
	}

	// A request that goes away while it waits for its turn is not built.
	for range maxFeedBuilds {
		c.builds <- struct{}{}
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.get(gone, key("a"), build(10)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want canceled", err)
	}
}

// A feed that would be too large is refused, and says nothing about why.
func TestFeedTooLarge(t *testing.T) {
	e := newPubEnv(t)
	token := e.publish(t, "default", publishDetailFull)
	raw := []byte("BEGIN:VCALENDAR\r\n" + strings.Repeat("A:1\r\n", 1<<18))
	if _, err := e.events.Create(pubOwner, &bongov1.Event{Guid: "big", CalendarId: "default", IcalRaw: raw}); err != nil {
		t.Fatal(err)
	}
	if rr := e.get(pubOwner, "default", token, "", nil); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rr.Code)
	}
}

// Many large groups build in time that grows with their members, not with the
// square of them.
func TestImportGroupsBuildOnce(t *testing.T) {
	e := newIOEnv(t, nil)
	var b, members strings.Builder
	const people = 3000
	for i := range people {
		fmt.Fprintf(&b, "dn: cn=P%d,mail=p%d@example.test\nobjectclass: person\ncn: P%d\nmail: p%d@example.test\n\n", i, i, i, i)
		fmt.Fprintf(&members, "member: cn=P%d,mail=p%d@example.test\n", i, i)
	}
	for g := range 5 {
		fmt.Fprintf(&b, "dn: cn=G%d\nobjectclass: groupOfNames\ncn: G%d\n%s\n", g, g, members.String())
	}
	began := time.Now()
	rr := e.doImport(t, b.String(), "")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", rr.Code)
	}
	if d := time.Since(began); d > 20*time.Second {
		t.Errorf("took %v", d)
	}
}

// A guest of one occurrence only can answer for it.
func TestApplyReplyGuestOfOneOccurrence(t *testing.T) {
	e := newReplyEnv(t)
	e.seed(t, seed{rrule: "FREQ=WEEKLY", seq: 1, noBob: true, override: replyRID2})
	e.apply(replyBob, replyOpts{noMaster: true, overrides: []replyOverride{{rid: replyRID2, seq: 2, attendees: bobAnswer("ACCEPTED")}}})
	if got := rawPartstatAt(t, e.get(t, quotaUser).IcalRaw, replyRID2, replyBob); got != "ACCEPTED" {
		t.Errorf("bob = %q, want ACCEPTED", got)
	}
}

// Publishing with fewer details takes effect at once, whatever is cached.
func TestFeedDetailChangeIsImmediate(t *testing.T) {
	e := newPubEnv(t)
	if _, err := e.events.Create(pubOwner, &bongov1.Event{Guid: "e1", CalendarId: "default", Title: "Secret plan", StartTime: 1000, EndTime: 2000}); err != nil {
		t.Fatal(err)
	}
	token := e.publish(t, "default", publishDetailFull)
	if rr := e.get(pubOwner, "default", token, "", nil); !strings.Contains(rr.Body.String(), "Secret plan") {
		t.Fatalf("full feed: %d %s", rr.Code, rr.Body.String())
	}
	token = e.publish(t, "default", publishDetailBusy)
	if rr := e.get(pubOwner, "default", token, "", nil); rr.Code != 200 || strings.Contains(rr.Body.String(), "Secret plan") {
		t.Errorf("busy feed: %d %s", rr.Code, rr.Body.String())
	}
}
