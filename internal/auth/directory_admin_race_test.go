package auth

import (
	"fmt"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
)

// overlapOnce makes the applier run fn once, under its lock, just before it
// applies the login's admin-flag write: fn is a profile write (or delete) that
// reached the log after the login read the profile and decided to sync the
// flag, and before the sync's own write. It fires on the composite command and
// on a plain profile Put, so the same test judges a read-and-Put sync too.
func (e *dirEnv) overlapOnce(id string, fn func()) {
	key := fmt.Sprintf("/user/%s/profile", id)
	fired := false
	e.applier.before = func(cmd *bongov1.RaftCommand) {
		if fired {
			return
		}
		if string(cmd.Key) != key && !store.IsProfileAdminSyntheticCommand(cmd.Key) {
			return
		}
		fired = true
		fn()
	}
}

func TestAdminSyncDoesNotRevertConcurrentProfileWrite(t *testing.T) {
	tests := []struct {
		name      string
		id, login string
		password  string
		startAdm  bool
		wantAdm   bool
	}{
		{"promotion", "u-alice", "alice@example.com", "alice-pw", false, true},
		{"demotion", "u-carol", "carol@example.com", "carol-pw", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newDirEnv(t, func(c *config.LDAPConfig) { c.AdminGroup = dGroup }, dirEntries(dAlice))
			e.ldapUser(t, tt.id, tt.login)
			e.mutateProfile(t, tt.id, func(p *bongov1.UserProfile) { p.IsAdmin = tt.startAdm })

			// An admin disables the account, a password change bumps the
			// session generation and a client certificate goes, all after
			// the login read the profile.
			e.overlapOnce(tt.id, func() {
				e.mutateProfile(t, tt.id, func(p *bongov1.UserProfile) {
					p.Disabled = true
					p.SessionGeneration = 77
					p.ClientCertificates = []*bongov1.ClientCertificate{{Sha256: make([]byte, 32), Subject: "kept"}}
				})
			})
			if _, _, err := e.la.AuthenticateProfile(tt.login, tt.password); err != nil {
				t.Fatalf("login: %v", err)
			}

			p := e.profileOf(t, tt.id)
			if p.IsAdmin != tt.wantAdm {
				t.Errorf("IsAdmin = %v, want %v", p.IsAdmin, tt.wantAdm)
			}
			if !p.Disabled || p.SessionGeneration != 77 || len(p.ClientCertificates) != 1 || p.AuthSource != AuthSourceLDAP {
				t.Errorf("concurrent profile write reverted: disabled=%v generation=%d certs=%d source=%q",
					p.Disabled, p.SessionGeneration, len(p.ClientCertificates), p.AuthSource)
			}
		})
	}
}

func TestAdminSyncDoesNotResurrectDeletedProfile(t *testing.T) {
	tests := []struct {
		name      string
		id, login string
		password  string
		startAdm  bool
	}{
		{"promotion", "u-alice", "alice@example.com", "alice-pw", false},
		{"demotion", "u-carol", "carol@example.com", "carol-pw", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newDirEnv(t, func(c *config.LDAPConfig) { c.AdminGroup = dGroup }, dirEntries(dAlice))
			e.ldapUser(t, tt.id, tt.login)
			e.mutateProfile(t, tt.id, func(p *bongov1.UserProfile) { p.IsAdmin = tt.startAdm })

			key := fmt.Sprintf("/user/%s/profile", tt.id)
			e.overlapOnce(tt.id, func() { delete(e.kv.data, key) })
			// The login's own outcome is not the point here: the account was
			// live when its password was checked.
			_, _, _ = e.la.AuthenticateProfile(tt.login, tt.password)

			if _, ok := e.kv.data[key]; ok {
				t.Fatal("deleted profile written back by the admin sync")
			}
		})
	}
}
