package i18n

import (
	"strings"
	"testing"
)

// The badge fills the signer name into mail.smimeSignedBy and the reason into
// mail.smimeInvalidBecause with Sprintf, so every translation of those keeps
// exactly one %s and the other texts keep none.
func TestSMIMEKeysKeepPlaceholders(t *testing.T) {
	fixed := []string{
		"mail.smimeReasonBadSignature", "mail.smimeReasonUntrusted",
		"mail.smimeReasonExpired", "mail.smimeReasonAddressMismatch", "mail.smimeReasonUnsupported",
		"mail.smimeEncrypted", "mail.smimeRevocationNotChecked",
	}
	for _, l := range AvailableLocales() {
		msgs := loadCatalogue(t, l.Code)
		for _, key := range []string{"mail.smimeSignedBy", "mail.smimeInvalidBecause"} {
			if got := strings.Count(msgs[key], "%"); got != 1 || !strings.Contains(msgs[key], "%s") {
				t.Errorf("%s %s = %q: want exactly one %%s and no other verb", l.Code, key, msgs[key])
			}
		}
		for _, key := range fixed {
			if msgs[key] == "" || strings.Contains(msgs[key], "%") {
				t.Errorf("%s %s = %q: want text without a placeholder", l.Code, key, msgs[key])
			}
		}
	}
}
