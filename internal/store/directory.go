package store

import (
	"fmt"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// MaxDirectoryEntries bounds one domain listing.
const MaxDirectoryEntries = 5000

// DirectoryEntry is one local account as the CardDAV Directory book lists it.
type DirectoryEntry struct {
	// Address is the lower-case primary address.
	Address     string
	DisplayName string
	// Kind is "" for a person, "resource" or "shared".
	Kind string
	// ResourceType is "room" or "equipment" for a resource.
	ResourceType string
	// Hidden is DirectoryHidden of the account (disabled, or its domain is).
	// Hidden accounts are returned so a caller can also recognise the
	// address in another source; a listing leaves them out.
	Hidden bool
	// Locale is the account's stored interface language for a resource or
	// shared inbox (empty for a person, and when none is stored).
	Locale string
}

// DomainDirectory lists the local accounts whose primary address is on domain,
// sorted by address, and reports whether more existed than max. It scans the
// address index (`/system/address/`), never `/user/`, whose prefix holds every
// mail key. A record counts only when its owner's profile exists and names the
// same address as its primary one, so aliases, send-as identities, group
// records and stale records are left out and legacy records with no kind still
// count. max <= 0 or over MaxDirectoryEntries means MaxDirectoryEntries.
func DomainDirectory(ps *PebbleStore, domain string, max int) (entries []DirectoryEntry, truncated bool, err error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if ps == nil || domain == "" {
		return nil, false, nil
	}
	if max <= 0 || max > MaxDirectoryEntries {
		max = MaxDirectoryEntries
	}
	iter, err := ps.PrefixScan([]byte("/system/address/"))
	if err != nil {
		return nil, false, fmt.Errorf("scanning address index: %w", err)
	}
	defer func() { _ = iter.Close() }()
	suffix := "@" + domain
	for iter.Next() {
		address := strings.TrimPrefix(string(iter.Key()), "/system/address/")
		// The record's domain field is the second check; the key is the
		// first, so a record whose fields disagree is never listed.
		if !strings.HasSuffix(address, suffix) || len(address) == len(suffix) {
			continue
		}
		val, vErr := iter.Value()
		if vErr != nil {
			continue
		}
		var rec bongov1.AddressRecord
		if err := proto.Unmarshal(val, &rec); err != nil || rec.UserId == "" || rec.Kind == "group" || !strings.EqualFold(rec.Domain, domain) {
			continue
		}
		if !IsValidUserID(rec.UserId) {
			continue
		}
		p, err := loadProfile(ps.Get, rec.UserId)
		if err != nil || !strings.EqualFold(strings.TrimSpace(p.Email), address) {
			continue
		}
		if len(entries) >= max {
			truncated = true
			break
		}
		e := DirectoryEntry{
			Address:      address,
			DisplayName:  p.DisplayName,
			Kind:         p.Kind,
			ResourceType: p.ResourceType,
			Hidden:       DirectoryHidden(ps, p),
		}
		if p.Kind != "" {
			e.Locale = storedLocale(ps, rec.UserId)
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Address < entries[j].Address })
	return entries, truncated, nil
}

// DirectoryHidden is the one rule both directory views (the CardDAV Directory
// book and the directory part of compose autocomplete) use to leave out a
// local account: it is disabled, or the domain of its primary address is
// disabled here (DirectoryDomainHidden). A hidden account must not come back
// through LDAP either. A nil profile is hidden.
func DirectoryHidden(ps domainGetter, p *bongov1.UserProfile) bool {
	if p == nil || p.Disabled {
		return true
	}
	return DirectoryDomainHidden(ps, addressDomain(p.Email))
}

// DirectoryDomainHidden reports whether domain is disabled here, so neither
// directory view offers anything on it: no local account and no LDAP entry. A
// read error counts as disabled (fail closed).
func DirectoryDomainHidden(ps domainGetter, domain string) bool {
	if ps == nil {
		return true
	}
	off, err := DomainDisabled(ps, domain)
	return err != nil || off
}

// storedLocale reads the stored interface language of an account, or "".
func storedLocale(ps *PebbleStore, userID string) string {
	data, err := ps.Get(prefKey(userID))
	if err != nil || len(data) == 0 {
		return ""
	}
	var prefs bongov1.UserPreferences
	if err := proto.Unmarshal(data, &prefs); err != nil {
		return ""
	}
	return prefs.Locale
}
