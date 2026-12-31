package agent

import (
	"testing"

	"github.com/bongo-project/bongo/internal/backup"
	"github.com/bongo-project/bongo/internal/config"
)

// A restore accepts every message the server could have stored: IMAP APPEND
// and the mbox import take more than the default SMTP limit.
func TestRestoreBlobLimitIsNotTheSMTPLimit(t *testing.T) {
	for _, tc := range []struct {
		smtp string
		want int64
	}{{"1MB", backup.MaxValueLen}, {"200MB", 0}} {
		cfg := config.Defaults()
		cfg.SMTP.Limits.MaxMessageSize = tc.smtp
		a := &Agent{Config: cfg}
		want := tc.want
		if want == 0 {
			want = cfg.SMTP.Limits.MaxMessageSizeBytes()
		}
		if got := a.newRestorer(nil).MaxBlobBytes; got != want {
			t.Errorf("smtp limit %s: MaxBlobBytes = %d, want %d", tc.smtp, got, want)
		}
	}
}
