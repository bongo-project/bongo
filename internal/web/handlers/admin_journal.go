package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// maxJournalFormBytes bounds the journal form body: a mode and one address.
const maxJournalFormBytes = 8 << 10

// Journal modes of the form.
const (
	journalModeOff      = "off"
	journalModeLocal    = "local"
	journalModeExternal = "external"
)

// journalAddressLookup finds the account an address belongs to.
// *store.AddressStore is the production implementation.
type journalAddressLookup interface {
	Get(address string) (*bongov1.AddressRecord, bool, error)
}

// AdminJournalHandler serves the per-domain journal page.
type AdminJournalHandler struct {
	journals *store.JournalStore
	pebble   *store.PebbleStore
	addrs    journalAddressLookup
	logger   *slog.Logger
}

// NewAdminJournalHandler creates the handler.
func NewAdminJournalHandler(journals *store.JournalStore, pebble *store.PebbleStore, addrs journalAddressLookup, logger *slog.Logger) *AdminJournalHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &AdminJournalHandler{journals: journals, pebble: pebble, addrs: addrs, logger: logger}
}

// Show renders the journal setting of one domain.
//
// GET /admin/domains/{domain}/journal
func (h *AdminJournalHandler) Show(w http.ResponseWriter, r *http.Request) {
	domain, ok := h.scoped(w, r)
	if !ok {
		return
	}
	_, email := middleware.UserFromContext(r.Context())
	cur, err := h.journals.Get(domain)
	if err != nil {
		h.logger.Error("admin: reading journal setting failed", "domain", domain, "error", err)
		h.fail(w, r, http.StatusInternalServerError, "admin.journal.errFailed")
		return
	}
	f := h.formFor(domain, cur, middleware.AdminScopeFromContext(r.Context()))
	f.Saved = r.URL.Query().Get("saved") == "1"
	templ.Handler(templates.AdminJournal(f, email)).ServeHTTP(w, r)
}

// Save validates and stores the setting.
//
// POST /admin/domains/{domain}/journal
func (h *AdminJournalHandler) Save(w http.ResponseWriter, r *http.Request) {
	domain, ok := h.scoped(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJournalFormBytes)
	if err := r.ParseForm(); err != nil {
		h.fail(w, r, http.StatusBadRequest, "admin.journal.errFailed")
		return
	}
	userID, email := middleware.UserFromContext(r.Context())
	scope := middleware.AdminScopeFromContext(r.Context())

	cur, err := h.journals.Get(domain)
	if err != nil {
		h.logger.Error("admin: reading journal setting failed", "domain", domain, "error", err)
		h.fail(w, r, http.StatusInternalServerError, "admin.journal.errFailed")
		return
	}
	mode := strings.TrimSpace(r.FormValue("mode"))
	if mode != journalModeOff && mode != journalModeLocal && mode != journalModeExternal {
		h.fail(w, r, http.StatusBadRequest, "admin.journal.errMode")
		return
	}

	// A delegated admin may not point a copy outside the server, nor change or
	// clear a copy a global admin pointed outside the domain.
	if !scope.Global {
		mayChange, err := h.delegateMayChange(domain, cur)
		if err != nil {
			h.logger.Error("admin: reading journal account failed", "domain", domain, "error", err)
			h.fail(w, r, http.StatusInternalServerError, "admin.journal.errFailed")
			return
		}
		if mode == journalModeExternal || !mayChange {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}

	next := &bongov1.JournalSetting{}
	switch mode {
	case journalModeOff:
		if cur == nil || !cur.Enabled {
			http.Redirect(w, r, "/admin/domains/"+domain+"/journal?saved=1", http.StatusSeeOther) // #nosec G710 -- domain passed the scope check
			return
		}
	case journalModeLocal:
		addr, uid, refusal := h.resolveLocal(domain, r.FormValue("address"), scope)
		if refusal != "" {
			h.refuse(w, r, domain, email, cur, mode, r.FormValue("address"), refusal)
			return
		}
		next = &bongov1.JournalSetting{Enabled: true, Address: addr, UserId: uid}
	case journalModeExternal:
		addr, refusal := h.checkExternal(r.FormValue("address"))
		if refusal != "" {
			h.refuse(w, r, domain, email, cur, mode, r.FormValue("address"), refusal)
			return
		}
		next = &bongov1.JournalSetting{Enabled: true, Address: addr}
	}

	if err := h.journals.Put(domain, next, userID); err != nil {
		h.logger.Error("admin: storing journal setting failed", "domain", domain, "admin", userID, "error", err)
		h.fail(w, r, http.StatusInternalServerError, "admin.journal.errFailed")
		return
	}
	// Admin data, not secrets: who changed which domain from what to what.
	h.logger.Info("journal: setting changed", "admin", userID, "domain", domain,
		"old_mode", journalModeOf(cur), "new_mode", journalModeOf(next),
		"old_address", cur.GetAddress(), "new_address", next.GetAddress())
	http.Redirect(w, r, "/admin/domains/"+domain+"/journal?saved=1", http.StatusSeeOther) // #nosec G710 -- domain is a hosted domain name that passed the scope check
}

// journalModeOf names a stored setting's mode.
func journalModeOf(j *bongov1.JournalSetting) string {
	switch {
	case j == nil || !j.Enabled:
		return journalModeOff
	case j.UserId != "":
		return journalModeLocal
	default:
		return journalModeExternal
	}
}

// delegateMayChange reports whether a domain administrator of domain may
// change or clear the current setting: only when it is off or names a local
// account whose primary address is on domain. An external setting, or one a
// global administrator pointed at an account of another domain, stays with
// the global administrators. When the local account no longer exists, the
// stored address's domain decides, so a domain administrator can still repair
// a setting of their own domain whose account was deleted.
func (h *AdminJournalHandler) delegateMayChange(domain string, cur *bongov1.JournalSetting) (bool, error) {
	switch journalModeOf(cur) {
	case journalModeOff:
		return true, nil
	case journalModeExternal:
		return false, nil
	}
	dom, exists, err := store.UserPrimaryDomain(h.pebble, cur.UserId)
	if err != nil {
		return false, err
	}
	if !exists {
		at := strings.LastIndex(cur.Address, "@")
		return at >= 0 && strings.EqualFold(cur.Address[at+1:], domain), nil
	}
	return dom == domain, nil
}

// Refusal message ids.
const (
	journalRefusalAddress = "admin.journal.errAddress"
	journalRefusalAccount = "admin.journal.errAccount"
	journalRefusalHosted  = "admin.journal.errHosted"
)

// resolveLocal checks a local journal address: a plain address that names a
// live person account (not a resource, shared inbox or group). A disabled
// account is allowed, since a dedicated journal account usually cannot log in.
// A domain administrator may only name an account whose primary address is on
// the domain; every other answer is the same refusal, so the page is no
// account-existence oracle across domains.
func (h *AdminJournalHandler) resolveLocal(domain, raw string, scope middleware.AdminScope) (addr, userID, refusal string) {
	addr, err := store.NormalizeJournalAddress(raw)
	if err != nil {
		return "", "", journalRefusalAddress
	}
	rec, ok, err := h.addrs.Get(addr)
	if err != nil {
		h.logger.Error("admin: journal address lookup failed", "domain", domain, "error", err)
		return "", "", journalRefusalAccount
	}
	if !ok || rec.UserId == "" || rec.Kind == store.AddressKindGroup || (rec.Kind != "primary" && rec.Kind != "alias") {
		return "", "", journalRefusalAccount
	}
	prof, err := h.profile(rec.UserId)
	if err != nil || prof == nil || prof.Kind != "" {
		return "", "", journalRefusalAccount
	}
	if !scope.Global {
		dom, exists, err := store.UserPrimaryDomain(h.pebble, rec.UserId)
		if err != nil || !exists || dom != domain {
			return "", "", journalRefusalAccount
		}
	}
	return addr, rec.UserId, ""
}

// checkExternal checks an external journal address: a plain address that is
// not on a domain this server hosts (that would be a local account, which the
// local mode checks).
func (h *AdminJournalHandler) checkExternal(raw string) (addr, refusal string) {
	addr, err := store.NormalizeJournalAddress(raw)
	if err != nil {
		return "", journalRefusalAddress
	}
	at := strings.LastIndex(addr, "@")
	hosted, err := store.DomainHosted(h.pebble, addr[at+1:])
	if err != nil {
		h.logger.Error("admin: journal address domain lookup failed", "error", err)
		return "", journalRefusalAddress
	}
	if hosted {
		return "", journalRefusalHosted
	}
	return addr, ""
}

func (h *AdminJournalHandler) profile(userID string) (*bongov1.UserProfile, error) {
	p, err := store.LoadUserProfile(h.pebble, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return p, err
}

// refuse re-renders the form with a 422 and the refusal text.
func (h *AdminJournalHandler) refuse(w http.ResponseWriter, r *http.Request, domain, email string, cur *bongov1.JournalSetting, mode, address, msgID string) {
	f := h.formFor(domain, cur, middleware.AdminScopeFromContext(r.Context()))
	f.Mode = mode
	f.Address = address
	f.Error = i18n.T(middleware.LocaleFromContext(r.Context()), msgID)
	templ.Handler(templates.AdminJournal(f, email), templ.WithStatus(http.StatusUnprocessableEntity)).ServeHTTP(w, r)
}

// scoped resolves the domain from the path and applies the scope rules: a
// domain administrator gets one 403 for an out-of-scope and a missing domain;
// a global administrator gets 404 for a missing domain and 400 for an alias
// domain, whose target's setting applies.
func (h *AdminJournalHandler) scoped(w http.ResponseWriter, r *http.Request) (string, bool) {
	domain := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "domain")))
	scope := middleware.AdminScopeFromContext(r.Context())
	forbidden := func() (string, bool) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return "", false
	}
	if domain == "" || strings.Contains(domain, "/") || !scope.HasDomain(domain) {
		return forbidden()
	}
	hosted, err := store.DomainHosted(h.pebble, domain)
	if err != nil {
		h.logger.Error("admin: reading domain failed", "domain", domain, "error", err)
		h.fail(w, r, http.StatusInternalServerError, "admin.journal.errFailed")
		return "", false
	}
	if !hosted {
		if !scope.Global {
			return forbidden()
		}
		http.Error(w, "domain not found", http.StatusNotFound)
		return "", false
	}
	target, isAlias, err := store.DomainAliasOf(h.pebble, domain)
	if err != nil {
		h.logger.Error("admin: reading alias domain failed", "domain", domain, "error", err)
		h.fail(w, r, http.StatusInternalServerError, "admin.journal.errFailed")
		return "", false
	}
	if isAlias {
		msg := i18n.T(middleware.LocaleFromContext(r.Context()), "admin.journal.aliasDomain")
		http.Error(w, msg+" "+target, http.StatusBadRequest)
		return "", false
	}
	return domain, true
}

func (h *AdminJournalHandler) formFor(domain string, cur *bongov1.JournalSetting, scope middleware.AdminScope) templates.JournalForm {
	f := templates.JournalForm{
		Domain:      domain,
		Mode:        journalModeOf(cur),
		Address:     cur.GetAddress(),
		CanExternal: scope.Global,
	}
	// A delegated admin sees read only what they may not change: an external
	// copy, or an account of another domain. A read error shows it read only
	// too; Save refuses with a 500 on the same error.
	if !scope.Global {
		mayChange, err := h.delegateMayChange(domain, cur)
		if err != nil {
			h.logger.Error("admin: reading journal account failed", "domain", domain, "error", err)
		}
		f.ReadOnly = !mayChange
		f.OtherDomain = f.ReadOnly && f.Mode == journalModeLocal
	}
	if f.Mode == journalModeLocal {
		if p, err := h.profile(cur.UserId); err == nil && p == nil {
			f.AccountMissing = true
		}
	}
	return f
}

func (h *AdminJournalHandler) fail(w http.ResponseWriter, r *http.Request, status int, msgID string) {
	http.Error(w, i18n.T(middleware.LocaleFromContext(r.Context()), msgID), status)
}
