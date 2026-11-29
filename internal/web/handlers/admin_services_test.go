package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/config"
)

type fakePending struct {
	keys     []string
	haveFile bool
	err      error
}

func (f fakePending) PendingRestartKeys() ([]string, bool, error) {
	return f.keys, f.haveFile, f.err
}

func servicesRequest(h *AdminHandler, method string, mut func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/admin/services", nil)
	r = mut(r)
	w := httptest.NewRecorder()
	h.ServicesOverview(w, r)
	return w
}

func servicesAsGlobal(r *http.Request) *http.Request { return withGlobalAdmin(r, "g1") }

// rowHTML returns the markup of the table row of one listener.
func rowHTML(t *testing.T, body, id string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)<tr data-listener="` + id + `">.*?</tr>`)
	m := re.FindString(body)
	if m == "" {
		t.Fatalf("no row for %s in:\n%s", id, body)
	}
	return m
}

func serverConfig() *config.Config {
	c := config.Defaults()
	c.Server.Role = "server"
	c.Server.BindAddr = "10.0.0.5"
	c.Web.SessionSecret = "visible-session-secret-must-never-render-0123456789"
	return c
}

func TestServicesOverview_GlobalAdminRows(t *testing.T) {
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetServiceOverview(serverConfig(), fakePending{keys: []string{"imap.port", "smtp.limits.max_connections"}, haveFile: true})
	w := servicesRequest(h, http.MethodGet, servicesAsGlobal)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, id := range []string{"smtp_mx", "submission", "submissions", "imap", "imaps", "pop3", "pop3s", "web", "caldav", "carddav"} {
		rowHTML(t, body, id)
	}
	// Restart is flagged on the IMAP rows only (imap.port belongs to the plain
	// IMAP listener; the coarse mapping also puts it on neither TLS row key).
	if !strings.Contains(rowHTML(t, body, "imap"), "admin.services.restart.yes") &&
		!strings.Contains(rowHTML(t, body, "imap"), ">Yes<") {
		t.Errorf("imap row not flagged: %s", rowHTML(t, body, "imap"))
	}
	for _, id := range []string{"smtp_mx", "submission", "submissions", "imaps", "pop3", "pop3s", "web", "caldav", "carddav"} {
		row := rowHTML(t, body, id)
		if strings.Contains(row, ">Yes<") || strings.Contains(row, "restart.yes") {
			t.Errorf("%s flagged for a restart it does not need: %s", id, row)
		}
	}
	// The full pending list also shows a key outside the listener set.
	for _, k := range []string{"imap.port", "smtp.limits.max_connections"} {
		if !strings.Contains(body, "<code>"+k+"</code>") {
			t.Errorf("pending key %s not listed", k)
		}
	}
	if !strings.Contains(body, "10.0.0.5") {
		t.Error("bind address not shown")
	}
	if !strings.Contains(body, "data-services-agents") {
		t.Error("agents section missing")
	}
}

func TestServicesOverview_NoPending(t *testing.T) {
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetServiceOverview(serverConfig(), fakePending{haveFile: true})
	body := servicesRequest(h, http.MethodGet, servicesAsGlobal).Body.String()
	if strings.Contains(body, "data-services-pending") || strings.Contains(body, "data-services-nofile") || strings.Contains(body, "data-services-unreadable") {
		t.Error("unexpected notice with nothing pending")
	}
	if strings.Contains(body, "restart.yes") || strings.Contains(body, ">Yes<") {
		t.Error("a row is flagged with nothing pending")
	}
}

func TestServicesOverview_States(t *testing.T) {
	tests := []struct {
		name        string
		pending     PendingRestartReader
		wantNoFile  bool
		wantUnread  bool
		wantUnknown bool
	}{
		{"reader error", fakePending{haveFile: true, err: errors.New("boom")}, false, true, true},
		{"no config file", fakePending{haveFile: false}, true, false, false},
		{"reader not wired", nil, true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
			h.SetServiceOverview(serverConfig(), tt.pending)
			w := servicesRequest(h, http.MethodGet, servicesAsGlobal)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			body := w.Body.String()
			if got := strings.Contains(body, "data-services-nofile"); got != tt.wantNoFile {
				t.Errorf("nofile notice = %v, want %v", got, tt.wantNoFile)
			}
			if got := strings.Contains(body, "data-services-unreadable"); got != tt.wantUnread {
				t.Errorf("unreadable notice = %v, want %v", got, tt.wantUnread)
			}
			unknown := strings.Contains(rowHTML(t, body, "imap"), "restart.unknown") || strings.Contains(rowHTML(t, body, "imap"), ">Unknown<")
			if unknown != tt.wantUnknown {
				t.Errorf("imap restart unknown = %v, want %v", unknown, tt.wantUnknown)
			}
			if strings.Contains(body, "boom") {
				t.Error("reader error text rendered")
			}
		})
	}
}

func TestServicesOverview_DomainAdminRefused(t *testing.T) {
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetServiceOverview(serverConfig(), fakePending{haveFile: true})
	w := servicesRequest(h, http.MethodGet, func(r *http.Request) *http.Request { return withDomainAdmin1(r, "d1") })
	if w.Code != http.StatusForbidden {
		t.Errorf("domain admin status = %d, want 403", w.Code)
	}
	if strings.Contains(w.Body.String(), "data-listener") {
		t.Error("listener data leaked to a domain admin")
	}
}

func TestServicesOverview_NilConfigRendersEmpty(t *testing.T) {
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	w := servicesRequest(h, http.MethodGet, servicesAsGlobal)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "data-listener") {
		t.Error("rows rendered without a config")
	}
}

func TestServicesOverview_NeverRendersSecrets(t *testing.T) {
	cfg := serverConfig()
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	// A pending secret key: only its name may appear.
	h.SetServiceOverview(cfg, fakePending{keys: []string{"web.session_secret"}, haveFile: true})
	body := servicesRequest(h, http.MethodGet, servicesAsGlobal).Body.String()
	if strings.Contains(body, cfg.Web.SessionSecret) {
		t.Error("session secret value rendered")
	}
	if !strings.Contains(body, "<code>web.session_secret</code>") {
		t.Error("secret key name not listed")
	}
}

type fakeAgentLister struct {
	enabled bool
	agents  []ServiceAgent
}

func (f fakeAgentLister) RegisteredAgents() (bool, []ServiceAgent) { return f.enabled, f.agents }

func TestServicesOverview_AgentList(t *testing.T) {
	seen := time.Date(2026, 11, 29, 8, 30, 15, 0, time.UTC)
	tests := []struct {
		name    string
		lister  AgentLister
		want    []string
		notWant []string
	}{
		{"no lister wired", nil, []string{`data-services-agents="disabled"`}, []string{`data-services-agents="list"`, `data-services-agents="per-node"`}},
		{"service off", fakeAgentLister{}, []string{`data-services-agents="disabled"`}, []string{`data-services-agents="list"`}},
		{"on with no agents", fakeAgentLister{enabled: true},
			[]string{`data-services-agents="per-node"`, `data-services-agents="none"`}, []string{`data-services-agents="list"`}},
		{"on with agents", fakeAgentLister{enabled: true, agents: []ServiceAgent{
			{ID: "<script>alert(1)</script>", Roles: []string{"imap", "smtp"}, Version: "v1.2.3", LastSeen: seen},
			{ID: "old", Roles: []string{"pop3"}, LastSeen: seen},
		}}, []string{
			`data-services-agents="list"`, `data-agent="old"`, "imap, smtp", "v1.2.3",
			"&lt;script&gt;alert(1)&lt;/script&gt;", "08:30:15",
		}, []string{"<script>alert(1)</script>", `data-services-agents="none"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
			h.SetServiceOverview(serverConfig(), fakePending{haveFile: true})
			if tt.lister != nil {
				h.SetAgentLister(tt.lister)
			}
			w := servicesRequest(h, http.MethodGet, servicesAsGlobal)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			body := w.Body.String()
			for _, s := range tt.want {
				if !strings.Contains(body, s) {
					t.Errorf("body lacks %q", s)
				}
			}
			for _, s := range tt.notWant {
				if strings.Contains(body, s) {
					t.Errorf("body contains %q", s)
				}
			}
		})
	}
}

// An agent with no version shows the localised unknown text, not an empty cell.
func TestServicesOverview_AgentVersionUnknown(t *testing.T) {
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetServiceOverview(serverConfig(), fakePending{haveFile: true})
	h.SetAgentLister(fakeAgentLister{enabled: true, agents: []ServiceAgent{{ID: "old", Roles: []string{"pop3"}}}})
	w := servicesRequest(h, http.MethodGet, servicesAsGlobal)
	row := regexp.MustCompile(`(?s)<tr data-agent="old">.*?</tr>`).FindString(w.Body.String())
	if row == "" {
		t.Fatalf("no row in %s", w.Body.String())
	}
	if !strings.Contains(row, "unknown") && !strings.Contains(row, "agentsVersionUnknown") {
		t.Errorf("row lacks the unknown-version text: %s", row)
	}
}

func TestServicesOverview_AgentListRefusedForDomainAdmin(t *testing.T) {
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetServiceOverview(serverConfig(), fakePending{haveFile: true})
	h.SetAgentLister(fakeAgentLister{enabled: true, agents: []ServiceAgent{{ID: "secret-agent-id"}}})
	w := servicesRequest(h, http.MethodGet, func(r *http.Request) *http.Request { return withDomainAdmin1(r, "d1") })
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	if strings.Contains(w.Body.String(), "secret-agent-id") {
		t.Error("agent id leaked to a domain admin")
	}
}
