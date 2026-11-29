package handlers

import (
	"net/http"
	"slices"
	"time"

	"github.com/a-h/templ"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
)

// PendingRestartReader names the restart-class config keys whose value in the
// config file differs from the running configuration. haveFile is false when
// no config file is in use. It reads only.
type PendingRestartReader interface {
	PendingRestartKeys() (keys []string, haveFile bool, err error)
}

// ServiceAgent is one remote agent registered with this node. It carries no
// address and no meta, so neither can reach the page.
type ServiceAgent struct {
	ID       string
	Roles    []string
	Version  string
	LastSeen time.Time
}

// AgentLister reports whether agent registration is enabled on this node and
// the agents currently registered with it. It is called on every request.
type AgentLister interface {
	RegisteredAgents() (enabled bool, agents []ServiceAgent)
}

// SetAgentLister wires the agent list of the service overview.
func (h *AdminHandler) SetAgentLister(l AgentLister) { h.agentLister = l }

// SetServiceOverview wires the service overview: cfg is the running
// configuration (never a reloader baseline, so startup adjustments such as
// dev-mode plain HTTP show as they run) and pending reports the keys a
// restart would apply. A nil cfg renders an empty page.
func (h *AdminHandler) SetServiceOverview(cfg *config.Config, pending PendingRestartReader) {
	h.serviceCfg = cfg
	h.servicePending = pending
}

// ServicesOverview shows every protocol listener with its state and whether a
// configuration change on disk needs a restart to take effect. It is
// read-only and global-admin only: it exposes infrastructure layout. Only key
// names are shown, never values.
func (h *AdminHandler) ServicesOverview(w http.ResponseWriter, r *http.Request) {
	scope := middleware.AdminScopeFromContext(r.Context())
	if !requireGlobalAdmin(w, scope) {
		return
	}
	_, email := middleware.UserFromContext(r.Context())

	view := templates.ServicesView{HaveFile: true}
	var pending []string
	if h.servicePending != nil {
		keys, haveFile, err := h.servicePending.PendingRestartKeys()
		switch {
		case err != nil:
			view.Unreadable = true
		case !haveFile:
			view.HaveFile = false
		default:
			pending = keys
		}
	} else {
		view.HaveFile = false
	}
	view.PendingKeys = slices.Clone(pending)
	slices.Sort(view.PendingKeys)

	if h.serviceCfg != nil {
		for _, l := range h.serviceCfg.Listeners() {
			restart := "no"
			switch {
			case view.Unreadable:
				restart = "unknown"
			case slices.ContainsFunc(l.Keys, func(k string) bool { return slices.Contains(pending, k) }):
				restart = "yes"
			}
			view.Rows = append(view.Rows, templates.ServiceRow{
				ID:         l.ID,
				Enabled:    l.Enabled,
				Address:    l.Addr,
				Port:       l.Port,
				TLS:        string(l.TLS),
				CertSource: l.CertSource,
				OnWeb:      l.OnWeb,
				Restart:    restart,
			})
		}
	}

	if h.agentLister != nil {
		enabled, agents := h.agentLister.RegisteredAgents()
		view.AgentsEnabled = enabled
		for _, a := range agents {
			view.Agents = append(view.Agents, templates.ServiceAgentRow{
				ID:       a.ID,
				Roles:    slices.Clone(a.Roles),
				Version:  a.Version,
				LastSeen: a.LastSeen.UTC(),
			})
		}
	}

	templ.Handler(templates.AdminServicesOverview(view, email)).ServeHTTP(w, r)
}
