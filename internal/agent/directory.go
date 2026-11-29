package agent

import (
	"errors"
	"log/slog"
	"strings"

	bongocarddav "github.com/bongo-project/bongo/internal/carddav"
	"github.com/bongo-project/bongo/internal/ldapauth"
	"github.com/bongo-project/bongo/internal/mail"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/handlers"
)

// directorySource feeds the CardDAV Directory book: the enabled local accounts
// of a domain, then directory entries (LDAP) whose address is not already a
// local account. Local accounts take precedence, and a local account that is
// hidden (disabled, or on a disabled domain) is not offered again from the
// directory. The LDAP directory is read
// through a getter because it is built after the stores; nil (no auth.ldap, or
// an edge or agent node) means local accounts only.
type directorySource struct {
	ps     *store.PebbleStore
	ldap   func() *ldapauth.Directory
	logger *slog.Logger
}

// DomainOf is the caller's primary-address domain, read from the stored
// profile on every call.
func (s *directorySource) DomainOf(userID string) (string, error) {
	domain, exists, err := store.UserPrimaryDomain(s.ps, userID)
	if err != nil || !exists {
		return "", err
	}
	return domain, nil
}

// Entries lists one domain. The directory part never fails the listing: an
// outage is local accounts only, and the ldapauth package logs it once per
// interval. A disabled domain lists nothing, as compose autocomplete offers
// nothing on it (store.DirectoryDomainHidden).
func (s *directorySource) Entries(domain string) ([]bongocarddav.DirectoryEntry, error) {
	if store.DirectoryDomainHidden(s.ps, domain) {
		return nil, nil
	}
	local, truncated, err := store.DomainDirectory(s.ps, domain, store.MaxDirectoryEntries)
	if err != nil {
		return nil, err
	}
	if truncated {
		s.logger.Warn("carddav: directory listing truncated", "domain", domain, "limit", store.MaxDirectoryEntries)
	}
	known := make(map[string]bool, len(local))
	out := make([]bongocarddav.DirectoryEntry, 0, len(local))
	for _, e := range local {
		// A hidden account (store.DirectoryHidden) stays in known so the
		// directory cannot bring it back.
		known[e.Address] = true
		if e.Hidden {
			continue
		}
		out = append(out, bongocarddav.DirectoryEntry{
			Address: e.Address, DisplayName: e.DisplayName, Kind: e.Kind, ResourceType: e.ResourceType, Locale: e.Locale,
		})
	}
	dir := s.ldap()
	if dir == nil {
		return out, nil
	}
	hits, err := dir.ListDomain(domain, ldapauth.MaxDomainEntries)
	if err != nil {
		if !errors.Is(err, ldapauth.ErrUnavailable) {
			s.logger.Warn("ldap: directory listing failed", "error", err)
		}
		return out, nil
	}
	for _, h := range hits {
		if len(out) >= store.MaxDirectoryEntries {
			s.logger.Warn("carddav: directory listing truncated", "domain", domain, "limit", store.MaxDirectoryEntries)
			break
		}
		addr := strings.ToLower(h.Mail)
		if known[addr] {
			continue
		}
		known[addr] = true
		// An address that is any local record (an alias or send-as of an
		// account, possibly a disabled one) is the local account's business.
		if s.hasAddressRecord(addr) {
			continue
		}
		out = append(out, bongocarddav.DirectoryEntry{Address: addr, DisplayName: h.DisplayName})
	}
	return out, nil
}

// hasAddressRecord reports whether /system/address/{addr} exists. A read
// error counts as present, so a failure never lets a disabled account's alias
// through.
func (s *directorySource) hasAddressRecord(addr string) bool {
	data, err := s.ps.Get([]byte("/system/address/" + addr))
	if err != nil {
		return !errors.Is(err, store.ErrNotFound)
	}
	return len(data) > 0
}

// wireCardDAVDirectory gives a CardDAV backend its Directory book. Every node
// that serves CardDAV lists it, with or without LDAP.
func (a *Agent) wireCardDAVDirectory(b *bongocarddav.Backend) {
	if b == nil || a.Store == nil {
		return
	}
	b.SetDirectory(&directorySource{ps: a.Store, ldap: func() *ldapauth.Directory { return a.ldapDir }, logger: a.logger})
}

// wireComposeDirectory adds the per-user autocomplete budget and, when LDAP is
// configured, directory entries to compose autocomplete.
func (a *Agent) wireComposeDirectory(h *handlers.ComposeHandler) {
	h.SetGALLimiter(mail.NewRateLimiter(handlers.GALRequestsPerHour))
	// Not a typed nil in the interface: no directory means nothing is set.
	if a.ldapDir != nil {
		h.SetDirectorySearch(a.ldapDir)
	}
}
