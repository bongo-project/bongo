package templates

import (
	"context"

	"github.com/bongo-project/bongo/internal/i18n"
)

// localeLabel is how a language selector names a locale: its own name, plus
// the translated beta marker for a catalogue still awaiting native-speaker
// review ("Português (Brasil) (beta)").
func localeLabel(ctx context.Context, name string, beta bool) string {
	if !beta {
		return name
	}
	return name + " (" + t(ctx, "settings.languageBeta") + ")"
}

// selectedLocale is the selector entry for a stored preference: the offered
// locale it matches, as the locale middleware resolves it, or English for an
// empty or unoffered value.
func selectedLocale(stored string) string {
	if code, ok := i18n.MatchLocale(stored); ok {
		return code
	}
	return "en"
}
