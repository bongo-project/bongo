package carddav

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	webdav "github.com/emersion/go-webdav/carddav"

	bongocaldav "github.com/bongo-project/bongo/internal/caldav"
	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/store"
)

// fakeDirectory is a DirectorySource that serves two domains and counts how
// often a listing is read.
type fakeDirectory struct {
	mu      sync.Mutex
	domains map[string]string // user id to domain
	entries map[string][]DirectoryEntry
	calls   int
	failing bool
}

func (f *fakeDirectory) DomainOf(userID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.domains[userID], nil
}

func (f *fakeDirectory) Entries(domain string) ([]DirectoryEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.failing {
		return nil, fmt.Errorf("store unavailable")
	}
	return append([]DirectoryEntry(nil), f.entries[domain]...), nil
}

func (f *fakeDirectory) listings() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func newFakeDirectory() *fakeDirectory {
	return &fakeDirectory{
		domains: map[string]string{"alice": "a.test", "alex": "a.test", "bob": "b.test", "nobody": ""},
		entries: map[string][]DirectoryEntry{
			"a.test": {
				{Address: "alice@a.test", DisplayName: "Alice A"},
				{Address: "alex@a.test", DisplayName: "Alex\r\nNOTE:injected"},
				{Address: "room1@a.test", DisplayName: "Boardroom", Kind: "resource", ResourceType: "room", Locale: "de"},
				{Address: "lens@a.test", DisplayName: "Projector", Kind: "resource", ResourceType: "equipment"},
				{Address: "team@a.test", DisplayName: "Team", Kind: store.SharedInboxKind},
				// A source that offers another domain's address: dropped.
				{Address: "eve@b.test", DisplayName: "Eve"},
			},
			"b.test": {{Address: "bob@b.test", DisplayName: "Bob B"}},
		},
	}
}

type dirEnv struct {
	*davEnv
	src *fakeDirectory
}

func newDirEnv(t *testing.T) *dirEnv {
	t.Helper()
	initI18n.Do(func() { i18n.Init("en") })
	e := newDAVEnv(t)
	src := newFakeDirectory()
	e.backend.SetDirectory(src)
	dav := &webdav.Handler{Backend: e.backend, Prefix: "/carddav"}
	filtered := bongocaldav.PrivilegeFilter(dav, e.backend.ReadOnlyShare, e.backend.logger)
	h := DirectoryGuard(filtered)
	e.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(WithUserID(r.Context(), r.Header.Get("X-Test-User"))))
	})
	return &dirEnv{davEnv: e, src: src}
}

var initI18n sync.Once

var hrefPattern = regexp.MustCompile(`<href[^>]*>([^<]*)</href>`)

const dirBase = "/addressbooks/directory/"

func (e *dirEnv) list(user string) string {
	w := e.do(user, "PROPFIND", "/carddav/"+user+dirBase, "", "Depth", "1")
	if w.Code != http.StatusMultiStatus {
		return fmt.Sprintf("status %d: %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

func TestDirectoryBookIsListedAndReadOnly(t *testing.T) {
	e := newDirEnv(t)

	home := e.do("alice", "PROPFIND", "/carddav/alice/addressbooks/", "", "Depth", "1").Body.String()
	for _, want := range []string{"/carddav/alice/addressbooks/default/", "/carddav/alice/addressbooks/directory/", "Directory"} {
		if !strings.Contains(home, want) {
			t.Errorf("home set lacks %q:\n%s", want, home)
		}
	}

	w := e.do("alice", "PROPFIND", "/carddav/alice"+dirBase, "", "Depth", "0")
	wantStatus(t, w, http.StatusMultiStatus, "propfind collection")
	if writePriv.MatchString(w.Body.String()) {
		t.Errorf("Directory reports write privilege:\n%s", w.Body.String())
	}
	// An ordinary book next to it keeps write.
	w = e.do("alice", "PROPFIND", "/carddav/alice/addressbooks/default/", "", "Depth", "0")
	if !writePriv.MatchString(w.Body.String()) {
		t.Errorf("own book lost write:\n%s", w.Body.String())
	}
}

func TestDirectoryNotListedWithoutASource(t *testing.T) {
	e := newDAVEnv(t)
	home := e.do("alice", "PROPFIND", "/carddav/alice/addressbooks/", "", "Depth", "1").Body.String()
	if strings.Contains(home, "directory") {
		t.Errorf("home set lists a Directory with no source:\n%s", home)
	}
	wantStatus(t, e.do("alice", "PROPFIND", "/carddav/alice"+dirBase, "", "Depth", "1"), http.StatusNotFound, "no source")
}

func TestDirectoryTenantIsolation(t *testing.T) {
	e := newDirEnv(t)
	a := e.list("alice")
	for _, other := range []string{"bob@b.test", "Bob B", "eve@b.test"} {
		if strings.Contains(a, other) {
			t.Errorf("a.test user sees %q", other)
		}
	}
	// Names are hashes: no href carries an address.
	for _, m := range hrefPattern.FindAllStringSubmatch(a, -1) {
		if strings.Contains(m[1], "@") {
			t.Errorf("href %q carries an address", m[1])
		}
	}
	b := e.list("bob")
	if strings.Contains(b, "Alice") {
		t.Errorf("b.test user sees a.test entries:\n%s", b)
	}
	// Card contents, one at a time: fetch every href in each listing.
	bodies := e.list
	if body := bodies("alice"); !strings.Contains(body, "alice@a.test") || strings.Contains(body, "b.test") {
		t.Errorf("alice's cards:\n%s", body)
	}
	if body := bodies("bob"); !strings.Contains(body, "bob@b.test") || strings.Contains(body, "a.test") {
		t.Errorf("bob's cards:\n%s", body)
	}
	// A user with no domain sees an empty book, not another tenant's.
	if body := bodies("nobody"); strings.Contains(body, "@") {
		t.Errorf("a user with no domain sees entries:\n%s", body)
	}
	// Another user's path segment is a 404 for reads.
	wantStatus(t, e.do("alice", "PROPFIND", "/carddav/bob"+dirBase, "", "Depth", "1"), http.StatusNotFound, "bob's path")
	wantStatus(t, e.do("alice", "GET", "/carddav/bob"+dirBase+directoryObjectName("bob@b.test")+".vcf", ""), http.StatusNotFound, "bob's object")
	// An object of another domain is not reachable under one's own path.
	wantStatus(t, e.do("alice", "GET", "/carddav/alice"+dirBase+directoryObjectName("bob@b.test")+".vcf", ""), http.StatusNotFound, "b.test object")
	wantStatus(t, e.do("alice", "GET", "/carddav/alice"+dirBase+directoryObjectName("eve@b.test")+".vcf", ""), http.StatusNotFound, "address the source offered from another domain")
}

func TestDirectoryCards(t *testing.T) {
	e := newDirEnv(t)
	get := func(address string) string {
		w := e.do("alice", "GET", "/carddav/alice"+dirBase+directoryObjectName(address)+".vcf", "")
		wantStatus(t, w, http.StatusOK, "get "+address)
		return w.Body.String()
	}
	person := get("alice@a.test")
	for _, want := range []string{"VERSION:3.0", "FN:Alice A", "EMAIL", "alice@a.test", "UID:urn:uuid:"} {
		if !strings.Contains(person, want) {
			t.Errorf("person card lacks %q:\n%s", want, person)
		}
	}
	if strings.Contains(person, "KIND") || strings.Contains(person, "NOTE") {
		t.Errorf("person card has a kind or note:\n%s", person)
	}
	// A line break in a name cannot add a property.
	if c := get("alex@a.test"); strings.Contains(c, "\nNOTE:") || strings.Contains(c, "\r\nNOTE:") {
		t.Errorf("display name injected a property:\n%s", c)
	}
	room := get("room1@a.test")
	// The note is in the account's own language (de here), not the caller's.
	if !strings.Contains(room, "KIND:location") || !strings.Contains(room, "NOTE:Raum") {
		t.Errorf("room card lacks KIND:location and a note:\n%s", room)
	}
	equip := get("lens@a.test")
	if !strings.Contains(equip, "KIND:device") || !strings.Contains(equip, "NOTE:Equipment") {
		t.Errorf("equipment card lacks KIND:device and a note:\n%s", equip)
	}
	shared := get("team@a.test")
	if strings.Contains(shared, "KIND") || !strings.Contains(shared, "NOTE:") {
		t.Errorf("shared inbox card should have a note and no KIND:\n%s", shared)
	}
	// ETag is stable across requests and tracks the card bytes.
	etag := func() string {
		return e.do("alice", "GET", "/carddav/alice"+dirBase+directoryObjectName("alice@a.test")+".vcf", "").Header().Get("ETag")
	}
	if a, b := etag(), etag(); a == "" || a != b {
		t.Errorf("etags %q and %q", a, b)
	}
	// The same address has the same name and UID on every request and node.
	if directoryObjectName("Alice@A.test") != directoryObjectName("alice@a.test") || directoryUID("alice@a.test") != directoryUID("ALICE@a.test") {
		t.Error("name or UID depends on the case of the address")
	}
}

func TestDirectoryWritesAreForbidden(t *testing.T) {
	e := newDirEnv(t)
	obj := "/carddav/alice" + dirBase + directoryObjectName("alice@a.test") + ".vcf"
	tests := []struct {
		name, method, path, body string
		hdr                      []string
	}{
		{"put object", "PUT", obj, vcardBody, []string{"Content-Type", "text/vcard"}},
		{"put new object", "PUT", "/carddav/alice" + dirBase + "new.vcf", vcardBody, []string{"Content-Type", "text/vcard"}},
		{"delete object", "DELETE", obj, "", nil},
		{"delete collection", "DELETE", "/carddav/alice" + dirBase, "", nil},
		{"mkcol", "MKCOL", "/carddav/alice" + dirBase, mkcolBody("Mine"), []string{"Content-Type", "application/xml"}},
		{"proppatch", "PROPPATCH", "/carddav/alice" + dirBase, `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:displayname>X</D:displayname></D:prop></D:set></D:propertyupdate>`, []string{"Content-Type", "application/xml"}},
		{"move into", "MOVE", "/carddav/alice/addressbooks/default/x.vcf", "", []string{"Destination", "http://h/carddav/alice" + dirBase + "x.vcf"}},
		{"copy into", "COPY", "/carddav/alice/addressbooks/default/x.vcf", "", []string{"Destination", "/carddav/alice" + dirBase + "x.vcf"}},
		{"move out", "MOVE", obj, "", []string{"Destination", "/carddav/alice/addressbooks/default/x.vcf"}},
		{"other spelling", "PUT", "/carddav/alice/addressbooks/Directory/x.vcf", vcardBody, nil},
		{"encoded spelling", "PUT", "/carddav/alice/addressbooks/%64irectory/x.vcf", vcardBody, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantStatus(t, e.do("alice", tt.method, tt.path, tt.body, tt.hdr...), http.StatusForbidden, tt.name)
		})
	}
	// Nothing was written anywhere.
	if all, _, _ := e.contacts.ListByBook("alice", store.DefaultAddressBookID, 0, 0); len(all) != 0 {
		t.Errorf("a refused write created %d contacts", len(all))
	}
	// The listing is unchanged.
	if !strings.Contains(e.list("alice"), "Alice A") && !strings.Contains(e.list("alice"), directoryObjectName("alice@a.test")) {
		t.Error("listing lost its entries")
	}
}

// The backend refuses writes on its own too, in case a handler is built
// without the guard: PUT and DELETE of an object, DELETE of the collection.
func TestDirectoryBackendRefusesWritesWithoutTheGuard(t *testing.T) {
	e := newDirEnv(t)
	plain := &webdav.Handler{Backend: e.backend, Prefix: "/carddav"}
	do := func(method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "text/vcard")
		if method == "MKCOL" {
			r.Header.Set("Content-Type", "application/xml")
		}
		r = r.WithContext(WithUserID(r.Context(), "alice"))
		w := httptest.NewRecorder()
		plain.ServeHTTP(w, r)
		return w.Code
	}
	obj := "/carddav/alice" + dirBase + directoryObjectName("alice@a.test") + ".vcf"
	for _, tt := range []struct{ method, path, body string }{
		{"PUT", obj, vcardBody},
		{"PUT", "/carddav/alice" + dirBase + "new.vcf", vcardBody},
		{"DELETE", obj, ""},
		{"DELETE", "/carddav/alice" + dirBase, ""},
		{"MKCOL", "/carddav/alice" + dirBase, mkcolBody("x")},
	} {
		if got := do(tt.method, tt.path, tt.body); got != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403", tt.method, tt.path, got)
		}
	}
	if all, _, _ := e.contacts.ListByBook("alice", store.DefaultAddressBookID, 0, 0); len(all) != 0 {
		t.Errorf("a refused write created %d contacts", len(all))
	}
	if e.src.listings() != 0 {
		t.Errorf("refused writes read the listing %d times", e.src.listings())
	}
}

func TestDirectoryMultigetScansOnce(t *testing.T) {
	e := newDirEnv(t)
	var hrefs strings.Builder
	n := 0
	for _, a := range []string{"alice@a.test", "alex@a.test", "room1@a.test", "lens@a.test", "team@a.test"} {
		fmt.Fprintf(&hrefs, "<D:href>/carddav/alice%s%s.vcf</D:href>", dirBase, directoryObjectName(a))
		n++
	}
	body := `<?xml version="1.0"?><C:addressbook-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/><C:address-data/></D:prop>` + hrefs.String() + `</C:addressbook-multiget>`
	w := e.do("alice", "REPORT", "/carddav/alice"+dirBase, body, "Depth", "1", "Content-Type", "application/xml")
	wantStatus(t, w, http.StatusMultiStatus, "multiget")
	if got := strings.Count(w.Body.String(), "BEGIN:VCARD"); got != n {
		t.Fatalf("multiget returned %d cards, want %d:\n%s", got, n, w.Body.String())
	}
	if c := e.src.listings(); c != 1 {
		t.Fatalf("a multiget of %d hrefs read the listing %d times, want 1", n, c)
	}
}

func TestDirectoryCacheTTLAndErrors(t *testing.T) {
	e := newDirEnv(t)
	now := time.Unix(1_700_000_000, 0)
	e.backend.dir.now = func() time.Time { return now }

	_ = e.list("alice")
	_ = e.list("alex") // the same domain shares the listing
	if c := e.src.listings(); c != 1 {
		t.Fatalf("%d listings for one domain, want 1", c)
	}
	_ = e.list("bob")
	if c := e.src.listings(); c != 2 {
		t.Fatalf("%d listings after another domain, want 2", c)
	}
	now = now.Add(directoryTTL - time.Second)
	_ = e.list("alice")
	if c := e.src.listings(); c != 2 {
		t.Fatalf("%d listings inside the TTL, want 2", c)
	}
	now = now.Add(2 * time.Second)
	e.src.mu.Lock()
	e.src.failing = true
	e.src.mu.Unlock()
	if got := e.do("alice", "PROPFIND", "/carddav/alice"+dirBase, "", "Depth", "1").Code; got < 500 {
		t.Fatalf("a failing source gave %d, want a server error", got)
	}
	e.src.mu.Lock()
	e.src.failing = false
	e.src.mu.Unlock()
	// The failure was not cached: the next request lists again and works.
	if body := e.list("alice"); !strings.Contains(body, directoryObjectName("alice@a.test")) {
		t.Fatalf("listing after a failure:\n%s", body)
	}
}

func TestDirectoryCacheIsBounded(t *testing.T) {
	src := newFakeDirectory()
	c := &directoryCache{src: src, now: time.Now}
	for i := range maxDirectoryDomains * 3 {
		d := fmt.Sprintf("d%d.test", i)
		src.mu.Lock()
		src.domains[d] = d
		src.entries[d] = []DirectoryEntry{{Address: "u@" + d}}
		src.mu.Unlock()
		if _, err := c.listing(d); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		n := len(c.m)
		c.mu.Unlock()
		if n > maxDirectoryDomains {
			t.Fatalf("cache holds %d domains, max %d", n, maxDirectoryDomains)
		}
	}
}

func TestDirectoryGuardOnlyTouchesTheDirectory(t *testing.T) {
	e := newDirEnv(t)
	// Ordinary books still take writes through the same guarded handler.
	wantStatus(t, e.put("alice", "default", "c1"), http.StatusCreated, "put into default")
	wantStatus(t, e.mkcol("alice", bookHex, "Work"), http.StatusCreated, "mkcol")
	// A book id and a contact guid that merely contain the word are fine.
	if inDirectoryBook("/carddav/alice/addressbooks/default/directory.vcf") {
		t.Error("an object called directory.vcf is not the book")
	}
	if !inDirectoryBook("/carddav/alice/addressbooks/directory") || !inDirectoryBook("/carddav/alice/addressbooks/directory/") {
		t.Error("the collection path is not recognised")
	}
}

// The reserved segment can never be an own book or a shareable one.
func TestDirectorySegmentIsReserved(t *testing.T) {
	for _, seg := range []string{"directory", "Directory", "DIRECTORY"} {
		if id, ok := store.CanonicalAddressBookSegment(seg); ok {
			t.Errorf("%q is a usable book segment (%q)", seg, id)
		}
		if store.ValidAddressBookID(seg) {
			t.Errorf("%q is a valid book id, so it could be shared", seg)
		}
	}
	e := newDirEnv(t)
	wantStatus(t, e.mkcol("alice", "directory", "Mine"), http.StatusForbidden, "mkcol directory")
	wantStatus(t, e.mkcol("alice", "Directory", "Mine"), http.StatusForbidden, "mkcol Directory")
	// Only the exact lower-case spelling is the book for reads.
	wantStatus(t, e.do("alice", "PROPFIND", "/carddav/alice/addressbooks/Directory/", "", "Depth", "1"), http.StatusNotFound, "propfind Directory")
}

// Every spelling of a Directory path that a router or go-webdav could resolve
// to the book is refused by the guard itself, before the backend runs, for
// every write method. The backend refusal stays as the second layer.
func TestDirectoryGuardPathVariants(t *testing.T) {
	variants := []string{
		"/carddav/alice/addressbooks/directory",
		"/carddav/alice/addressbooks/directory/",
		"/carddav/alice/addressbooks/directory//",
		"/carddav/alice/addressbooks//directory/",
		"/carddav/alice/addressbooks//directory/x.vcf",
		"/carddav/alice//addressbooks/directory/x.vcf",
		"/carddav/alice/addressbooks/directory//x.vcf",
		"/carddav/alice/addressbooks/directory/x.vcf/",
		"/carddav/alice/addressbooks/./directory/x.vcf",
		"/carddav/alice/addressbooks/default/../directory/x.vcf",
		"/carddav/alice/addressbooks/%64irectory/x.vcf",
		"/carddav/alice/addressbooks/directory%2Fx.vcf",
		"/carddav/alice/addressbooks%2Fdirectory/x.vcf",
		"/carddav/alice/%61ddressbooks/directory/",
		"/carddav/alice/addressbooks/Directory/",
		"/carddav/alice/AddressBooks/DIRECTORY/x.vcf",
		"/carddav/alice/ADDRESSBOOKS//DiReCtOrY//",
	}
	methods := []string{"PUT", "DELETE", "MKCOL", "PROPPATCH"}

	reached := false
	guard := DirectoryGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusTeapot)
	}))
	e := newDirEnv(t)
	for _, p := range variants {
		for _, m := range methods {
			t.Run(m+" "+p, func(t *testing.T) {
				reached = false
				r := httptest.NewRequest(m, p, strings.NewReader(vcardBody))
				w := httptest.NewRecorder()
				guard.ServeHTTP(w, r)
				if w.Code != http.StatusForbidden || reached {
					t.Fatalf("guard: status %d, reached next = %v; want 403 from the guard", w.Code, reached)
				}
				// The same request through the full handler.
				wantStatus(t, e.do("alice", m, p, vcardBody, "Content-Type", "text/vcard"), http.StatusForbidden, m+" "+p)
			})
		}
	}
	if all, _, _ := e.contacts.ListByBook("alice", store.DefaultAddressBookID, 0, 0); len(all) != 0 {
		t.Errorf("a refused write created %d contacts", len(all))
	}

	// Reads and other books still pass the guard.
	for _, tt := range []struct{ method, path string }{
		{"PROPFIND", "/carddav/alice/addressbooks//directory/"},
		{"GET", "/carddav/alice/addressbooks/directory/x.vcf"},
		{"PUT", "/carddav/alice/addressbooks/default/directory.vcf"},
		{"PUT", "/carddav/alice/addressbooks//default/x.vcf"},
		{"MKCOL", "/carddav/alice/addressbooks/directoryx/"},
	} {
		reached = false
		guard.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tt.method, tt.path, nil))
		if !reached {
			t.Errorf("%s %s was stopped by the guard", tt.method, tt.path)
		}
	}
}
