package agent

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/auth"
)

// TestAdminServicesThroughTheProductionRouter checks the route, the global
// admin gate and the read-only contract on the real router.
func TestAdminServicesThroughTheProductionRouter(t *testing.T) {
	cfg := peerRunConfig(t, "127.0.0.1", "127.0.0.1")
	a, stop := runAgentUntilReady(t, cfg)
	defer stop()
	base := "http://127.0.0.1:" + strconv.Itoa(cfg.Web.Port)

	const pw = "pass-1234-xyz"
	for _, u := range []struct {
		email string
		admin bool
	}{{"root@localhost", true}, {"plain@a.test", false}} {
		if _, err := auth.CreateUser(a, a.Metadata, u.email, u.email, pw, u.admin); err != nil {
			t.Fatalf("CreateUser %s: %v", u.email, err)
		}
	}
	root := newAdminGroupsSession(t, base, "root@localhost", pw)
	plain := newAdminGroupsSession(t, base, "plain@a.test", pw)

	code, body := root.get("/admin/services")
	if code != http.StatusOK {
		t.Fatalf("global admin = %d", code)
	}
	for _, id := range []string{"smtp_mx", "imap", "web", "carddav"} {
		if !strings.Contains(body, `data-listener="`+id+`"`) {
			t.Errorf("row %s missing", id)
		}
	}
	if !strings.Contains(body, `href="/admin/services"`) {
		t.Error("navigation link missing")
	}
	if !strings.Contains(body, "data-services-nofile") {
		t.Error("an agent without a config file should say so")
	}
	if code, _ := plain.get("/admin/services"); code != http.StatusForbidden {
		t.Errorf("non-admin = %d, want 403", code)
	}
	if code, _, _ := root.post("/admin/services", url.Values{}, ""); code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", code)
	}
}
