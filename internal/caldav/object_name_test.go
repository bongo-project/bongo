package caldav

import (
	"net/http"
	"strings"
	"testing"
)

func TestPutRefusesObjectNamesThatAreNotOnePathSegment(t *testing.T) {
	e := newTdEnv(t)
	event := quotaICSBody("u1", "A")
	todo := strings.ReplaceAll(strings.ReplaceAll(event, "VEVENT", "VTODO"), "DTSTART", "DUE")
	for _, tc := range []struct {
		cal, name, body string
		want            int
	}{
		{tdPersonal, "..%5Cpub%5Cx", event, http.StatusBadRequest},
		{tdPersonal, "a%0Ab", event, http.StatusBadRequest},
		{tdPersonal, "abc_1@google.com", event, http.StatusCreated},
		{tdTasks, "..%5Cpub%5Cy", todo, http.StatusBadRequest},
		{tdTasks, "t-1@google.com", todo, http.StatusCreated},
	} {
		if code, body := e.do(tdOwner, "PUT", tdPath(tc.cal, tc.name), tc.body, nil); code != tc.want {
			t.Errorf("PUT %s = %d, want %d: %s", tc.name, code, tc.want, body)
		}
	}
}
