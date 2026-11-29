package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/testutil"
	"github.com/bongo-project/bongo/internal/version"
)

// registrationTLS writes a CA and one leaf valid for both directions.
func registrationTLS(t *testing.T) config.TLSConfig {
	t.Helper()
	dir := t.TempDir()
	ca := testutil.NewCA(t, "good CA")
	certFile, keyFile := testutil.WriteLeaf(t, dir, "node", ca.Issue(t, "node"))
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, ca.CertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return config.TLSConfig{CertFile: certFile, KeyFile: keyFile, CAFile: caFile}
}

// TestAgentRegistrationEndToEnd starts a server node with the registration
// service on, registers a real agent client over mutual TLS and reads the
// agent back through /admin/services on the production router.
func TestAgentRegistrationEndToEnd(t *testing.T) {
	cfg := peerRunConfig(t, "127.0.0.1", "127.0.0.1")
	port := testutil.FreePorts(t, 1)[0]
	files := registrationTLS(t)
	cfg.AgentServer = &config.AgentConfig{Enabled: true, Port: port, TLS: files}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	a, stop := runAgentUntilReady(t, cfg)
	stopped := false
	defer func() {
		if !stopped {
			stop()
		}
	}()
	base := "http://127.0.0.1:" + strconv.Itoa(cfg.Web.Port)
	const pw = "pass-1234-xyz"
	if _, err := auth.CreateUser(a, a.Metadata, "root@localhost", "root@localhost", pw, true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	root := newAdminGroupsSession(t, base, "root@localhost", pw)

	if enabled, agents := a.RegisteredAgents(); !enabled || len(agents) != 0 {
		t.Fatalf("RegisteredAgents = %v, %v, want enabled and empty", enabled, agents)
	}
	_, body := root.get("/admin/services")
	if !strings.Contains(body, `data-services-agents="none"`) {
		t.Errorf("empty list not shown: enabled service with no agents")
	}

	// A second Agent in the agent role builds the client exactly as the
	// product does, so the version comes from internal/version.
	agentCfg := config.Defaults()
	agentCfg.Server.Role = "agent"
	agentCfg.AgentServer = &config.AgentConfig{ServerAddress: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), TLS: files}
	b := &Agent{Config: agentCfg, logger: testLogger()}
	client, err := b.newAgentClient("edge-imap", []string{"imap"}, "127.0.0.1:19999")
	if err != nil {
		t.Fatalf("newAgentClient: %v", err)
	}
	if err := client.Start(context.Background()); err != nil {
		t.Fatalf("client Start: %v", err)
	}
	defer client.Stop()

	enabled, agents := a.RegisteredAgents()
	if !enabled || len(agents) != 1 || agents[0].ID != "edge-imap" || agents[0].Version != version.Version {
		t.Fatalf("RegisteredAgents = %v, %+v", enabled, agents)
	}

	code, body := root.get("/admin/services")
	if code != 200 {
		t.Fatalf("status = %d", code)
	}
	for _, want := range []string{`data-agent="edge-imap"`, `data-services-agents="per-node"`, ">imap<", ">" + version.Version + "<"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, leak := range []string{"19999", "127.0.0.1:19999", files.CertFile, files.KeyFile, files.CAFile} {
		if strings.Contains(body, leak) {
			t.Errorf("page leaks %q", leak)
		}
	}

	// Shutdown closes the listener.
	client.Stop()
	stop()
	stopped = true
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err == nil {
		c.Close()
		t.Error("registration port still accepts connections after shutdown")
	}
	if enabled, _ := a.RegisteredAgents(); enabled {
		t.Error("RegisteredAgents still enabled after shutdown")
	}
}

// TestAgentRegistrationOffByDefault pins that a server without the block
// binds nothing and the page says registration is not enabled.
func TestAgentRegistrationOffByDefault(t *testing.T) {
	cfg := peerRunConfig(t, "127.0.0.1", "127.0.0.1")
	port := testutil.FreePorts(t, 1)[0]
	// The block exists but is not enabled: the port must stay unbound.
	cfg.AgentServer = &config.AgentConfig{Port: port, TLS: registrationTLS(t)}
	a, stop := runAgentUntilReady(t, cfg)
	defer stop()
	base := "http://127.0.0.1:" + strconv.Itoa(cfg.Web.Port)
	const pw = "pass-1234-xyz"
	if _, err := auth.CreateUser(a, a.Metadata, "root@localhost", "root@localhost", pw, true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	root := newAdminGroupsSession(t, base, "root@localhost", pw)
	_, body := root.get("/admin/services")
	if !strings.Contains(body, `data-services-agents="disabled"`) {
		t.Error("disabled text missing")
	}
	if strings.Contains(body, `data-services-agents="per-node"`) {
		t.Error("per-node text shown with the service off")
	}
	if dialOpen(net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
		t.Error("registration port bound with the service off")
	}
	if enabled, _ := a.RegisteredAgents(); enabled {
		t.Error("RegisteredAgents enabled with the service off")
	}
}
