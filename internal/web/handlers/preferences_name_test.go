package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestSettingsDisplayName(t *testing.T) {
	e := newPrefsTestEnv(t)
	applier := &directApplierTags{ps: e.ps}
	e.handler.SetProfiles(e.ps, applier)
	saveTestProfile(t, applier, "u1", &bongov1.UserProfile{Email: "a@example.com", DisplayName: "Al", IsAdmin: true, QuotaBytes: 7})

	tests := []struct {
		name, send string
		code       int
		want       string
	}{
		{"full name", "  Alice Example ", http.StatusSeeOther, "Alice Example"},
		{"accents", "Zoë Ångström", http.StatusSeeOther, "Zoë Ångström"},
		{"an address", "ceo@bank.example", http.StatusBadRequest, "Zoë Ångström"},
		{"line break", "Al\r\nBcc: x", http.StatusBadRequest, "Zoë Ångström"},
		{"text direction", "Al\u202eecila", http.StatusBadRequest, "Zoë Ångström"},
		{"too long", strings.Repeat("ä", 101), http.StatusBadRequest, "Zoë Ångström"},
		{"cleared", "", http.StatusSeeOther, ""},
		{"longest", strings.Repeat("ä", 100), http.StatusSeeOther, strings.Repeat("ä", 100)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			form := baseSettingsForm()
			form.Set("display_name", tt.send)
			if w := e.doSettingsPost(t, "u1", "a@example.com", form); w.Code != tt.code {
				t.Fatalf("status %d, want %d", w.Code, tt.code)
			}
			p, err := store.LoadUserProfile(e.ps, "u1")
			if err != nil {
				t.Fatal(err)
			}
			if p.DisplayName != tt.want {
				t.Errorf("name %q, want %q", p.DisplayName, tt.want)
			}
			if p.Email != "a@example.com" || !p.IsAdmin || p.QuotaBytes != 7 {
				t.Errorf("other profile fields changed: %v", p)
			}
		})
	}

	// A one-field save (theme, layout) leaves the name alone.
	e.doSettingsPost(t, "u1", "a@example.com", map[string][]string{"theme": {"dark"}})
	r := httptest.NewRequest(http.MethodGet, "/settings", nil)
	r = r.WithContext(middleware.WithUserContext(r.Context(), "u1", "a@example.com"))
	w := httptest.NewRecorder()
	e.handler.ShowSettings(w, r)
	if !strings.Contains(w.Body.String(), `value="`+strings.Repeat("ä", 100)+`"`) {
		t.Error("the settings page does not show the stored name")
	}
}
