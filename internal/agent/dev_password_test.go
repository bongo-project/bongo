package agent

import (
	"testing"

	"github.com/bongo-project/bongo/internal/config"
)

// A dev server that other computers reach has its own administrator password;
// the documented one must not work next to it.
func TestDevPasswordReplacesTheDocumentedOne(t *testing.T) {
	cfg := config.Defaults()
	isolatePorts(t, cfg)
	cfg.Server.Role = "dev"
	cfg.SMTP.Enabled = false
	cfg.POP3.Enabled = false
	cfg.IMAP.Enabled = false
	const own = "chosen by the operator"
	a := runWiringAgent(t, cfg, testLogger(), func(a *Agent) { a.SetDevPassword(own) })

	if _, err := a.Auth.Authenticate("admin@localhost", own); err != nil {
		t.Errorf("the chosen password: %v", err)
	}
	if _, err := a.Auth.Authenticate("admin@localhost", "admin"); err == nil {
		t.Error("the documented password still works")
	}
}
