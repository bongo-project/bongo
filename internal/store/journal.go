package store

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// maxJournalAddressLen bounds a journal address (RFC 5321 path length).
const maxJournalAddressLen = 254

// JournalKey returns the Pebble key of a domain's journal setting:
// /system/domain/{domain}/journal, a JournalSetting protobuf. The key lies
// under /system/domain/{d}/, so PurgeDomainConfig removes it.
func JournalKey(domain string) []byte {
	return []byte("/system/domain/" + strings.ToLower(strings.TrimSpace(domain)) + "/journal")
}

// ErrJournalAddress is returned for a journal address that is not a bare
// address.
var ErrJournalAddress = errors.New("journal address must be a plain address")

// NormalizeJournalAddress returns the bare, lower-case form of a journal
// address. A display name, angle brackets, a comment, a control character or
// a missing local part or domain are refused, so what is stored is exactly
// what a report is addressed to.
func NormalizeJournalAddress(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxJournalAddressLen {
		return "", ErrJournalAddress
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '<' || r == '>' || r == '"' || r == ',' || r == ';' || r == '(' || r == ')' {
			return "", ErrJournalAddress
		}
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || !strings.EqualFold(a.Address, s) {
		return "", ErrJournalAddress
	}
	at := strings.LastIndex(s, "@")
	if at <= 0 || at == len(s)-1 || !strings.Contains(s[at+1:], ".") && s[at+1:] != "localhost" {
		return "", ErrJournalAddress
	}
	return strings.ToLower(s), nil
}

// JournalStore reads and writes per-domain journal settings. A write is one
// plain PUT or DELETE through Raft.
type JournalStore struct {
	pebble  *PebbleStore
	applier RaftApplier
}

// NewJournalStore creates a JournalStore.
func NewJournalStore(pebble *PebbleStore, applier RaftApplier) *JournalStore {
	return &JournalStore{pebble: pebble, applier: applier}
}

// Get returns the domain's setting, or (nil, nil) when none is set.
func (s *JournalStore) Get(domain string) (*bongov1.JournalSetting, error) {
	data, err := s.pebble.Get(JournalKey(domain))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("journal get %q: %w", domain, err)
	}
	var j bongov1.JournalSetting
	if err := proto.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("journal get %q: unmarshal: %w", domain, err)
	}
	return &j, nil
}

// Put stores the setting, stamping updated_at and updated_by. The address must
// already be normalised by the caller (NormalizeJournalAddress); it is checked
// again here.
func (s *JournalStore) Put(domain string, j *bongov1.JournalSetting, updatedBy string) error {
	c := proto.Clone(j).(*bongov1.JournalSetting)
	if c.Enabled {
		addr, err := NormalizeJournalAddress(c.Address)
		if err != nil {
			return err
		}
		c.Address = addr
	}
	c.UpdatedAt = time.Now().Unix()
	c.UpdatedBy = updatedBy
	data, err := proto.Marshal(c)
	if err != nil {
		return fmt.Errorf("journal put %q: marshal: %w", domain, err)
	}
	cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: JournalKey(domain), Value: data}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("journal put %q: raft: %w", domain, err)
	}
	return nil
}

// Delete removes the domain's setting.
func (s *JournalStore) Delete(domain string) error {
	cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_DELETE, Key: JournalKey(domain)}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("journal delete %q: raft: %w", domain, err)
	}
	return nil
}

// DomainsJournaledTo returns the domains whose enabled journal setting names
// userID as the local journal account. Scan errors are returned so callers
// fail closed.
func (s *JournalStore) DomainsJournaledTo(userID string) ([]string, error) {
	if userID == "" {
		return nil, nil
	}
	iter, err := s.pebble.PrefixScan([]byte("/system/domain/"))
	if err != nil {
		return nil, fmt.Errorf("journal scan: %w", err)
	}
	defer iter.Close()
	var out []string
	for iter.Next() {
		key := string(iter.Key())
		rest := strings.TrimPrefix(key, "/system/domain/")
		domain, ok := strings.CutSuffix(rest, "/journal")
		if !ok || domain == "" || strings.Contains(domain, "/") {
			continue
		}
		v, err := iter.Value()
		if err != nil {
			return nil, fmt.Errorf("journal scan: %w", err)
		}
		var j bongov1.JournalSetting
		if err := proto.Unmarshal(v, &j); err != nil {
			return nil, fmt.Errorf("journal scan %q: %w", domain, err)
		}
		if j.Enabled && j.UserId == userID {
			out = append(out, domain)
		}
	}
	return out, nil
}

// UserPrimaryDomain returns the domain of userID's primary address, lower
// case, and whether the profile exists. It is what decides which domain's
// journal a user belongs to; an alias-domain address of the user maps to the
// same primary domain because the lookup goes through the account.
func UserPrimaryDomain(ps *PebbleStore, userID string) (domain string, exists bool, err error) {
	if userID == "" {
		return "", false, nil
	}
	p, err := loadProfile(ps.Get, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	email := strings.ToLower(strings.TrimSpace(p.Email))
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return "", true, nil
	}
	return email[at+1:], true, nil
}

// LoadUserProfile reads a user's profile. A missing profile is ErrNotFound.
func LoadUserProfile(ps *PebbleStore, userID string) (*bongov1.UserProfile, error) {
	return loadProfile(ps.Get, userID)
}
