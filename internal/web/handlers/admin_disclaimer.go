package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/a-h/templ"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// maxDisclaimerFormBytes bounds the form body: two fields of at most 8 KiB
// each after sanitising, with room for markup the sanitiser removes.
const maxDisclaimerFormBytes = 128 << 10

// AdminDisclaimerHandler serves the per-domain disclaimer page.
type AdminDisclaimerHandler struct {
	disclaimers *store.DisclaimerStore
	pebble      *store.PebbleStore
	logger      *slog.Logger
}

// NewAdminDisclaimerHandler creates the handler.
func NewAdminDisclaimerHandler(d *store.DisclaimerStore, pebble *store.PebbleStore, logger *slog.Logger) *AdminDisclaimerHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &AdminDisclaimerHandler{disclaimers: d, pebble: pebble, logger: logger}
}

// Show renders the disclaimer of one domain.
//
// GET /admin/domains/{domain}/disclaimer
func (h *AdminDisclaimerHandler) Show(w http.ResponseWriter, r *http.Request) {
	domain, ok := h.scoped(w, r)
	if !ok {
		return
	}
	_, email := middleware.UserFromContext(r.Context())
	d, err := h.disclaimers.Get(domain)
	if err != nil {
		h.logger.Error("admin: reading disclaimer failed", "domain", domain, "error", err)
		h.fail(w, r, http.StatusInternalServerError)
		return
	}
	f := formForDisclaimer(domain, d)
	q := r.URL.Query()
	f.Saved = q.Get("saved") == "1"
	f.Sanitised = q.Get("sanitised") == "1"
	templ.Handler(templates.AdminDisclaimer(f, email)).ServeHTTP(w, r)
}

// Save validates and stores the disclaimer.
//
// POST /admin/domains/{domain}/disclaimer
func (h *AdminDisclaimerHandler) Save(w http.ResponseWriter, r *http.Request) {
	domain, ok := h.scoped(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDisclaimerFormBytes)
	if err := r.ParseForm(); err != nil {
		h.fail(w, r, http.StatusBadRequest)
		return
	}
	userID, email := middleware.UserFromContext(r.Context())
	in := &bongov1.DomainDisclaimer{
		Enabled:       r.FormValue("enabled") == "1",
		Text:          r.FormValue("text"),
		Html:          r.FormValue("html"),
		AllRecipients: r.FormValue("external_only") != "1",
	}
	if err := h.disclaimers.Put(domain, in, userID); err != nil {
		var fe *store.DisclaimerFieldError
		if errors.As(err, &fe) {
			f := formForDisclaimer(domain, in)
			f.NoDisclaimer = false
			f.ErrField = fe.Field
			f.Error = i18n.T(middleware.LocaleFromContext(r.Context()), disclaimerErrID(fe.Field))
			templ.Handler(templates.AdminDisclaimer(f, email), templ.WithStatus(http.StatusUnprocessableEntity)).ServeHTTP(w, r)
			return
		}
		h.logger.Error("admin: storing disclaimer failed", "domain", domain, "admin", userID, "error", err)
		h.fail(w, r, http.StatusInternalServerError)
		return
	}
	h.logger.Info("disclaimer: disclaimer saved", "admin", userID, "domain", domain, "enabled", in.Enabled, "all_recipients", in.AllRecipients)
	target := "/admin/domains/" + domain + "/disclaimer?saved=1"
	if stored, err := h.disclaimers.Get(domain); err == nil && stored != nil && strings.TrimSpace(in.Html) != stored.Html {
		target += "&sanitised=1"
	}
	http.Redirect(w, r, target, http.StatusSeeOther) // #nosec G710 -- domain is a hosted domain name that passed the scope check
}

func (h *AdminDisclaimerHandler) scoped(w http.ResponseWriter, r *http.Request) (string, bool) {
	return scopedAdminDomain(w, r, h.pebble, h.logger, "admin.disclaimer.errFailed", "admin.disclaimer.aliasDomain")
}

func (h *AdminDisclaimerHandler) fail(w http.ResponseWriter, r *http.Request, status int) {
	http.Error(w, i18n.T(middleware.LocaleFromContext(r.Context()), "admin.disclaimer.errFailed"), status)
}

// formForDisclaimer builds the form values. Text and HTML are shown as stored
// and are escaped by the template, never rendered as markup.
func formForDisclaimer(domain string, d *bongov1.DomainDisclaimer) templates.DisclaimerForm {
	if d == nil {
		return templates.DisclaimerForm{Domain: domain, ExternalOnly: true, NoDisclaimer: true}
	}
	return templates.DisclaimerForm{
		Domain:       domain,
		Enabled:      d.Enabled,
		Text:         d.Text,
		HTML:         d.Html,
		ExternalOnly: !d.AllRecipients,
	}
}

func disclaimerErrID(field string) string {
	switch field {
	case "text":
		return "admin.disclaimer.errText"
	case "html":
		return "admin.disclaimer.errHTML"
	default:
		return "admin.disclaimer.errEmpty"
	}
}
