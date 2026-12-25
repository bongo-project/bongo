package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// raceApplier runs before once, ahead of the next command: what another user
// committed between a caller's read and its write.
type raceApplier struct {
	RaftApplier
	before func()
}

func (r *raceApplier) ApplyCommand(cmd *bongov1.RaftCommand, d time.Duration) error {
	if f := r.before; f != nil {
		r.before = nil
		f()
	}
	return r.RaftApplier.ApplyCommand(cmd, d)
}

func newRaceEnv(t *testing.T) (ms *MailboxStore, late *MailboxStore, race *raceApplier, uid uint32) {
	t.Helper()
	ms = newMailboxTestEnv(t)
	race = &raceApplier{RaftApplier: ms.applier}
	late = NewMailboxStore(ms.store, race)
	for _, name := range []string{"Box", "Other"} {
		if err := ms.CreateMailbox("u1", name); err != nil {
			t.Fatal(err)
		}
	}
	uid, err := ms.DeliverMessage("u1", "Box", &bongov1.MailMeta{Guid: "g1", ReceivedAt: 1, Tags: []string{"old"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return ms, late, race, uid
}

func TestLateFlagChangeDoesNotUndoAnotherUsersChange(t *testing.T) {
	changes := map[string]func(ms *MailboxStore, uid uint32) error{
		"add":    func(ms *MailboxStore, uid uint32) error { return ms.AddFlags("u1", "Box", uid, FlagSeen) },
		"remove": func(ms *MailboxStore, uid uint32) error { return ms.RemoveFlags("u1", "Box", uid, FlagSeen) },
		"set":    func(ms *MailboxStore, uid uint32) error { return ms.SetFlags("u1", "Box", uid, FlagSeen) },
		"tags": func(ms *MailboxStore, uid uint32) error {
			return ms.WriteMessageTags("u1", "Box", uid, []string{"new"})
		},
	}
	for name, change := range changes {
		for _, gone := range []struct {
			name string
			do   func(ms *MailboxStore, uid uint32) error
		}{
			{"expunged", func(ms *MailboxStore, uid uint32) error { return ms.ExpungeUIDs("u1", "Box", []uint32{uid}) }},
			{"moved", func(ms *MailboxStore, uid uint32) error { return ms.MoveMessage("u1", "Box", uid, "Other") }},
			{"folder made again", func(ms *MailboxStore, _ uint32) error {
				if err := ms.DeleteMailbox("u1", "Box"); err != nil {
					return err
				}
				_, err := ms.DeliverMessage("u1", "Box", &bongov1.MailMeta{Guid: "g2", ReceivedAt: 1}, 0)
				return err
			}},
		} {
			t.Run(name+" after "+gone.name, func(t *testing.T) {
				ms, late, race, uid := newRaceEnv(t)
				race.before = func() {
					if err := gone.do(ms, uid); err != nil {
						t.Fatal(err)
					}
				}
				if err := change(late, uid); !errors.Is(err, ErrNotFound) {
					t.Errorf("err = %v, want ErrNotFound", err)
				}
				msgs, err := ms.ListMessages("u1", "Box")
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range msgs {
					if m.MailGuid == "g1" || m.Flags != 0 || len(m.Tags) != 0 {
						t.Errorf("the late change wrote %+v", m)
					}
				}
			})
		}
	}

	ms, late, race, uid := newRaceEnv(t)
	both := func(tags ...string) func() {
		return func() {
			if err := errors.Join(ms.AddFlags("u1", "Box", uid, FlagDeleted|FlagFlagged), ms.WriteMessageTags("u1", "Box", uid, tags)); err != nil {
				t.Fatal(err)
			}
		}
	}
	race.before = both("theirs")
	if err := late.AddFlags("u1", "Box", uid, FlagSeen); err != nil {
		t.Fatal(err)
	}
	if m, _ := ms.GetMessage("u1", "Box", uid); m.Flags != FlagDeleted|FlagFlagged|FlagSeen || !slices.Equal(m.Tags, []string{"theirs"}) {
		t.Errorf("after a late AddFlags: %+v", m)
	}
	race.before = both("theirs")
	if err := late.UpdateFlags("u1", "Box", uid, FlagSeen|FlagFlagged, 0); err != nil {
		t.Fatal(err)
	}
	if m, _ := ms.GetMessage("u1", "Box", uid); m.Flags != FlagDeleted {
		t.Errorf("UpdateFlags touched a flag it was not given: %b", m.Flags)
	}
}

func TestLateCreateDoesNotReplaceAMailbox(t *testing.T) {
	ms, late, race, uid := newRaceEnv(t)
	id, err := ms.EnsureMailboxID("u1", "Box")
	if err != nil {
		t.Fatal(err)
	}
	race.before = func() {
		if err := ms.RenameMailbox("u1", "Other", "Parent/Board"); err != nil {
			t.Fatal(err)
		}
		if _, err := ms.DeliverMessage("u1", "Parent/Board", &bongov1.MailMeta{Guid: "g9", ReceivedAt: 1}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := late.CreateMailboxWithID("u1", "Parent/Board"); !errors.Is(err, ErrMailboxExists) {
		t.Fatalf("late create = %v, want ErrMailboxExists", err)
	}
	if m, err := ms.GetMailbox("u1", "Parent/Board"); err != nil || m.UidNext != 2 || m.Id != "" {
		t.Errorf("the mailbox was replaced: %+v, %v", m, err)
	}
	if err := ms.CreateMailbox("u1", "Box"); !errors.Is(err, ErrMailboxExists) {
		t.Errorf("create of a known mailbox = %v", err)
	}
	if m, _ := ms.GetMailbox("u1", "Box"); m.Id != id || m.UidNext != uid+1 {
		t.Errorf("Box changed: %+v", m)
	}

	newID, err := ms.CreateMailboxWithID("u1", "Fresh")
	if err != nil {
		t.Fatal(err)
	}
	if name, err := ms.MailboxNameByID("u1", newID); err != nil || name != "Fresh" {
		t.Errorf("MailboxNameByID = %q, %v", name, err)
	}
	if m, _ := ms.GetMailbox("u1", "Fresh"); m.UidValidity == 0 || m.UidNext != 1 {
		t.Errorf("fresh mailbox: %+v", m)
	}
}

// The keys of a child called "msg" lie under its parent's message prefix.
func TestChildMailboxNamedMsgIsNotPartOfItsParent(t *testing.T) {
	ms := newMailboxTestEnv(t)
	uids := map[string]uint32{}
	for _, name := range []string{"A", "A/msg", "A/msg/deep"} {
		for i := range 3 {
			uid, err := ms.DeliverMessage("u1", name, &bongov1.MailMeta{Guid: name + string(rune('0'+i)), ReceivedAt: 1}, 0)
			if err != nil {
				t.Fatal(err)
			}
			uids[name] = uid
		}
	}
	own := func(want int) {
		t.Helper()
		msgs, err := ms.ListMessages("u1", "A")
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if len(m.MailGuid) != 2 {
				t.Errorf("A lists %q", m.MailGuid)
			}
		}
		if total, _, _, _ := ms.CountMessages("u1", "A"); len(msgs) != want || int(total) != want {
			t.Errorf("A lists %d and counts %d, want %d", len(msgs), total, want)
		}
		if n := (PendingNotify{store: ms.store}).countMessages("u1", "A"); int(n) != want {
			t.Errorf("EXISTS count of A = %d, want %d", n, want)
		}
	}
	own(3)
	// A \Deleted message in the child does not take the parent's one with it.
	if err := ms.AddFlags("u1", "A/msg", uids["A/msg"], FlagDeleted); err != nil {
		t.Fatal(err)
	}
	if err := ms.AddFlags("u1", "A", 1, FlagDeleted); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.Expunge("u1", "A"); err != nil {
		t.Fatal(err)
	}
	own(2)
	if held, err := ms.MailboxesHolding("u1", map[string]bool{"A/msg0": true}); err != nil || len(held["A/msg0"]) != 1 || held["A/msg0"][0].Name != "A/msg" {
		t.Errorf("MailboxesHolding = %v, %v", held, err)
	}
	if err := ms.DeleteMailbox("u1", "A"); err != nil {
		t.Fatal(err)
	}
	for _, child := range []string{"A/msg", "A/msg/deep"} {
		if total, _, _, _ := ms.CountMessages("u1", child); total != 3 {
			t.Errorf("%s holds %d messages after its parent changed, want 3", child, total)
		}
	}
}

func TestExpungeDeletedRemovesOnlyFlaggedAndWanted(t *testing.T) {
	ms, late, race, _ := newRaceEnv(t)
	for i := range MaxExpungeUIDs + 4 {
		if _, err := ms.AppendMessage("u1", "Other", "g", map[bool]uint32{true: 0, false: FlagDeleted}[i == 1], 1); err != nil {
			t.Fatal(err)
		}
	}
	// uid 1 loses its flag after the caller read it; uid 2 never had one; uid 3
	// is flagged and not asked for.
	race.before = func() {
		if err := ms.RemoveFlags("u1", "Other", 1, FlagDeleted); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := late.ExpungeDeleted("u1", "Other", func(uid uint32) bool { return uid != 3 }); err != nil {
		t.Fatal(err)
	}
	msgs, err := ms.ListMessages("u1", "Other")
	if err != nil {
		t.Fatal(err)
	}
	var left []uint32
	for _, m := range msgs {
		left = append(left, m.Uid)
	}
	if !slices.Equal(left, []uint32{1, 2, 3}) {
		t.Errorf("left %v, want 1, 2 and 3", left)
	}
}
