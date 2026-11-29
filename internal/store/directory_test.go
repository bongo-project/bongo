package store

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func putDirectoryAccount(t *testing.T, ps *PebbleStore, id, email string, p *bongov1.UserProfile, rec *bongov1.AddressRecord) {
	t.Helper()
	p.Email = email
	pb, err := proto.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/user/"+id+"/profile"), pb); err != nil {
		t.Fatal(err)
	}
	if rec != nil {
		rb, err := proto.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := ps.Set([]byte("/system/address/"+email), rb); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDomainDirectory(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })

	const (
		u1 = "11111111-1111-4111-8111-111111111111"
		u2 = "22222222-2222-4222-8222-222222222222"
		u3 = "33333333-3333-4333-8333-333333333333"
		u4 = "44444444-4444-4444-8444-444444444444"
		u5 = "55555555-5555-4555-8555-555555555555"
		u6 = "66666666-6666-4666-8666-666666666666"
	)
	rec := func(id, domain, kind string) *bongov1.AddressRecord {
		return &bongov1.AddressRecord{UserId: id, Domain: domain, Kind: kind}
	}
	putDirectoryAccount(t, ps, u1, "ann@a.test", &bongov1.UserProfile{DisplayName: "Ann"}, rec(u1, "a.test", "primary"))
	// A legacy record with no kind still counts.
	putDirectoryAccount(t, ps, u2, "bob@a.test", &bongov1.UserProfile{DisplayName: "Bob", Disabled: true}, rec(u2, "a.test", ""))
	putDirectoryAccount(t, ps, u3, "room@a.test", &bongov1.UserProfile{DisplayName: "Boardroom", Kind: "resource", ResourceType: "room"}, rec(u3, "a.test", "primary"))
	putDirectoryAccount(t, ps, u4, "team@a.test", &bongov1.UserProfile{DisplayName: "Team", Kind: SharedInboxKind}, rec(u4, "a.test", "primary"))
	putDirectoryAccount(t, ps, u5, "eve@b.test", &bongov1.UserProfile{DisplayName: "Eve"}, rec(u5, "b.test", "primary"))
	// An alias of ann is another record for the same owner: not an entry.
	if rb, err := proto.Marshal(rec(u1, "a.test", "alias")); err == nil {
		_ = ps.Set([]byte("/system/address/ann.alias@a.test"), rb)
	}
	// A group record and a record with no profile are left out.
	if rb, err := proto.Marshal(&bongov1.AddressRecord{Domain: "a.test", Kind: "group", GroupId: "g"}); err == nil {
		_ = ps.Set([]byte("/system/address/staff@a.test"), rb)
	}
	if rb, err := proto.Marshal(rec(u6, "a.test", "primary")); err == nil {
		_ = ps.Set([]byte("/system/address/ghost@a.test"), rb)
	}
	// A record whose key and domain field disagree is not listed on either.
	if rb, err := proto.Marshal(rec(u5, "a.test", "primary")); err == nil {
		_ = ps.Set([]byte("/system/address/eve@b.test.a.test"), rb)
	}

	tests := []struct {
		name, domain string
		want         []string
	}{
		{"a.test", "a.test", []string{"ann@a.test", "bob@a.test", "room@a.test", "team@a.test"}},
		{"case insensitive", "A.Test", []string{"ann@a.test", "bob@a.test", "room@a.test", "team@a.test"}},
		{"b.test", "b.test", []string{"eve@b.test"}},
		{"unknown", "c.test", nil},
		{"empty", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, trunc, err := DomainDirectory(ps, tt.domain, 0)
			if err != nil || trunc {
				t.Fatalf("err=%v truncated=%v", err, trunc)
			}
			var addrs []string
			for _, e := range got {
				addrs = append(addrs, e.Address)
			}
			if fmt.Sprint(addrs) != fmt.Sprint(tt.want) {
				t.Fatalf("addresses = %v, want %v", addrs, tt.want)
			}
		})
	}

	got, _, _ := DomainDirectory(ps, "a.test", 0)
	byAddr := map[string]DirectoryEntry{}
	for _, e := range got {
		byAddr[e.Address] = e
	}
	if !byAddr["bob@a.test"].Hidden || byAddr["ann@a.test"].Hidden {
		t.Fatalf("disabled flags wrong: %+v", byAddr)
	}
	if r := byAddr["room@a.test"]; r.Kind != "resource" || r.ResourceType != "room" {
		t.Fatalf("room = %+v", r)
	}
	if byAddr["team@a.test"].Kind != SharedInboxKind {
		t.Fatalf("team = %+v", byAddr["team@a.test"])
	}

	if got, trunc, _ := DomainDirectory(ps, "a.test", 2); len(got) != 2 || !trunc {
		t.Fatalf("max 2: got %d truncated=%v", len(got), trunc)
	}
}

// failingDomainGetter answers every read with an error other than not found.
type failingDomainGetter struct{}

func (failingDomainGetter) Get([]byte) ([]byte, error) {
	return nil, fmt.Errorf("injected read failure")
}

func TestDirectoryHidden(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	if err := ps.Set([]byte("/system/domain/on.test"), []byte("enabled")); err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/system/domain/off.test"), []byte("disabled")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		ps   domainGetter
		p    *bongov1.UserProfile
		want bool
	}{
		{"enabled account, enabled domain", ps, &bongov1.UserProfile{Email: "a@on.test"}, false},
		{"enabled account, unknown domain", ps, &bongov1.UserProfile{Email: "a@elsewhere.test"}, false},
		{"disabled account", ps, &bongov1.UserProfile{Email: "a@on.test", Disabled: true}, true},
		{"disabled domain", ps, &bongov1.UserProfile{Email: "a@off.test"}, true},
		{"disabled domain, upper case address", ps, &bongov1.UserProfile{Email: "A@OFF.TEST"}, true},
		{"nil profile", ps, nil, true},
		{"domain read error fails closed", failingDomainGetter{}, &bongov1.UserProfile{Email: "a@on.test"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DirectoryHidden(tt.ps, tt.p); got != tt.want {
				t.Fatalf("DirectoryHidden = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDomainDirectoryHidesADisabledDomain(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	const u1 = "11111111-1111-4111-8111-111111111111"
	putDirectoryAccount(t, ps, u1, "ann@off.test", &bongov1.UserProfile{DisplayName: "Ann"},
		&bongov1.AddressRecord{UserId: u1, Domain: "off.test", Kind: "primary"})
	if err := ps.Set([]byte("/system/domain/off.test"), []byte("disabled")); err != nil {
		t.Fatal(err)
	}
	got, _, err := DomainDirectory(ps, "off.test", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Returned (so LDAP cannot bring it back) but hidden.
	if len(got) != 1 || !got[0].Hidden {
		t.Fatalf("entries = %+v, want ann hidden", got)
	}
}
