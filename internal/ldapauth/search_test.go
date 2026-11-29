package ldapauth

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/ldapauth/ldaptest"
)

func person(uid string, mails []string, name string) ldaptest.Entry {
	attrs := map[string][]string{"mail": mails, "objectClass": {"person"}}
	if name != "" {
		attrs["displayName"] = []string{name}
	}
	return ldaptest.Entry{DN: "uid=" + uid + "," + baseDN, Attrs: attrs}
}

func twoDomains() []ldaptest.Entry {
	return []ldaptest.Entry{
		{DN: svcDN, Password: svcPass},
		person("anna", []string{"anna@a.test"}, "Anna A"),
		person("anton", []string{"Anton@A.test"}, "Anton A"),
		person("beate", []string{"beate@b.test"}, "Beate B"),
		// An entry with an address on each domain is offered under the one
		// on the searched domain only.
		person("multi", []string{"an.multi@b.test", "an.multi@a.test"}, "Multi M"),
		// Newlines in a display name never reach a caller.
		person("nl", []string{"an.nl@a.test"}, "Evil\r\nNOTE:x"),
	}
}

func mails(hits []Hit) []string {
	var out []string
	for _, h := range hits {
		out = append(out, h.Mail)
	}
	return out
}

func sameSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	m := map[string]int{}
	for _, g := range got {
		m[g]++
	}
	for _, w := range want {
		m[w]--
	}
	for _, n := range m {
		if n != 0 {
			return false
		}
	}
	return true
}

func TestSearchScopesToDomain(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		t.Run(fmt.Sprintf("server ignores filter=%v", ignore), func(t *testing.T) {
			var opts []ldaptest.Option
			if ignore {
				opts = append(opts, ldaptest.WithIgnoreFilter())
			}
			srv := ldaptest.New(t, twoDomains(), opts...)
			d, _ := newDir(t, srv, nil)
			got, err := d.Search("a.test", "an", 10)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"anna@a.test", "anton@a.test", "an.multi@a.test", "an.nl@a.test"}
			for _, h := range got {
				if !strings.HasSuffix(h.Mail, "@a.test") {
					t.Fatalf("hit %q is not on a.test", h.Mail)
				}
			}
			if !ignore && !sameSet(mails(got), want) {
				t.Fatalf("hits = %v, want %v", mails(got), want)
			}
			for _, h := range got {
				if strings.ContainsAny(h.DisplayName, "\r\n") {
					t.Fatalf("display name %q holds a line break", h.DisplayName)
				}
			}
			b, err := d.Search("b.test", "be", 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range b {
				if !strings.HasSuffix(h.Mail, "@b.test") {
					t.Fatalf("b.test hit %q is on another domain", h.Mail)
				}
			}
			if !ignore && !sameSet(mails(b), []string{"beate@b.test"}) {
				t.Fatalf("b hits = %v", mails(b))
			}
		})
	}
}

func TestSearchEscapesQuery(t *testing.T) {
	tests := []struct {
		name, q  string
		wantPart string
	}{
		{"star", "a*b", `a\2ab`},
		{"open paren", "a(b", `a\28b`},
		{"close paren", "a)b", `a\29b`},
		{"backslash", `a\b`, `a\5cb`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := ldaptest.New(t, twoDomains())
			d, _ := newDir(t, srv, nil)
			if _, err := d.Search("a.test", tt.q, 10); err != nil {
				t.Fatal(err)
			}
			var filter string
			for _, o := range srv.Ops() {
				if strings.HasPrefix(o, "search:") {
					filter = o
				}
			}
			if !strings.Contains(filter, tt.wantPart) {
				t.Fatalf("filter %q does not carry %q", filter, tt.wantPart)
			}
			// The injected characters must not have become filter syntax:
			// exactly the five groups the code builds.
			_, body, _ := strings.Cut(filter, ":sub:")
			if strings.Count(body, "=") != 5 || strings.Count(body, "(") != 9 {
				t.Fatalf("filter %q has a different shape than the template", filter)
			}
		})
	}
}

func TestSearchRefusesBadQueriesWithoutNetwork(t *testing.T) {
	tests := []struct{ name, domain, q string }{
		{"one rune", "a.test", "a"},
		{"empty", "a.test", ""},
		{"nul", "a.test", "an\x00"},
		{"newline", "a.test", "an\n"},
		{"too long", "a.test", strings.Repeat("a", 65)},
		{"bad utf8", "a.test", "a\xff\xfe"},
		{"no domain", "", "anna"},
		{"domain with at", "x@a.test", "anna"},
		{"domain with star", "*", "anna"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := ldaptest.New(t, twoDomains())
			d, lb := newDir(t, srv, nil)
			hits, err := d.Search(tt.domain, tt.q, 10)
			if err != nil || len(hits) != 0 {
				t.Fatalf("hits=%v err=%v, want neither", hits, err)
			}
			if ops := srv.Ops(); len(ops) != 0 {
				t.Fatalf("server saw %v", ops)
			}
			if lb.String() != "" {
				t.Fatalf("logged %q", lb.String())
			}
		})
	}
}

func TestSearchSendsSizeLimit(t *testing.T) {
	srv := ldaptest.New(t, twoDomains())
	d, _ := newDir(t, srv, nil)
	if _, err := d.Search("a.test", "an", 10); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ListDomain("a.test", 0); err != nil {
		t.Fatal(err)
	}
	got := srv.SizeLimits()
	// The service bind has no search; the two searches carry the bounds.
	if len(got) != 2 || got[0] != galFetchLimit || got[1] != MaxDomainEntries {
		t.Fatalf("size limits = %v, want [%d %d]", got, galFetchLimit, MaxDomainEntries)
	}
}

func TestSearchTimeLimit(t *testing.T) {
	tests := []struct {
		timeout string
		want    int64
	}{
		{"100ms", 1},
		{"999ms", 1},
		{"1s", 1},
		{"1500ms", 2},
		{"10s", 10},
	}
	for _, tt := range tests {
		t.Run(tt.timeout, func(t *testing.T) {
			d, err := time.ParseDuration(tt.timeout)
			if err != nil {
				t.Fatal(err)
			}
			if got := searchTimeLimit(d); int64(got) != tt.want {
				t.Fatalf("searchTimeLimit(%s) = %d, want %d", tt.timeout, got, tt.want)
			}
			// What the server receives on both directory searches.
			srv := ldaptest.New(t, twoDomains())
			dir, _ := newDir(t, srv, func(c *config.LDAPConfig) { c.RequestTimeout = tt.timeout })
			if dir.requestTimeout != d {
				t.Fatalf("request timeout = %v, want %v", dir.requestTimeout, d)
			}
			if _, err := dir.Search("a.test", "an", 10); err != nil {
				t.Fatal(err)
			}
			if _, err := dir.ListDomain("a.test", 0); err != nil {
				t.Fatal(err)
			}
			got := srv.TimeLimits()
			if len(got) != 2 || got[0] != tt.want || got[1] != tt.want {
				t.Fatalf("time limits sent = %v, want [%d %d]", got, tt.want, tt.want)
			}
		})
	}
}

func TestSearchSizeLimitUsesPartialResults(t *testing.T) {
	entries := []ldaptest.Entry{{DN: svcDN, Password: svcPass}}
	for i := range 30 {
		entries = append(entries, person(fmt.Sprintf("user%02d", i), []string{fmt.Sprintf("user%02d@a.test", i)}, ""))
	}
	srv := ldaptest.New(t, entries)
	d, lb := newDir(t, srv, nil)
	hits, err := d.Search("a.test", "us", 20)
	if err != nil {
		t.Fatalf("size limit is not an outage: %v", err)
	}
	if len(hits) != galFetchLimit {
		t.Fatalf("got %d hits, want the %d that arrived", len(hits), galFetchLimit)
	}
	if !strings.Contains(lb.String(), "directory search truncated") {
		t.Fatalf("truncation was not logged: %q", lb.String())
	}
	// And the directory is still asked afterwards.
	if _, err := d.Search("a.test", "user1", 5); err != nil {
		t.Fatalf("directory skipped after a size limit: %v", err)
	}
}

func TestSearchCacheTTL(t *testing.T) {
	srv := ldaptest.New(t, twoDomains())
	d, _ := newDir(t, srv, nil)
	clock := time.Unix(1_700_000_000, 0)
	d.SetClock(func() time.Time { return clock })

	searches := func() int { return countPrefix(srv.Ops(), "search:") }
	for range 3 {
		if _, err := d.Search("a.test", "an", 10); err != nil {
			t.Fatal(err)
		}
	}
	if n := searches(); n != 1 {
		t.Fatalf("%d searches for 3 identical lookups, want 1", n)
	}
	// Another case of the same query shares the entry; another domain and
	// another query do not.
	if _, err := d.Search("a.test", "AN", 10); err != nil {
		t.Fatal(err)
	}
	if n := searches(); n != 1 {
		t.Fatalf("%d searches after a case change, want 1", n)
	}
	if _, err := d.Search("b.test", "an", 10); err != nil {
		t.Fatal(err)
	}
	if n := searches(); n != 2 {
		t.Fatalf("%d searches after another domain, want 2", n)
	}
	clock = clock.Add(SearchTTL - time.Second)
	if _, err := d.Search("a.test", "an", 10); err != nil {
		t.Fatal(err)
	}
	if n := searches(); n != 2 {
		t.Fatalf("%d searches just inside the TTL, want 2", n)
	}
	clock = clock.Add(2 * time.Second)
	if _, err := d.Search("a.test", "an", 10); err != nil {
		t.Fatal(err)
	}
	if n := searches(); n != 3 {
		t.Fatalf("%d searches after the TTL, want 3", n)
	}
}

func TestSearchOutageBackoffAndLogOnce(t *testing.T) {
	srv := ldaptest.New(t, twoDomains())
	d, lb := newDir(t, srv, func(c *config.LDAPConfig) { c.BindPassword = "wrong" })
	clock := time.Unix(1_700_000_000, 0)
	d.SetClock(func() time.Time { return clock })
	failures := func() int { return strings.Count(lb.String(), "ldap: directory search unavailable") }
	binds := func() int { return countPrefix(srv.Ops(), "bind:") }

	if _, err := d.Search("a.test", "an", 10); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if failures() != 1 || binds() != 1 {
		t.Fatalf("failures=%d binds=%d after the first outage", failures(), binds())
	}
	// Inside the backoff window the directory is not asked, for any query,
	// and nothing more is logged.
	clock = clock.Add(10 * time.Second)
	for _, q := range []string{"an", "be", "xy"} {
		if _, err := d.Search("a.test", q, 10); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v", err)
		}
	}
	if failures() != 1 || binds() != 1 {
		t.Fatalf("failures=%d binds=%d inside the backoff, want 1 and 1", failures(), binds())
	}
	// After the backoff it is asked again; the log stays quiet until the
	// interval has passed.
	clock = clock.Add(searchBackoff)
	_, _ = d.Search("a.test", "an", 10)
	if binds() != 2 || failures() != 1 {
		t.Fatalf("binds=%d failures=%d after the backoff, want 2 and 1", binds(), failures())
	}
	clock = clock.Add(logInterval)
	_, _ = d.Search("a.test", "an", 10)
	if failures() != 2 {
		t.Fatalf("failures = %d after the log interval, want 2", failures())
	}
	// The log names the host and step only.
	for _, secret := range []string{"wrong", svcPass, svcDN, "a.test", "an"} {
		if strings.Contains(strings.ReplaceAll(lb.String(), "unavailable", ""), "="+secret) {
			t.Fatalf("log leaks %q: %s", secret, lb.String())
		}
	}
	if !strings.Contains(lb.String(), "step=service_bind") || !strings.Contains(lb.String(), "host=127.0.0.1") {
		t.Fatalf("log lacks host and step: %s", lb.String())
	}

	// An error is never cached: once the password is right the same query
	// is answered by the directory.
	d.cfg.BindPassword = svcPass
	clock = clock.Add(searchBackoff + time.Second)
	hits, err := d.Search("a.test", "an", 10)
	if err != nil || len(hits) == 0 {
		t.Fatalf("hits=%v err=%v after recovery", hits, err)
	}
}

func TestSearchDoesNotShareLoginCapacity(t *testing.T) {
	srv := ldaptest.New(t, append(people(), twoDomains()[1:]...))
	d, lb := newDir(t, srv, nil)

	// Every search slot is taken: a search is refused without a connection
	// or a log line (busy is not an outage), and it does not start the
	// backoff for the next one.
	for range cap(d.searchSem) {
		d.searchSem <- struct{}{}
	}
	if _, err := d.Search("a.test", "an", 10); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v with every search slot taken", err)
	}
	if len(srv.Ops()) != 0 || lb.String() != "" {
		t.Fatalf("busy search touched the server or the log: ops=%v log=%q", srv.Ops(), lb.String())
	}
	// Logins use their own capacity and still work.
	if _, err := d.Verify("alice@example.com", "alice-pw"); err != nil {
		t.Fatalf("login with the search slots taken: %v", err)
	}
	if len(d.sem) != 0 {
		t.Fatalf("login slots still held: %d", len(d.sem))
	}
	// The reverse: every login slot taken does not stop a search.
	for range cap(d.searchSem) {
		<-d.searchSem
	}
	for range cap(d.sem) {
		d.sem <- struct{}{}
	}
	if _, err := d.Search("a.test", "an", 10); err != nil {
		t.Fatalf("search with every login slot taken: %v", err)
	}
}

func TestSearchUserBaseMissingIsEmptyNotOutage(t *testing.T) {
	srv := ldaptest.New(t, []ldaptest.Entry{{DN: svcDN, Password: svcPass}})
	d, _ := newDir(t, srv, nil)
	hits, err := d.Search("a.test", "an", 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("hits=%v err=%v", hits, err)
	}
	// Not an outage: the next search is asked at once.
	if _, err := d.Search("a.test", "be", 10); err != nil {
		t.Fatal(err)
	}
	if n := countPrefix(srv.Ops(), "search:"); n != 2 {
		t.Fatalf("%d searches, want 2", n)
	}
}

func TestHitCacheBoundAndSingleflight(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }
	c := &hitCache{max: 3}
	for i := range 10 {
		key := fmt.Sprintf("k%d", i)
		if _, err := c.do(clock, key, func() ([]Hit, error) { return []Hit{{Mail: key}}, nil }); err != nil {
			t.Fatal(err)
		}
		if n := c.size(); n > 3 {
			t.Fatalf("cache holds %d entries after %d inserts, max 3", n, i+1)
		}
	}
	// Expired entries go before live ones.
	c = &hitCache{max: 2}
	for _, k := range []string{"old", "newer"} {
		_, _ = c.do(clock, k, func() ([]Hit, error) { return nil, nil })
		now = now.Add(SearchTTL - time.Minute)
	}
	_, _ = c.do(clock, "third", func() ([]Hit, error) { return nil, nil })
	c.mu.Lock()
	_, oldKept := c.m["old"]
	_, newerKept := c.m["newer"]
	c.mu.Unlock()
	if oldKept || !newerKept {
		t.Fatalf("eviction kept old=%v newer=%v, want the expired one dropped", oldKept, newerKept)
	}

	// One round trip for concurrent identical lookups, and an error is not
	// stored.
	c = &hitCache{max: 3}
	var calls int
	var cmu sync.Mutex
	entered, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = c.do(clock, "k", func() ([]Hit, error) {
			cmu.Lock()
			calls++
			cmu.Unlock()
			close(entered)
			<-release
			return nil, ErrUnavailable
		})
	}()
	<-entered
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.do(clock, "k", func() ([]Hit, error) {
				cmu.Lock()
				calls++
				cmu.Unlock()
				return nil, nil
			})
			if !errors.Is(err, ErrUnavailable) {
				t.Errorf("waiter err = %v, want the shared failure", err)
			}
		}()
	}
	// Give the waiters time to reach the in-flight entry.
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls != 1 {
		t.Fatalf("%d fetches for concurrent identical lookups, want 1", calls)
	}
	if c.size() != 0 {
		t.Fatal("a failed lookup was cached")
	}
}
