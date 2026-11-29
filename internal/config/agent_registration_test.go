package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The agent_server block decodes enabled and port from a real file: the
// shipped prod config plus the block (HCL requires the other blocks).
func TestLoadFileAgentRegistrationBlock(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("..", "..", "deploy", "bongo.prod.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(base), "agent_server") {
		t.Skip("prod config already has an agent_server block")
	}
	block := "\nagent_server {\n  enabled = true\n  port = 9400\n  tls {\n    cert_file = \"c.crt\"\n    key_file = \"c.key\"\n    ca_file = \"ca.pem\"\n  }\n}\n"
	path := filepath.Join(t.TempDir(), "bongo.hcl")
	if err := os.WriteFile(path, append(base, block...), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if !cfg.AgentRegistrationEnabled() || cfg.AgentRegistrationPort() != 9400 {
		t.Errorf("enabled = %v port = %d", cfg.AgentRegistrationEnabled(), cfg.AgentRegistrationPort())
	}
}
