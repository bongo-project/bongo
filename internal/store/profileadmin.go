package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// profileAdminPrefix marks the synthetic admin-flag command. The user id
// follows it: /__profile_admin__/{user_id}.
const profileAdminPrefix = "/__profile_admin__/"

// profileAdminPayload is the flag wanted. A pointer, so a payload without the
// field is refused rather than read as false.
type profileAdminPayload struct {
	IsAdmin *bool `json:"is_admin"`
}

// BuildProfileAdminCommand builds the command that sets UserProfile.is_admin
// to admin for one user, and changes nothing else.
//
// The directory login used to read the profile, set the flag and Put the
// whole record back. A profile write landing in between (an admin disabling
// the account, a password change bumping the session generation, a removed
// client certificate) was reverted, and a profile deleted in between was
// written back. This command is applied inside the FSM instead, against the
// profile as it is at that point in the log, so it can neither revert another
// field nor create a record.
func BuildProfileAdminCommand(userID string, admin bool) (*bongov1.RaftCommand, error) {
	if !validProfileAdminUser(userID) {
		return nil, errors.New("profile admin: invalid user")
	}
	data, err := json.Marshal(profileAdminPayload{IsAdmin: &admin})
	if err != nil {
		return nil, fmt.Errorf("marshaling profile admin: %w", err)
	}
	return &bongov1.RaftCommand{
		Op:    bongov1.Op_OP_PUT,
		Key:   []byte(profileAdminPrefix + userID),
		Value: data,
	}, nil
}

func validProfileAdminUser(userID string) bool {
	return userID != "" && !strings.Contains(userID, "/")
}

// IsProfileAdminSyntheticCommand reports whether the key is an admin-flag
// command handled directly by the FSM.
func IsProfileAdminSyntheticCommand(key []byte) bool {
	return strings.HasPrefix(string(key), profileAdminPrefix)
}

// PlanProfileAdmin computes the write an admin-flag command makes: none when
// the profile is absent or already carries the wanted flag, which also makes
// log replay idempotent. Otherwise it returns the stored profile with only
// is_admin changed.
func PlanProfileAdmin(get func(key []byte) ([]byte, error), cmd *bongov1.RaftCommand) (key, value []byte, err error) {
	if !IsProfileAdminSyntheticCommand(cmd.Key) {
		return nil, nil, errors.New("not a synthetic profile admin command")
	}
	userID := strings.TrimPrefix(string(cmd.Key), profileAdminPrefix)
	if !validProfileAdminUser(userID) {
		return nil, nil, errors.New("profile admin: invalid user")
	}
	var p profileAdminPayload
	dec := json.NewDecoder(bytes.NewReader(cmd.Value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, nil, fmt.Errorf("parsing profile admin: %w", err)
	}
	if dec.More() {
		return nil, nil, errors.New("parsing profile admin: trailing data")
	}
	if p.IsAdmin == nil {
		return nil, nil, errors.New("profile admin: missing is_admin")
	}
	k := []byte("/user/" + userID + "/profile")
	prev, gErr := get(k)
	if gErr != nil && !errors.Is(gErr, ErrNotFound) {
		return nil, nil, fmt.Errorf("reading profile: %w", gErr)
	}
	if len(prev) == 0 {
		return nil, nil, nil
	}
	var profile bongov1.UserProfile
	if err := proto.Unmarshal(prev, &profile); err != nil {
		return nil, nil, fmt.Errorf("unmarshaling profile: %w", err)
	}
	if profile.IsAdmin == *p.IsAdmin {
		return nil, nil, nil
	}
	profile.IsAdmin = *p.IsAdmin
	val, err := proto.Marshal(&profile)
	if err != nil {
		return nil, nil, fmt.Errorf("marshaling profile: %w", err)
	}
	return k, val, nil
}

// ApplyProfileAdmin applies an admin-flag command to ps. The FSM runs it on
// Raft's single goroutine, so the read and the write cannot interleave with
// another profile write or a user delete. The write is one Set, so the
// profile changes in one batch.
func ApplyProfileAdmin(ps *PebbleStore, cmd *bongov1.RaftCommand) error {
	k, v, err := PlanProfileAdmin(ps.Get, cmd)
	if err != nil || k == nil {
		return err
	}
	return ps.Set(k, v)
}
