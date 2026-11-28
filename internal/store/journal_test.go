package store

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func newJournalEnv(t *testing.T) (*PebbleStore, *JournalStore) {
	t.Helper()
	ps, err := NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { ps.Close() })
	return ps, NewJournalStore(ps, &directApplier{store: ps})
}

func TestJournalKey(t *testing.T) {
	if got := string(JournalKey(" Example.COM ")); got != "/system/domain/example.com/journal" {
		t.Fatalf("key = %q", got)
	}
}

func TestNormalizeJournalAddress(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"Journal@Example.com", "journal@example.com", true},
		{" journal@example.com ", "journal@example.com", true},
		{"j@localhost", "j@localhost", true},
		{"Name <j@example.com>", "", false},
		{"<j@example.com>", "", false},
		{"j@example.com\r\nBcc: x@y.example", "", false},
		{"j@example.com, k@example.com", "", false},
		{"j@example.com\x00", "", false},
		{"j@", "", false},
		{"@example.com", "", false},
		{"nodomain", "", false},
		{"j@nodot", "", false},
		{"\"quoted\"@example.com", "", false},
		{"", "", false},
	}
	for _, tc := range tests {
		got, err := NormalizeJournalAddress(tc.in)
		if tc.ok != (err == nil) || got != tc.want {
			t.Errorf("NormalizeJournalAddress(%q) = %q, %v; want %q ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrJournalAddress) {
			t.Errorf("error %v is not ErrJournalAddress", err)
		}
	}
}

func TestJournalStore(t *testing.T) {
	ps, s := newJournalEnv(t)
	got, err := s.Get("example.com")
	if err != nil || got != nil {
		t.Fatalf("missing key must mean no setting, got %+v %v", got, err)
	}
	if err := s.Put("Example.com", &bongov1.JournalSetting{Enabled: true, Address: "J@Example.com", UserId: "u1"}, "admin1"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := ps.Get(JournalKey("example.com")); err != nil {
		t.Fatalf("key not written: %v", err)
	}
	got, err = s.Get("example.com")
	if err != nil || got == nil {
		t.Fatalf("Get: %v %v", got, err)
	}
	if got.Address != "j@example.com" || got.UserId != "u1" || got.UpdatedBy != "admin1" || got.UpdatedAt == 0 || !got.Enabled {
		t.Errorf("stored = %+v", got)
	}
	if err := s.Put("example.com", &bongov1.JournalSetting{Enabled: true, Address: "bad address"}, "a"); !errors.Is(err, ErrJournalAddress) {
		t.Errorf("bad address err = %v", err)
	}
	// A disabled setting needs no address.
	if err := s.Put("example.com", &bongov1.JournalSetting{}, "a"); err != nil {
		t.Errorf("disabling: %v", err)
	}
	if err := s.Delete("example.com"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got, _ := s.Get("example.com"); got != nil {
		t.Errorf("setting survived Delete: %+v", got)
	}
}

func TestJournalStorePutWriteError(t *testing.T) {
	ps, _ := newJournalEnv(t)
	boom := errors.New("raft down")
	s := NewJournalStore(ps, journalFailApplier{err: boom})
	if err := s.Put("example.com", &bongov1.JournalSetting{Enabled: true, Address: "j@example.com"}, "a"); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestDomainsJournaledTo(t *testing.T) {
	_, s := newJournalEnv(t)
	for d, j := range map[string]*bongov1.JournalSetting{
		"a.example": {Enabled: true, Address: "j@a.example", UserId: "u1"},
		"b.example": {Enabled: true, Address: "j@b.example", UserId: "u2"},
		"c.example": {Enabled: false, Address: "j@c.example", UserId: "u1"},
		"d.example": {Enabled: true, Address: "x@elsewhere.example"},
	} {
		if err := s.Put(d, j, "a"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.DomainsJournaledTo("u1")
	if err != nil || len(got) != 1 || got[0] != "a.example" {
		t.Fatalf("DomainsJournaledTo = %v, %v", got, err)
	}
	if got, _ := s.DomainsJournaledTo(""); got != nil {
		t.Fatalf("empty id matched %v", got)
	}
}

func TestUserPrimaryDomain(t *testing.T) {
	ps, _ := newJournalEnv(t)
	if _, exists, err := UserPrimaryDomain(ps, "nobody"); err != nil || exists {
		t.Fatalf("missing profile: exists=%v err=%v", exists, err)
	}
	data, err := proto.Marshal(&bongov1.UserProfile{Email: "Bob@Mixed.Example"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/user/bob/profile"), data); err != nil {
		t.Fatal(err)
	}
	d, exists, err := UserPrimaryDomain(ps, "bob")
	if err != nil || !exists || d != "mixed.example" {
		t.Fatalf("got %q %v %v", d, exists, err)
	}
}

type journalFailApplier struct{ err error }

func (f journalFailApplier) ApplyCommand(*bongov1.RaftCommand, time.Duration) error { return f.err }
