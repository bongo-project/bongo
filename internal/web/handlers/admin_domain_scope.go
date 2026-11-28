package handlers

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
)

// scopedAdminDomain resolves {domain} for a per-domain admin page and applies
// the scope rules: a domain administrator gets one 403 for an out-of-scope and
// a missing domain; a global administrator gets 404 for a missing domain and
// 400 for an alias domain, whose target's setting applies. failID and aliasID
// are the message ids of the page's own failure and alias texts.
func scopedAdminDomain(w http.ResponseWriter, r *http.Request, pebble *store.PebbleStore, logger *slog.Logger, failID, aliasID string) (string, bool) {
	domain := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "domain")))
	scope := middleware.AdminScopeFromContext(r.Context())
	locale := middleware.LocaleFromContext(r.Context())
	forbidden := func() (string, bool) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return "", false
	}
	if domain == "" || strings.Contains(domain, "/") || !scope.HasDomain(domain) {
		return forbidden()
	}
	hosted, err := store.DomainHosted(pebble, domain)
	if err != nil {
		logger.Error("admin: reading domain failed", "domain", domain, "error", err)
		http.Error(w, i18n.T(locale, failID), http.StatusInternalServerError)
		return "", false
	}
	if !hosted {
		if !scope.Global {
			return forbidden()
		}
		http.Error(w, "domain not found", http.StatusNotFound)
		return "", false
	}
	target, isAlias, err := store.DomainAliasOf(pebble, domain)
	if err != nil {
		logger.Error("admin: reading alias domain failed", "domain", domain, "error", err)
		http.Error(w, i18n.T(locale, failID), http.StatusInternalServerError)
		return "", false
	}
	if isAlias {
		http.Error(w, i18n.T(locale, aliasID)+" "+target, http.StatusBadRequest)
		return "", false
	}
	return domain, true
}
