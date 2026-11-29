package handlers

import (
	"net/http"
	"testing"
)

// The locale field accepts every offered locale, stored as its canonical
// code, and leaves the stored value unchanged for anything else.
func TestSaveSettingsLocale(t *testing.T) {
	tests := []struct {
		name   string
		posted string
		want   string
	}{
		{"english", "en", "en"},
		{"french", "fr", "fr"},
		{"german", "de", "de"},
		{"spanish", "es", "es"},
		{"brazilian portuguese", "pt-BR", "pt-BR"},
		{"lower case tag", "pt-br", "pt-BR"},
		{"portuguese without region", "pt", "pt-BR"},
		{"european portuguese", "pt-PT", "pt-BR"},
		{"unknown keeps stored", "xx", "de"},
		{"unoffered language keeps stored", "nl", "de"},
		{"empty keeps stored", "", "de"},
		{"garbage keeps stored", "<script>", "de"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newPrefsTestEnv(t)
			const userID, email = "user-locale", "locale@example.com"

			setup := baseSettingsForm()
			setup.Set("locale", "de")
			if w := env.doSettingsPost(t, userID, email, setup); w.Code != http.StatusSeeOther {
				t.Fatalf("setup: expected 303, got %d", w.Code)
			}

			form := baseSettingsForm()
			form.Set("locale", tc.posted)
			if w := env.doSettingsPost(t, userID, email, form); w.Code != http.StatusSeeOther {
				t.Fatalf("expected 303, got %d: %s", w.Code, w.Body.String())
			}
			if got := env.prefStore.Get(userID).Locale; got != tc.want {
				t.Errorf("locale %q stored as %q, want %q", tc.posted, got, tc.want)
			}
		})
	}
}
