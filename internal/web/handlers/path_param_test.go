package handlers

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
)

// What a link escaped comes back unchanged through the router.
func TestPathParamRoundTrip(t *testing.T) {
	var got string
	r := chi.NewRouter()
	r.Get("/x/{name}/detail", func(_ http.ResponseWriter, req *http.Request) { got = pathParam(req, "name") })
	for _, name := range []string{"plain", "INBOX/Important", "50%", "%41", "a%2Fb", "a%2Fb/c", `..\pub\x?a=b#c`, "a+b@x.test", "Entwürfe", "a b"} {
		got = "(not routed)"
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x/"+url.PathEscape(name)+"/detail", nil))
		if got != name {
			t.Errorf("%q came back as %q", name, got)
		}
	}
}
