package handlers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/a-h/templ"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/mimesafe"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/sanitize"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// plainTextFromHTML returns the text of sanitized HTML with its line breaks. It
// is the text/plain copy of a rich message: a copy that differs from the HTML
// reads badly and counts against the message in spam filters.
func plainTextFromHTML(sanitizedHTML string) string {
	return strings.TrimSpace(strings.ReplaceAll(mimesafe.HTMLToText(sanitizedHTML), "\u00a0", " "))
}

// PreferencesHandler handles user preference endpoints.
type PreferencesHandler struct {
	prefs     *store.PreferenceStore
	forwarder *ForwardVerifier
	pebble    *store.PebbleStore
	applier   store.RaftApplier
}

// SetProfiles gives access to the user profile, which holds the name that the
// user's mail is sent under.
func (h *PreferencesHandler) SetProfiles(ps *store.PebbleStore, applier store.RaftApplier) {
	h.pebble, h.applier = ps, applier
}

// maxDisplayNameLen is the longest name, in characters, a user can set.
const maxDisplayNameLen = 100

// cleanDisplayName returns name as it is stored, and whether it is allowed. A
// name must not look like an address, or hold characters that are invisible or
// change the direction of the text: mail programs show it beside the address.
func cleanDisplayName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	bad := func(r rune) bool { return r == '@' || r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf) }
	return name, utf8.RuneCountInString(name) <= maxDisplayNameLen && !strings.ContainsFunc(name, bad)
}

// saveDisplayName stores the user's own name in the profile.
func (h *PreferencesHandler) saveDisplayName(userID, name string) error {
	if h.pebble == nil || h.applier == nil {
		return errors.New("no profile store")
	}
	defer lockUser(userID)()
	profile, err := store.LoadUserProfile(h.pebble, userID)
	if err != nil {
		return err
	}
	if profile.DisplayName == name {
		return nil
	}
	profile.DisplayName = name
	return saveUserProfile(h.applier, userID, profile)
}

// SetForwardVerifier injects the forwarding-target verifier. Without it the
// forward address is still saved, but nothing is forwarded until the target is
// verified.
func (h *PreferencesHandler) SetForwardVerifier(v *ForwardVerifier) { h.forwarder = v }

// NewPreferencesHandler creates a PreferencesHandler.
func NewPreferencesHandler(prefs *store.PreferenceStore) *PreferencesHandler {
	return &PreferencesHandler{prefs: prefs}
}

// ShowSettings renders the settings form.
func (h *PreferencesHandler) ShowSettings(w http.ResponseWriter, r *http.Request) {
	userID, email := middleware.UserFromContext(r.Context())
	prefs := h.prefs.Get(userID)
	flash := flashText(r)
	var fwd templates.ForwardView
	if h.forwarder != nil {
		fwd.Targets = h.forwarder.View(userID)
		fwd.Error = knownError(r, nil, forwardErrorIDs...)
	}
	name := ""
	if h.pebble != nil {
		profile, err := store.LoadUserProfile(h.pebble, userID)
		if err != nil {
			// An empty field would clear the name on the next save.
			http.Error(w, "Failed to load profile", http.StatusInternalServerError)
			return
		}
		name = profile.DisplayName
	}
	templ.Handler(templates.SettingsPage(prefs, email, name, flash, fwd)).ServeHTTP(w, r)
}

// SaveSettings processes the settings form.
func (h *PreferencesHandler) SaveSettings(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}

	prefs := h.prefs.Get(userID)

	// The settings page posts the whole form, marked with settings_form. The
	// theme, layout and density controls elsewhere post one field each
	// (bongo-components.js). Every field is applied only when it was sent, and
	// fields whose absence means "off" or "cleared" (the checkboxes and the
	// forward address) only with the whole form, so a one-field save cannot
	// reset the rest.
	full := r.Form.Has("settings_form")

	// Theme.
	switch r.FormValue("theme") {
	case "auto":
		prefs.Theme = bongov1.Theme_THEME_AUTO
	case "light":
		prefs.Theme = bongov1.Theme_THEME_LIGHT
	case "dark":
		prefs.Theme = bongov1.Theme_THEME_DARK
	}

	// Layout.
	switch r.FormValue("layout_mode") {
	case "list":
		prefs.LayoutMode = bongov1.LayoutMode_LAYOUT_LIST
	case "two-pane":
		prefs.LayoutMode = bongov1.LayoutMode_LAYOUT_TWO_PANE
	case "three-pane":
		prefs.LayoutMode = bongov1.LayoutMode_LAYOUT_THREE_PANE
	}

	// Density.
	switch r.FormValue("density") {
	case "compact":
		prefs.Density = bongov1.DisplayDensity_DENSITY_COMPACT
	case "comfortable":
		prefs.Density = bongov1.DisplayDensity_DENSITY_COMFORTABLE
	case "spacious":
		prefs.Density = bongov1.DisplayDensity_DENSITY_SPACIOUS
	}

	// Messages per page.
	switch r.FormValue("messages_per_page") {
	case "10":
		prefs.MessagesPerPage = 10
	case "25":
		prefs.MessagesPerPage = 25
	case "50":
		prefs.MessagesPerPage = 50
	case "100":
		prefs.MessagesPerPage = 100
	}

	// Default reply mode.
	switch r.FormValue("default_reply") {
	case "sender":
		prefs.DefaultReply = bongov1.DefaultReplyMode_REPLY_MODE_SENDER
	case "all":
		prefs.DefaultReply = bongov1.DefaultReplyMode_REPLY_MODE_ALL
	}

	// Signature: when the form includes signature_html (the rich editor always
	// posts it, even empty), apply it unconditionally so that clearing the field
	// also clears the stored signature. Fall back to the plain 'signature' field
	// only when signature_html is entirely absent from the form.
	// sanitize.Compose strips <script> elements and their text content, so the
	// plain-text derivation is safe even for malicious input.
	if r.Form.Has("signature_html") {
		cleaned := sanitize.Compose(r.FormValue("signature_html"))
		prefs.SignatureHtml = cleaned
		prefs.Signature = plainTextFromHTML(cleaned)
	} else if sig := r.FormValue("signature"); sig != "" {
		prefs.Signature = sig
	}
	// Time zone: only a name that loads is stored; anything else, or no field,
	// leaves the stored zone unchanged.
	if tz := r.FormValue("timezone"); tz != "" && tz != "Local" {
		if _, err := time.LoadLocation(tz); err == nil {
			prefs.Timezone = tz
		}
	}

	// Locale: stored as the offered code it matches; an unknown value leaves
	// the stored one unchanged.
	if code, ok := i18n.MatchLocale(r.FormValue("locale")); ok {
		prefs.Locale = code
	}

	// Start page. An unknown value leaves the stored one unchanged.
	switch r.FormValue("start_page") {
	case store.StartPageSummary, store.StartPageInbox:
		prefs.StartPage = r.FormValue("start_page")
	}

	// Infinite scroll: checkbox sends "1" when checked, absent when unchecked.
	if full {
		prefs.InfiniteScroll = r.FormValue("infinite_scroll") == "1"
	}

	flash := []flashKey{flashSettingsSaved}
	// With forwarding switched off the section is not shown, so the form carries
	// no forward fields: keep the stored address and copy flag as they are. When
	// the session state could not be read the switch is unknown, so fail closed
	// the same way.
	if full && !middleware.FeatureDisabled(r.Context(), store.FeatureForwarding) && !middleware.SessionStateUnavailable(r.Context()) {
		// Forwarding.
		fwdAddr := strings.TrimSpace(r.FormValue("forward_address"))
		if fwdAddr != "" {
			// Basic email validation.
			if !strings.Contains(fwdAddr, "@") || !strings.Contains(fwdAddr, ".") {
				fwdError(w, r, "settings.fwdInvalidAddress", http.StatusBadRequest)
				return
			}
			// Prevent forwarding to self.
			_, email := middleware.UserFromContext(r.Context())
			if strings.EqualFold(fwdAddr, email) {
				fwdError(w, r, "settings.fwdOwnAddress", http.StatusBadRequest)
				return
			}
		}
		// A new or changed target is only recorded as pending here and the
		// challenge mailed; the deliver stage forwards nothing until it is verified.
		if fwdAddr != "" && h.forwarder != nil {
			_, email := middleware.UserFromContext(r.Context())
			if err := h.forwarder.Ensure(userID, email, fwdAddr); err != nil {
				if note, soft := forwardOutcomeFlash(err); soft {
					flash = []flashKey{flashSettingsSavedNote, note}
				} else if errors.Is(err, ErrForwardInvalidAddress) {
					fwdError(w, r, "settings.fwdInvalidAddress", http.StatusBadRequest)
					return
				} else {
					fwdError(w, r, "settings.fwdErrStart", http.StatusInternalServerError)
					return
				}
			} else if h.forwarder.Pending(userID, fwdAddr) {
				flash = []flashKey{flashFwdSavedPending}
			}
		}
		prefs.ForwardAddress = fwdAddr
		prefs.ForwardKeepCopy = r.FormValue("forward_keep_copy") == "1"
		// Default to keeping a copy when no forwarding address is set.
		if fwdAddr == "" {
			prefs.ForwardKeepCopy = true
		}
	}

	// The name is in the profile, not in the preferences: two writes. Saving the
	// form again repairs a failure between them.
	if r.Form.Has("display_name") {
		name, ok := cleanDisplayName(r.FormValue("display_name"))
		if !ok {
			fwdError(w, r, "settings.errDisplayName", http.StatusBadRequest)
			return
		}
		if err := h.saveDisplayName(userID, name); err != nil {
			slog.Error("settings: display name not saved", "user_id", userID, "error", err)
			http.Error(w, "Failed to save profile", http.StatusInternalServerError)
			return
		}
	}

	if err := h.prefs.Set(userID, prefs); err != nil {
		http.Error(w, "Failed to save preferences", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, withFlash("/settings", flash...), http.StatusSeeOther)
}

// UserPrefsJSON returns preferences as JSON for Alpine.js hydration.
func (h *PreferencesHandler) UserPrefsJSON(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())
	prefs := h.prefs.Get(userID)

	resp := map[string]interface{}{
		"theme":             themeString(prefs.Theme),
		"layout_mode":       layoutString(prefs.LayoutMode),
		"density":           densityString(prefs.Density),
		"messages_per_page": prefs.MessagesPerPage,
		"default_reply":     replyString(prefs.DefaultReply),
		"signature":         prefs.Signature,
		"timezone":          prefs.Timezone,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		return
	}
}

func themeString(t bongov1.Theme) string {
	switch t {
	case bongov1.Theme_THEME_LIGHT:
		return "light"
	case bongov1.Theme_THEME_DARK:
		return "dark"
	default:
		return "auto"
	}
}

func layoutString(l bongov1.LayoutMode) string {
	switch l {
	case bongov1.LayoutMode_LAYOUT_TWO_PANE:
		return "two-pane"
	case bongov1.LayoutMode_LAYOUT_THREE_PANE:
		return "three-pane"
	default:
		return "list"
	}
}

func densityString(d bongov1.DisplayDensity) string {
	switch d {
	case bongov1.DisplayDensity_DENSITY_COMPACT:
		return "compact"
	case bongov1.DisplayDensity_DENSITY_SPACIOUS:
		return "spacious"
	default:
		return "comfortable"
	}
}

func replyString(r bongov1.DefaultReplyMode) string {
	switch r {
	case bongov1.DefaultReplyMode_REPLY_MODE_ALL:
		return "all"
	default:
		return "sender"
	}
}
