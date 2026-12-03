package templates

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/web/middleware"
)

// The sample age never renders a count of 0 or 1 against a plural noun, in
// any locale.
func TestDiskSampledText(t *testing.T) {
	tests := []struct {
		ago     time.Duration
		recent  bool
		minutes int
	}{
		{0, true, 0},
		{59 * time.Second, true, 0},
		{time.Minute, true, 0},
		{2*time.Minute - time.Second, true, 0},
		{2 * time.Minute, false, 2},
		{90 * time.Minute, false, 90},
	}
	for _, loc := range []string{"en", "de", "es", "fr", "pt_BR"} {
		ctx := middleware.WithLocale(context.Background(), loc)
		for _, tc := range tests {
			t.Run(fmt.Sprintf("%s/%s", loc, tc.ago), func(t *testing.T) {
				got := diskSampledText(ctx, &DiskUsage{SampledAgo: tc.ago})
				want := i18n.T(loc, "admin.disk.sampledRecently")
				if !tc.recent {
					want = fmt.Sprintf(i18n.T(loc, "admin.disk.sampledAgo"), tc.minutes)
				}
				if got != want {
					t.Errorf("got %q, want %q", got, want)
				}
			})
		}
	}
}
