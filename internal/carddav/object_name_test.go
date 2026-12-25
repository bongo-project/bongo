package carddav

import (
	"net/http"
	"testing"

	"github.com/emersion/go-webdav/carddav"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestPutRefusesObjectNamesThatAreNotOnePathSegment(t *testing.T) {
	b, userID := newTestBackend(t)
	h := &carddav.Handler{Backend: b, Prefix: "/carddav"}
	for name, want := range map[string]int{
		"..%5Cpub%5Cx": http.StatusBadRequest, "a%0Ab": http.StatusBadRequest, "abc_1@google.com": http.StatusCreated, "50%25": http.StatusCreated,
	} {
		if w := davDo(h, userID, http.MethodPut, name, quotaVCFBody("A"), nil); w.Code != want {
			t.Errorf("PUT %s = %d, want %d: %s", name, w.Code, want, w.Body)
		}
	}
	// An object stored under such a name before the rule can still be changed.
	if _, err := b.contacts.Create(userID, &bongov1.Contact{Guid: `old\name`, DisplayName: "Old"}); err != nil {
		t.Fatal(err)
	}
	if w := davDo(h, userID, http.MethodPut, "old%5Cname", quotaVCFBody("New"), nil); !okPut(w) {
		t.Errorf("update of an existing object = %d", w.Code)
	}
}
