package handlers

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/bongo-project/bongo/internal/ldapauth"
	"github.com/bongo-project/bongo/internal/mail"
	"github.com/bongo-project/bongo/internal/store"
)

// maxGALSection is the most entries the GAL part of an autocomplete answer
// holds: local accounts first, then directory entries until it is full.
const maxGALSection = 10

// maxDirectoryResolves bounds the local-account reads one answer makes to
// check directory entries.
const maxDirectoryResolves = 10

// GALRequestsPerHour is the per-user budget of GET /api/gal calls, in memory
// and per node. A person typing in a compose box makes a few calls a second
// for a few seconds, so this leaves a long working day of autocomplete.
const GALRequestsPerHour = 600

// galDirectory is the directory search autocomplete adds to the local GAL.
// *ldapauth.Directory satisfies it. nil means no directory is configured.
type galDirectory interface {
	Search(domain, q string, limit int) ([]ldapauth.Hit, error)
}

// SetDirectorySearch adds directory entries (LDAP) to autocomplete. Without it
// only local accounts and groups are offered. A directory that cannot answer
// gives local results only.
func (h *ComposeHandler) SetDirectorySearch(d galDirectory) { h.galDir = d }

// SetGALLimiter sets the per-user budget of /api/gal calls, keyed by user id.
// nil means unlimited.
func (h *ComposeHandler) SetGALLimiter(rl *mail.RateLimiter) { h.galLimiter = rl }

// galAllowed charges the caller's budget. When it is spent it answers 429 with
// Retry-After (whole seconds, at least 1) and an empty JSON list, and reports
// false.
func (h *ComposeHandler) galAllowed(w http.ResponseWriter, userID string) bool {
	if h.galLimiter == nil || h.galLimiter.Allow(userID) {
		return true
	}
	secs := max(int(math.Ceil(h.galLimiter.RetryAfter(userID).Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte("[]"))
	return false
}

// directoryHit is one directory entry offered to the caller.
type directoryHit struct {
	Email       string
	DisplayName string
}

// directoryGALHits returns up to room directory entries for the caller's own
// domain, which is read from the stored profile on every call and never taken
// from the request. A disabled domain gives none (store.DirectoryDomainHidden,
// the rule the CardDAV Directory book applies too). Local accounts take
// precedence: an address already in seen is skipped, and an address that
// resolves to a local account is skipped when that account is hidden
// (store.DirectoryHidden: a user disabled here, or on a disabled domain, must
// not come back through the directory), a resource or a shared inbox (the
// local GAL offers those).
// The addresses it returns are added to seen. A directory outage is local
// results only; the directory package logs it, once per interval.
func (h *ComposeHandler) directoryGALHits(userID, q string, room int, seen map[string]bool) []directoryHit {
	if h.galDir == nil || h.pebble == nil || userID == "" || room <= 0 {
		return nil
	}
	domain, exists, err := store.UserPrimaryDomain(h.pebble, userID)
	if err != nil || !exists || domain == "" || store.DirectoryDomainHidden(h.pebble, domain) {
		return nil
	}
	hits, err := h.galDir.Search(domain, q, maxGALSection)
	if err != nil {
		return nil
	}
	suffix := "@" + domain
	var out []directoryHit
	resolves := 0
	for _, hit := range hits {
		if len(out) >= room {
			break
		}
		lower := strings.ToLower(hit.Mail)
		// Checked again here: the directory package scopes by domain, and
		// this is the line that stops a bug there reaching another tenant.
		if !strings.HasSuffix(lower, suffix) || seen[lower] {
			continue
		}
		if resolves >= maxDirectoryResolves {
			break
		}
		resolves++
		if h.localAccountBlocksHit(lower) {
			continue
		}
		seen[lower] = true
		out = append(out, directoryHit{Email: hit.Mail, DisplayName: hit.DisplayName})
	}
	return out
}

// localAccountBlocksHit reports whether an address belongs to a local account
// that the directory must not offer: one that is hidden (store.DirectoryHidden:
// disabled, or its primary domain is), a resource or a shared inbox. It uses
// the strict lookup, so a catch-all is never consulted.
//
// It fails closed. Only a plain miss lets the entry through: the resolver's
// "not a local address" carries no wrapped cause, the convention the journal
// and attachment-policy callers rely on as well. A wrapped error is an
// unavailable account or a store read that failed, and a group (which matches
// ErrRecipientUnavailable without wrapping) blocks too.
func (h *ComposeHandler) localAccountBlocksHit(addr string) bool {
	if h.resolver == nil {
		return false
	}
	uid, err := h.resolver.ResolveAccount(addr)
	if err != nil {
		return errors.Is(err, store.ErrRecipientUnavailable) || errors.Unwrap(err) != nil
	}
	if uid == "" {
		return false
	}
	p, err := store.LoadUserProfile(h.pebble, uid)
	return err != nil || p.Kind != "" || store.DirectoryHidden(h.pebble, p)
}
