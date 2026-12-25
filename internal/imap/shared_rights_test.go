package imap

import (
	"slices"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// A copy or move between two folders of one owner carries no flag or keyword
// the user could not set in the destination.
func TestTransferWithinOwnerDropsWhatTheUserMayNotSet(t *testing.T) {
	all := store.FlagSeen | store.FlagFlagged | store.FlagAnswered | store.FlagDeleted | store.FlagDraft
	for _, tt := range []struct {
		rights string
		flags  uint32
		tags   bool
	}{
		{"li", 0, false},
		{"lis", store.FlagSeen, false},
		{"lit", store.FlagDeleted, false},
		{"liw", store.FlagFlagged | store.FlagAnswered | store.FlagDraft, true},
		{"liswt", all, true},
	} {
		for _, move := range []bool{false, true} {
			t.Run(tt.rights+map[bool]string{false: " copy", true: " move"}[move], func(t *testing.T) {
				e := newSharedEnv(t)
				e.grant("Work", "lrswte")
				e.grant("Work/Sub", tt.rights)
				if err := e.ms.SetFlags(shOwner, "Work", e.uids[0], all); err != nil {
					t.Fatal(err)
				}
				if err := e.ms.WriteMessageTags(shOwner, "Work", e.uids[0], []string{"mine"}); err != nil {
					t.Fatal(err)
				}
				c := dialShared(t, e.startServer())
				if _, err := c.Select(shWork, nil).Wait(); err != nil {
					t.Fatal(err)
				}
				var err error
				if move {
					_, err = c.Move(imap.UIDSetNum(imap.UID(e.uids[0])), shSub).Wait()
				} else {
					_, err = c.Copy(imap.UIDSetNum(imap.UID(e.uids[0])), shSub).Wait()
				}
				if err != nil {
					t.Fatal(err)
				}
				got, err := e.ms.GetMessage(shOwner, "Work/Sub", 1)
				if err != nil || got.Flags != tt.flags || (len(got.Tags) == 1) != tt.tags {
					t.Errorf("copy = %+v, %v; want flags %b, tags %v", got, err, tt.flags, tt.tags)
				}
			})
		}
	}
}

func TestUIDExpungeRemovesOnlyTheGivenMessages(t *testing.T) {
	e := newSharedEnv(t)
	e.grant("Work", "lrte")
	for _, uid := range e.uids {
		if err := e.ms.AddFlags(shOwner, "Work", uid, store.FlagDeleted); err != nil {
			t.Fatal(err)
		}
	}
	c := dialShared(t, e.startServer())
	if _, err := c.Select(shWork, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	gone, err := c.UIDExpunge(imap.UIDSetNum(imap.UID(e.uids[1]))).Collect()
	if err != nil || !slices.Equal(gone, []uint32{2}) {
		t.Errorf("UID EXPUNGE = %v, %v; want message 2", gone, err)
	}
	if left, _ := e.ms.ListMessages(shOwner, "Work"); len(left) != 1 || left[0].Uid != e.uids[0] {
		t.Fatalf("left %v", left)
	}
	if gone, err := c.Expunge().Collect(); err != nil || !slices.Equal(gone, []uint32{1}) {
		t.Errorf("EXPUNGE = %v, %v; want message 1", gone, err)
	}
}

// Rights held through a group end with the membership, in the folders the
// member created too.
func TestFolderCreatedThroughAGroupGrantEndsWithMembership(t *testing.T) {
	e := newSharedEnv(t)
	if err := e.ps.Set([]byte("/system/domain/example.com"), []byte("enabled")); err != nil {
		t.Fatal(err)
	}
	gs := store.NewGroupStore(e.ps, e.applier)
	g, err := gs.CreateGroup(&bongov1.Group{Address: "team@example.com", DisplayName: "Team", MemberIds: []string{pollTestUser}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.acl.SetGrantKeepState(store.ACLKindMailbox, shOwner, e.ids["Work"], store.GranteeGroup(g.Id), "", "lrkx",
		store.GrantStateAccepted, shOwner, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.grant("Work", "l")
	wantErr(t, e.session().Create(shWork+"/New", nil), nil)
	if _, err := e.session().Select(shWork+"/New", nil); err != nil {
		t.Fatalf("a member cannot open the folder they made: %s", errString(err))
	}
	box, err := e.ms.GetMailbox(shOwner, "Work/New")
	if err != nil {
		t.Fatal(err)
	}
	if own, err := e.acl.GetGrant(store.ACLKindMailbox, shOwner, box.Id, store.GranteeUser(pollTestUser)); err != nil || own == nil || own.Rights != "l" {
		t.Errorf("own grant on the new folder = %+v, %v; want l", own, err)
	}
	if _, err := gs.UpdateGroup(&bongov1.Group{Id: g.Id, Address: "team@example.com", DisplayName: "Team"}); err != nil {
		t.Fatal(err)
	}
	if rights, err := e.acl.MailboxRights(shOwner, box.Id, pollTestUser, time.Now()); err != nil || rights != "l" {
		t.Errorf("rights after leaving the group = %q, %v; want l", rights, err)
	}
}

// Keywords live in the record a copy shares with its original, so w on one
// folder does not reach a message that also lies where the user lacks w.
func TestSharedKeywordsStayInTheFolder(t *testing.T) {
	for _, tt := range []struct {
		name, elsewhere, rights string
		wantOwner               bool
	}{
		{"copy in an unshared folder", "Private", "", false},
		{"copy where the user may read", "Work/Sub", "lr", false},
		{"copy where the user may write", "Work/Sub", "lrw", true},
		{"second copy in the same folder", "Work", "", true},
		{"no copy", "", "", true},
	} {
		for op, want := range map[imap.StoreFlagsOp][]string{
			imap.StoreFlagsAdd: {"old", "work"}, imap.StoreFlagsSet: {"work"}, imap.StoreFlagsDel: nil,
		} {
			e := newSharedEnv(t)
			e.presetOwnerTags(0, "old")
			e.grant("Work", "lrw")
			if tt.rights != "" {
				e.grant(tt.elsewhere, tt.rights)
			}
			if tt.elsewhere != "" {
				if err := e.ms.CopyMessage(shOwner, "Work", e.uids[0], tt.elsewhere); err != nil {
					t.Fatal(err)
				}
			}
			s := e.sessionWithTags()
			e.selectOn(s, shWork)
			keyword := imap.Flag("$work")
			if op == imap.StoreFlagsDel {
				keyword = "$old"
			}
			wantErr(t, s.Store(nil, imap.UIDSetNum(imap.UID(e.uids[0])), storeFlags(op, keyword), nil), nil)
			m, err := e.ms.GetMessage(shOwner, "Work", e.uids[0])
			if err != nil || !slices.Equal(m.Tags, want) {
				t.Errorf("%s, op %v: keywords here = %v, %v; want %v", tt.name, op, m.Tags, err, want)
			}
			owner := []string{"old"}
			if tt.wantOwner {
				owner = want
			}
			if got := e.mailMeta(shOwner, "g0").Tags; !slices.Equal(got, owner) {
				t.Errorf("%s, op %v: the owner's tags = %v, want %v", tt.name, op, got, owner)
			}
		}
	}
}

// FLAGS replaces every flag, but not one the user has no right to change that
// another user set or cleared after the rights were checked.
func TestSharedReplaceKeepsAnotherUsersLateChange(t *testing.T) {
	for _, tt := range []struct{ before, late, want uint32 }{
		{0, store.FlagDeleted, store.FlagDeleted | store.FlagSeen},
		{store.FlagDeleted, 0, store.FlagSeen},
	} {
		e := newSharedEnv(t)
		e.grant("Work", "lrs")
		if err := e.ms.SetFlags(shOwner, "Work", e.uids[0], tt.before); err != nil {
			t.Fatal(err)
		}
		s := e.sessionWithTags()
		e.selectOn(s, shWork)
		e.applier.failPut = func(*bongov1.RaftCommand) error {
			e.applier.failPut = nil
			return e.ms.SetFlags(shOwner, "Work", e.uids[0], tt.late)
		}
		flags := storeFlags(imap.StoreFlagsSet, imap.FlagSeen)
		if tt.before != 0 {
			flags = storeFlags(imap.StoreFlagsSet, imap.FlagSeen, imap.FlagDeleted)
		}
		wantErr(t, s.Store(nil, imap.UIDSetNum(imap.UID(e.uids[0])), flags, nil), nil)
		if got := e.flags(e.uids[0]); got != tt.want {
			t.Errorf("flags = %b, want %b", got, tt.want)
		}
	}
}

func TestReplaceClearsTheFlagsNotNamed(t *testing.T) {
	e := newSharedEnv(t)
	e.grant("Work", "lrsw")
	if err := e.ms.SetFlags(shOwner, "Work", e.uids[0], store.FlagFlagged); err != nil {
		t.Fatal(err)
	}
	s := e.sessionWithTags()
	e.selectOn(s, shWork)
	wantErr(t, s.Store(nil, imap.UIDSetNum(imap.UID(e.uids[0])), storeFlags(imap.StoreFlagsSet, imap.FlagSeen), nil), nil)
	if got := e.flags(e.uids[0]); got != store.FlagSeen {
		t.Errorf("flags = %b, want only \\Seen", got)
	}
}

// The folder appears between the check for the name and the command.
func TestCreateLosesTheRaceForTheName(t *testing.T) {
	e := newSharedEnv(t)
	s := e.session()
	e.applier.failPut = func(*bongov1.RaftCommand) error {
		e.applier.failPut = nil
		return e.ms.CreateMailbox(s.userID, "Mine")
	}
	wantErr(t, s.Create("Mine", nil), errAlreadyExists)
}
