package cluster

import (
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// The FSM must route the admin-flag command to the conditional handler: stored
// as a literal key it would change nothing, and an unconditional write would
// revert other profile fields or bring back a deleted profile.
func TestFSMProfileAdminIsConditional(t *testing.T) {
	env := newFSMTestEnv(t)
	stored := &bongov1.UserProfile{
		Email: "a@example.com", Disabled: true, SessionGeneration: 9, AuthSource: "ldap",
		ClientCertificates: []*bongov1.ClientCertificate{{Sha256: make([]byte, 32), Subject: "laptop"}},
	}
	data, err := proto.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	applyOK(t, env, 1, bongov1.Op_OP_PUT, "/user/u1/profile", data)

	promote, err := store.BuildProfileAdminCommand("u1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err, ok := env.fsm.Apply(makeProtoLog(2, promote)).(error); ok && err != nil {
		t.Fatal(err)
	}
	got, err := env.pebble.Get([]byte("/user/u1/profile"))
	if err != nil {
		t.Fatal(err)
	}
	var p bongov1.UserProfile
	if err := proto.Unmarshal(got, &p); err != nil {
		t.Fatal(err)
	}
	want := proto.Clone(stored).(*bongov1.UserProfile)
	want.IsAdmin = true
	if !proto.Equal(&p, want) {
		t.Fatalf("profile = %v, want %v", &p, want)
	}
	if _, err := env.pebble.Get([]byte("/__profile_admin__/u1")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("command stored as a literal key: %v", err)
	}

	// A deleted profile is not brought back.
	gone, err := store.BuildProfileAdminCommand("gone", true)
	if err != nil {
		t.Fatal(err)
	}
	if err, ok := env.fsm.Apply(makeProtoLog(3, gone)).(error); ok && err != nil {
		t.Fatal(err)
	}
	if _, err := env.pebble.Get([]byte("/user/gone/profile")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("profile created for a missing user: %v", err)
	}

	// A malformed payload is refused and writes nothing.
	bad := &bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: []byte("/__profile_admin__/u1"), Value: []byte(`{}`)}
	if err, ok := env.fsm.Apply(makeProtoLog(4, bad)).(error); !ok || err == nil {
		t.Fatal("malformed command accepted")
	}
	after, _ := env.pebble.Get([]byte("/user/u1/profile"))
	if !proto.Equal(mustProfile(t, after), want) {
		t.Fatal("refused command changed the profile")
	}
}

func mustProfile(t *testing.T, data []byte) *bongov1.UserProfile {
	t.Helper()
	var p bongov1.UserProfile
	if err := proto.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}
