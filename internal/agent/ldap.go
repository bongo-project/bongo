package agent

import (
	"log/slog"

	"github.com/bongo-project/bongo/internal/ldapauth"
)

// wireDirectory connects the configured LDAP directory to the authenticator.
// With no auth.ldap block nothing changes: every account is local. Raft is up
// by now, so auto-provisioning and the admin-flag sync can write through the
// agent.
func (a *Agent) wireDirectory(logger *slog.Logger) error {
	if !a.Config.LDAPEnabled() {
		return nil
	}
	dir, err := ldapauth.New(*a.Config.Auth.LDAP, logger)
	if err != nil {
		return err
	}
	a.ldapDir = dir
	a.Auth.SetDirectory(dir, a)
	if a.Mailboxes != nil {
		a.Auth.SetDefaultMailboxes(a.Mailboxes)
	}
	logger.Info("ldap: directory authentication enabled", "auto_provision", dir.AutoProvision(), "admin_group", dir.AdminGroupConfigured())
	return nil
}
