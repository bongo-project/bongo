package store

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func newProfileAdminStore(t *testing.T) *PebbleStore {
	t.Helper()
	ps, err := NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	return ps
}

func putProfileAdminFixture(t *testing.T, ps *PebbleStore, userID string, p *bongov1.UserProfile, extra []byte) []byte {
	t.Helper()
	data, err := proto.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, extra...)
	if err := ps.Set([]byte("/user/"+userID+"/profile"), data); err != nil {
		t.Fatal(err)
	}
	return data
}

func mustProfileAdminCommand(t *testing.T, userID string, admin bool) *bongov1.RaftCommand {
	t.Helper()
	cmd, err := BuildProfileAdminCommand(userID, admin)
	if err != nil {
		t.Fatal(err)
	}
	return cmd
}

// fullProfile carries every field a concurrent writer might have changed after
// the login last read the profile.
func fullProfile(admin bool) *bongov1.UserProfile {
	return &bongov1.UserProfile{
		Email:             "a@example.com",
		DisplayName:       "A",
		PasswordHash:      []byte("hash"),
		IsAdmin:           admin,
		Disabled:          true,
		SessionGeneration: 42,
		AuthSource:        "ldap",
		ClientCertificates: []*bongov1.ClientCertificate{
			{Sha256: bytes.Repeat([]byte{0xab}, 32), Subject: "phone", NotAfter: 100, AddedAt: 50},
		},
	}
}

func TestApplyProfileAdminSetsOnlyTheFlag(t *testing.T) {
	// An unknown field, as a newer node might have written: it must survive.
	unknown := protowire.AppendTag(nil, 999, protowire.BytesType)
	unknown = protowire.AppendBytes(unknown, []byte("future"))

	for _, admin := range []bool{true, false} {
		ps := newProfileAdminStore(t)
		putProfileAdminFixture(t, ps, "u1", fullProfile(!admin), unknown)

		if err := ApplyProfileAdmin(ps, mustProfileAdminCommand(t, "u1", admin)); err != nil {
			t.Fatal(err)
		}
		got, err := ps.Get([]byte("/user/u1/profile"))
		if err != nil {
			t.Fatal(err)
		}
		var p bongov1.UserProfile
		if err := proto.Unmarshal(got, &p); err != nil {
			t.Fatal(err)
		}
		want := fullProfile(admin)
		if !proto.Equal(stripUnknown(&p), want) {
			t.Fatalf("admin=%v: profile = %v, want %v", admin, &p, want)
		}
		if !bytes.Contains(p.ProtoReflect().GetUnknown(), []byte("future")) {
			t.Fatalf("admin=%v: unknown field dropped", admin)
		}
		if _, err := ps.Get([]byte(profileAdminPrefix + "u1")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("command stored as a literal key: %v", err)
		}
	}
}

func stripUnknown(p *bongov1.UserProfile) *bongov1.UserProfile {
	c := proto.Clone(p).(*bongov1.UserProfile)
	c.ProtoReflect().SetUnknown(nil)
	return c
}

func TestApplyProfileAdminMissingProfileWritesNothing(t *testing.T) {
	ps := newProfileAdminStore(t)
	for _, admin := range []bool{true, false} {
		if err := ApplyProfileAdmin(ps, mustProfileAdminCommand(t, "gone", admin)); err != nil {
			t.Fatalf("admin=%v: %v", admin, err)
		}
		if _, err := ps.Get([]byte("/user/gone/profile")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("admin=%v: profile created for a missing user: %v", admin, err)
		}
	}
}

func TestPlanProfileAdminEqualValueWritesNothing(t *testing.T) {
	for _, admin := range []bool{true, false} {
		ps := newProfileAdminStore(t)
		before := putProfileAdminFixture(t, ps, "u1", fullProfile(admin), nil)
		k, v, err := PlanProfileAdmin(ps.Get, mustProfileAdminCommand(t, "u1", admin))
		if err != nil || k != nil || v != nil {
			t.Fatalf("admin=%v: plan = %q, %v; want no write", admin, k, err)
		}
		if err := ApplyProfileAdmin(ps, mustProfileAdminCommand(t, "u1", admin)); err != nil {
			t.Fatal(err)
		}
		after, _ := ps.Get([]byte("/user/u1/profile"))
		if !bytes.Equal(before, after) {
			t.Fatalf("admin=%v: profile bytes changed", admin)
		}
	}
}

// Replaying the same entry is a no-op the second time.
func TestApplyProfileAdminReplayIsIdempotent(t *testing.T) {
	ps := newProfileAdminStore(t)
	putProfileAdminFixture(t, ps, "u1", fullProfile(false), nil)
	cmd := mustProfileAdminCommand(t, "u1", true)
	if err := ApplyProfileAdmin(ps, cmd); err != nil {
		t.Fatal(err)
	}
	if k, _, err := PlanProfileAdmin(ps.Get, cmd); err != nil || k != nil {
		t.Fatalf("replay plans a write: %q, %v", k, err)
	}
}

func TestBuildProfileAdminCommandRefusesBadUser(t *testing.T) {
	for _, id := range []string{"", "a/b", "/", "u1/"} {
		if _, err := BuildProfileAdminCommand(id, true); err == nil {
			t.Errorf("user %q accepted", id)
		}
	}
}

func TestApplyProfileAdminRefusesMalformed(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{"no user", profileAdminPrefix, `{"is_admin":true}`},
		{"user with slash", profileAdminPrefix + "u1/x", `{"is_admin":true}`},
		{"user that walks to another key", profileAdminPrefix + "../system", `{"is_admin":true}`},
		{"not json", profileAdminPrefix + "u1", `yes`},
		{"empty", profileAdminPrefix + "u1", ``},
		{"missing field", profileAdminPrefix + "u1", `{}`},
		{"null field", profileAdminPrefix + "u1", `{"is_admin":null}`},
		{"wrong type", profileAdminPrefix + "u1", `{"is_admin":"true"}`},
		{"unknown field", profileAdminPrefix + "u1", `{"is_admin":true,"disabled":false}`},
		{"trailing data", profileAdminPrefix + "u1", `{"is_admin":true}{"is_admin":false}`},
		{"not the prefix", "/user/u1/profile", `{"is_admin":true}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps := newProfileAdminStore(t)
			before := putProfileAdminFixture(t, ps, "u1", fullProfile(false), nil)
			cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: []byte(tt.key), Value: []byte(tt.value)}
			if err := ApplyProfileAdmin(ps, cmd); err == nil {
				t.Fatal("malformed command accepted")
			}
			after, err := ps.Get([]byte("/user/u1/profile"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("profile changed by a refused command: %v", err)
			}
			if _, err := ps.Get([]byte(tt.key)); tt.key != "/user/u1/profile" && !errors.Is(err, ErrNotFound) {
				t.Fatalf("refused command stored as a literal key: %v", err)
			}
		})
	}
}

// The store test applier dispatches the command, so store tests that see it
// exercise the conditional apply rather than a literal key.
func TestDirectApplierDispatchesProfileAdmin(t *testing.T) {
	ps := newProfileAdminStore(t)
	putProfileAdminFixture(t, ps, "u1", fullProfile(false), nil)
	a := &directApplier{store: ps}
	if err := a.ApplyCommand(mustProfileAdminCommand(t, "u1", true), 0); err != nil {
		t.Fatal(err)
	}
	data, _ := ps.Get([]byte("/user/u1/profile"))
	var p bongov1.UserProfile
	if err := proto.Unmarshal(data, &p); err != nil || !p.IsAdmin {
		t.Fatalf("flag not set through the test applier: %v", err)
	}
	if _, err := ps.Get([]byte(profileAdminPrefix + "u1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("command stored as a literal key: %v", err)
	}
}
