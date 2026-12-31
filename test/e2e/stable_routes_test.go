//go:build e2e

package e2e

import (
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// stableRoutes maps each path of docs/compatibility.md, "HTTP routes users
// bookmark", to a request that must reach it. An empty value names a test that
// needs real data instead.
var stableRoutes = map[string]string{
	"/login": "/login", "/login/2fa": "/login/2fa", "/logout": "",
	"/": "/", "/summary": "/summary", "/mail/{mailbox}": "/mail/INBOX", "/mail/INBOX": "/mail/INBOX",
	"/mail/{mailbox}/{uid}": "", "/compose": "/compose", "/search": "/search?q=hello",
	"/calendar": "/calendar", "/calendar/{year}/{month}": "/calendar/2027/1",
	"/calendar/week/{year}/{week}":       "/calendar/week/2027/2",
	"/calendar/day/{year}/{month}/{day}": "/calendar/day/2027/1/2",
	"/calendar/agenda":                   "/calendar/agenda", "/tasks": "/tasks", "/contacts": "/contacts",
	"/settings": "/settings", "/settings/security": "/settings/security",
	"/admin": "/admin", "/admin/users": "/admin/users", "/admin/domains": "/admin/domains",
	"/admin/aliases": "/admin/aliases", "/admin/queue": "/admin/queue", "/admin/settings": "/admin/settings",
	"/caldav/": "/caldav/", "/carddav/": "/carddav/",
	"/.well-known/caldav": "/.well-known/caldav", "/.well-known/carddav": "/.well-known/carddav",
	"/.well-known/autoconfig/mail/config-v1.1.xml": "/.well-known/autoconfig/mail/config-v1.1.xml?emailaddress=admin@routes.test",
	"/mail/config-v1.1.xml":                        "/mail/config-v1.1.xml?emailaddress=admin@routes.test",
	"/autodiscover/autodiscover.xml":               "/autodiscover/autodiscover.xml",
	"/.well-known/mobileconfig":                    "/.well-known/mobileconfig?email=admin@routes.test",
	"/pub/calendar/{owner}/{calendar}/{token}.ics": "",
	"/device-link/{user}/{token}":                  "",
	"/health/live":                                 "/health/live", "/health/ready": "/health/ready",
}

func TestStableRoutesAreServed(t *testing.T) {
	raw, err := os.ReadFile("../../docs/compatibility.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "### HTTP routes users bookmark")
	if !ok {
		t.Fatal("the route section is gone")
	}
	section, _, _ = strings.Cut(section, "\nForm and fragment")
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile("`(/[^`]*)`").FindAllStringSubmatch(section, -1) {
		listed[m[1]] = true
		if _, ok := stableRoutes[m[1]]; !ok {
			t.Errorf("%s is promised but not in stableRoutes", m[1])
		}
	}
	for p := range stableRoutes {
		if !listed[p] {
			t.Errorf("%s left the promise in docs/compatibility.md", p)
		}
	}

	sc := setupSmokeAgent(t)
	sc.client.Timeout = 20 * time.Second
	sc.login(t, "admin@localhost", "admin")
	// Client configuration is served for hosted domains only.
	if code, body := sc.post(t, "/admin/domains", url.Values{"domain": {"routes.test"}}); code >= 400 {
		t.Fatalf("create domain: %d %s", code, body)
	}
	// A path no handler serves, so that the check below can fail.
	if code, _ := sc.get(t, "/no-such-page"); code != http.StatusNotFound {
		t.Fatalf("unknown path = %d, want 404", code)
	}
	for name, path := range stableRoutes {
		if path == "" {
			continue
		}
		code, _ := sc.get(t, path)
		if code == http.StatusNotFound || code >= 500 {
			t.Errorf("GET %s = %d", name, code)
		}
	}
	if code, _ := sc.post(t, "/logout", nil); code == http.StatusNotFound || code >= 400 {
		t.Errorf("POST /logout = %d", code)
	}
}
