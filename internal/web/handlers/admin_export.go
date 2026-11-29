package handlers

import (
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
)

// SetExports wires the account export service. Without it the admin user page
// offers no export and the routes answer 404.
func (h *AdminHandler) SetExports(svc ExportService) { h.exports = svc }

// fillExports adds the export card data to the admin user page: the exports
// the viewing admin started for this account, never anyone else's.
func (h *AdminHandler) fillExports(r *http.Request, info *templates.AdminUserInfo) {
	if h.exports == nil {
		return
	}
	actor, _ := middleware.UserFromContext(r.Context())
	info.ExportAvailable = true
	info.Exports = exportViews(h.exports.List(info.UserID, actor), func(id string) string {
		return fmt.Sprintf("/admin/users/%s/exports/%s/download", info.UserID, id)
	})
}

// StartUserExport starts an export of a user's account on behalf of an admin
// whose scope covers the user. The download is offered to this admin only.
func (h *AdminHandler) StartUserExport(w http.ResponseWriter, r *http.Request) {
	userID := chi.URLParam(r, "userID")
	actor, _ := middleware.UserFromContext(r.Context())
	scope := middleware.AdminScopeFromContext(r.Context())
	if h.exports == nil {
		http.NotFound(w, r)
		return
	}
	if _, ok := h.requireUserAccess(w, scope, userID); !ok {
		return
	}
	if _, err := h.exports.Start(userID, actor); err != nil {
		status, msgID, wait := exportRefusal(err)
		if status == http.StatusInternalServerError {
			h.logger.Error("export: start failed", "user_id", userID, "requested_by", actor, "error", err)
		}
		setRetryAfter(w, wait)
		fwdError(w, r, msgID, status)
		return
	}
	h.logger.Info("export: started by an admin", "user_id", userID, "requested_by", actor)
	http.Redirect(w, r, withFlash(fmt.Sprintf("/admin/users/%s", userID), flashExportStarted), http.StatusSeeOther) // #nosec G710 -- fixed same-origin admin path
}

// DownloadUserExport serves an export the session admin started for a user.
// Authorisation is decided again on every request: the admin must still have
// scope over the user, and the export must be theirs. Every refusal is the
// same 404.
func (h *AdminHandler) DownloadUserExport(w http.ResponseWriter, r *http.Request) {
	userID := chi.URLParam(r, "userID")
	actor, _ := middleware.UserFromContext(r.Context())
	scope := middleware.AdminScopeFromContext(r.Context())
	if h.exports == nil {
		exportNotFound(w)
		return
	}
	if _, _, allowed := h.checkUserAccess(scope, userID); !allowed {
		exportNotFound(w)
		return
	}
	f, rec, err := h.exports.Open(userID, chi.URLParam(r, "eid"), actor)
	if err != nil {
		exportNotFound(w)
		return
	}
	defer f.Close()
	serveExport(w, r, f, rec)
}
