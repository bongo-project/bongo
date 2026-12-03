package templates

import (
	"context"
	"testing"

	"github.com/bongo-project/bongo/internal/web/middleware"
)

// A message without a subject shows the label in the reader's language in
// folder lists, threads and shared folders.
func TestSubjectTextIsLocalised(t *testing.T) {
	tests := []struct {
		locale, subject, want string
	}{
		{"en", "", "(no subject)"},
		{"de", "", "(kein Betreff)"},
		{"es", "", "(sin asunto)"},
		{"fr", "", "(sans objet)"},
		{"pt_BR", "", "(sem assunto)"},
		{"de", "Rechnung", "Rechnung"},
	}
	for _, tc := range tests {
		t.Run(tc.locale+"/"+tc.subject, func(t *testing.T) {
			ctx := middleware.WithLocale(context.Background(), tc.locale)
			if got := subjectText(ctx, tc.subject); got != tc.want {
				t.Errorf("subjectText(%q, %q) = %q, want %q", tc.locale, tc.subject, got, tc.want)
			}
		})
	}
}
