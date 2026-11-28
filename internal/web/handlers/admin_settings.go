package handlers

import (
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/a-h/templ"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/settings"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
)

// maxSettingsFormBytes bounds a settings form read here: the longest is the
// DNSBL zone list, at most 20 zones of a few hundred bytes. In production
// RequireCSRF has usually parsed the form already (under its own 10 MiB
// limit), so this applies only when it has not; the store checks the zone
// list's raw length before parsing it either way.
const maxSettingsFormBytes = 64 << 10

// SettingsEditor is what the settings pages need of the settings service.
// *settings.Service is the production implementation.
type SettingsEditor interface {
	Effective(area string) ([]settings.Field, error)
	Save(area, adminID string, values map[string]string, clear []string) error
}

// AdminSettingsHandler serves the web-editable anti-spam and anti-virus
// settings. Every route is global-admin only.
type AdminSettingsHandler struct {
	svc    func() SettingsEditor
	logger *slog.Logger
}

// NewAdminSettingsHandler creates the handler. svc is called on every request,
// so the handler never holds a service that did not exist when it was built.
func NewAdminSettingsHandler(svc func() SettingsEditor, logger *slog.Logger) *AdminSettingsHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &AdminSettingsHandler{svc: svc, logger: logger}
}

// Index lists the settings areas.
//
// GET /admin/settings
func (h *AdminSettingsHandler) Index(w http.ResponseWriter, r *http.Request) {
	if !requireGlobalAdmin(w, middleware.AdminScopeFromContext(r.Context())) {
		return
	}
	_, email := middleware.UserFromContext(r.Context())
	templ.Handler(templates.AdminSettingsIndex(templates.SettingsIndexView{Areas: store.SettingsAreas}, email)).ServeHTTP(w, r)
}

// Show renders one area.
//
// GET /admin/settings/{area}
func (h *AdminSettingsHandler) Show(area string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireGlobalAdmin(w, middleware.AdminScopeFromContext(r.Context())) {
			return
		}
		fields, err := h.svc().Effective(area)
		if err != nil {
			h.logger.Error("admin settings: read failed", "area", area, "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		view := templates.SettingsAreaView{Area: area, Saved: r.URL.Query().Get("saved") == "1"}
		for _, f := range fields {
			view.Fields = append(view.Fields, fieldView(f))
		}
		h.render(w, r, http.StatusOK, view)
	}
}

// Save applies a submitted form.
//
// POST /admin/settings/{area}
func (h *AdminSettingsHandler) Save(area string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope := middleware.AdminScopeFromContext(r.Context())
		if !requireGlobalAdmin(w, scope) {
			return
		}
		adminID, _ := middleware.UserFromContext(r.Context())
		svc := h.svc()
		fields, err := svc.Effective(area)
		if err != nil {
			h.logger.Error("admin settings: read failed", "area", area, "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxSettingsFormBytes)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		values, clear := settingsFormChanges(r, fields)
		err = svc.Save(area, adminID, values, clear)
		if err == nil {
			http.Redirect(w, r, "/admin/settings/"+area+"?saved=1", http.StatusSeeOther)
			return
		}

		locale := middleware.LocaleFromContext(r.Context())
		view := templates.SettingsAreaView{Area: area}
		for _, f := range fields {
			view.Fields = append(view.Fields, submittedFieldView(f, r))
		}
		status := http.StatusInternalServerError
		if fe, ok := settings.IsFieldError(err); ok {
			status = http.StatusUnprocessableEntity
			msg := settingsErrorText(locale, area, fe)
			i := slices.IndexFunc(view.Fields, func(f templates.SettingsFieldView) bool { return f.Key == fe.Field })
			if i >= 0 {
				view.Fields[i].Error = msg
			} else {
				view.Error = msg
			}
		} else {
			// The error may wrap storage detail; log it (it carries no
			// submitted values) and show only the generic text.
			h.logger.Error("admin settings: save failed", "admin", adminID, "area", area, "error", err)
			view.Error = i18n.T(locale, "adminSettings.saveFailed")
		}
		h.render(w, r, status, view)
	}
}

func (h *AdminSettingsHandler) render(w http.ResponseWriter, r *http.Request, status int, view templates.SettingsAreaView) {
	_, email := middleware.UserFromContext(r.Context())
	w.WriteHeader(status)
	templ.Handler(templates.AdminSettingsArea(view, email)).ServeHTTP(w, r)
}

// settingsFormChanges turns a submitted form into the values and clear list of
// Save. Only keys the area has are read. A field is sent only when it differs
// from its effective value, so saving never pins a default into the store; a
// key the file set is passed on all the same, and the store refuses it.
func settingsFormChanges(r *http.Request, fields []settings.Field) (map[string]string, []string) {
	values := map[string]string{}
	var clear []string
	for _, f := range fields {
		if r.PostForm.Get("clear_"+f.Key) != "" {
			clear = append(clear, f.Key)
			continue
		}
		if !r.PostForm.Has(f.Key) {
			continue
		}
		v := r.PostForm.Get(f.Key)
		if f.Secret {
			if v != "" {
				values[f.Key] = v
			}
			continue
		}
		v = settingsNewlines(v)
		if v != f.Value {
			values[f.Key] = v
		}
	}
	return values, clear
}

func settingsNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// fieldView builds the view of a stored field. A credential never carries a
// value, whatever the editor returned.
func fieldView(f settings.Field) templates.SettingsFieldView {
	v := templates.SettingsFieldView{
		Key: f.Key, Kind: f.Kind, Value: f.Value,
		FromFile: f.FromFile, FromStore: f.FromStore,
		Secret: f.Secret, SecretSet: f.SecretSet,
	}
	if f.Secret {
		v.Value = ""
	}
	if f.Key == "on_failure" {
		v.Options = []string{"quarantine", "accept"}
	}
	return v
}

// submittedFieldView is fieldView with what the admin submitted in place of
// the effective value. A credential is never carried back.
func submittedFieldView(f settings.Field, r *http.Request) templates.SettingsFieldView {
	v := fieldView(f)
	if f.Secret {
		v.Clear = r.PostForm.Get("clear_"+f.Key) != ""
		return v
	}
	if !f.FromFile && r.PostForm.Has(f.Key) {
		v.Value = settingsNewlines(r.PostForm.Get(f.Key))
	}
	v.Clear = r.PostForm.Get("clear_"+f.Key) != ""
	return v
}

// settingsErrorText is "{field label}: {message}", translated. A code with no
// message falls back to a generic one, never the raw code.
func settingsErrorText(locale, area string, fe *settings.FieldError) string {
	label := fe.Field
	if k := "adminSettings.field." + area + "." + fe.Field; i18n.T(locale, k) != k {
		label = i18n.T(locale, k)
	}
	msgKey := "adminSettings.err." + fe.Code
	msg := i18n.T(locale, msgKey)
	if msg == msgKey {
		msg = i18n.T(locale, "adminSettings.err.generic")
	}
	return label + ": " + msg
}
