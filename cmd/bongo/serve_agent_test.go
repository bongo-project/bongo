package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/bongo-project/bongo/internal/logfilter"
	"github.com/bongo-project/bongo/internal/web/handlers"
)

// The serve path hands the agent the keys its configuration file set, so a
// stored setting never overrides a value the file pins. The agent role is
// used because NewAgent returns before opening storage or binding anything.
func TestNewServeAgentRecordsFileKeys(t *testing.T) {
	t.Setenv("BONGO_CONFIG", "")
	t.Setenv("BONGO_ROLE", "")
	t.Setenv("BONGO_BIND", "")
	t.Setenv("BONGO_JOIN", "")
	t.Setenv("BONGO_LOG-LEVEL", "")
	src, err := os.ReadFile("../../deploy/bongo.example.hcl")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	edits := []struct{ old, new string }{
		{`  role = "server"`, `  role = "agent"`},
		{`  # agents = ["smtp", "imap"]`, `  agents = ["smtp"]`},
		{"    enabled = true\n    # Score thresholds", "    enabled = false\n    # Score thresholds"},
		{"    # threshold      = 0.5\n", "    threshold      = 0.4\n"},
	}
	for _, e := range edits {
		if strings.Count(body, e.old) != 1 {
			t.Fatalf("example config does not hold exactly one %q", e.old)
		}
		body = strings.Replace(body, e.old, e.new, 1)
	}
	// The agent role needs its server; validation checks only that the
	// paths are named, nothing is opened.
	body += "\nagent_server {\n  address = \"127.0.0.1:8400\"\n  tls {\n    cert_file = \"agent.crt\"\n    key_file  = \"agent.key\"\n    ca_file   = \"ca.pem\"\n  }\n}\n"
	path := filepath.Join(t.TempDir(), "bongo.hcl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	v := viper.New()
	v.Set("config", path)
	cfg, _, _, fileKeys, err := loadServeConfigKeys(v)
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	lv := new(slog.LevelVar)
	a, err := newServeAgent(cfg, fileKeys, logger, handlers.NewLogSink(), lv, logfilter.New(lv))
	if err != nil {
		t.Fatal(err)
	}
	got := a.FileKeys()
	for _, k := range []string{"antispam.builtin.enabled", "antispam.builtin.threshold"} {
		if !got.Has(k) {
			t.Errorf("agent does not record %q as set by the file (keys %v)", k, got)
		}
	}
	if got.Has("antispam.builtin.high_threshold") {
		t.Error("agent records high_threshold, which the file leaves commented out")
	}
}
