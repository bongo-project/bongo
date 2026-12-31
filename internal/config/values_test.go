package config

import (
	"log/slog"
	"strings"
	"testing"
)

func TestValidateValues(t *testing.T) {
	sa := func(s SpamAssassinConfig) func(*Config) {
		return func(c *Config) { c.Antispam.SpamAssassin = &s }
	}
	raft := func(f func(*RaftConfig)) func(*Config) {
		return func(c *Config) { f(&c.Cluster.Raft) }
	}
	for _, tc := range []struct {
		name string
		set  func(*Config)
		want string // "" when valid, else the key the error names
	}{
		{"defaults", func(*Config) {}, ""},
		{"level upper case", func(c *Config) { c.Telemetry.Log.Level = "WARN" }, ""},
		{"level unset", func(c *Config) { c.Telemetry.Log.Level = "" }, ""},
		{"level unknown", func(c *Config) { c.Telemetry.Log.Level = "warning" }, "telemetry.log.level"},
		{"format unknown", func(c *Config) { c.Telemetry.Log.Format = "logfmt" }, "telemetry.log.format"},
		{"blob gc on", func(c *Config) { c.Storage.BlobGC = "On" }, ""},
		{"blob gc dry-run", func(c *Config) { c.Storage.BlobGC = "dry-run" }, ""},
		{"blob gc typo", func(c *Config) { c.Storage.BlobGC = "onn" }, "storage.blob_gc"},
		{"dedup zero", func(c *Config) { c.Storage.AttachmentDedupMinSize = "0" }, ""},
		{"dedup bad", func(c *Config) { c.Storage.AttachmentDedupMinSize = "32 kilo" }, "storage.attachment_dedup_min_size"},
		{"message size", func(c *Config) { c.SMTP.Limits.MaxMessageSize = "50 MB" }, ""},
		{"message size unit", func(c *Config) { c.SMTP.Limits.MaxMessageSize = "50M" }, "smtp.limits.max_message_size"},
		{"message size zero", func(c *Config) { c.SMTP.Limits.MaxMessageSize = "0" }, "smtp.limits.max_message_size"},
		{"snapshot threshold", raft(func(r *RaftConfig) { r.SnapshotThreshold = -1 }), "cluster.raft.snapshot_threshold"},
		{"trailing logs", raft(func(r *RaftConfig) { r.TrailingLogs = -1 }), "cluster.raft.trailing_logs"},
		{"snapshot interval", raft(func(r *RaftConfig) { r.SnapshotInterval = "120" }), "cluster.raft.snapshot_interval"},
		{"pipeline poll", func(c *Config) { c.Pipeline.PollInterval = "0s" }, "pipeline.poll_interval"},
		{"queue poll", func(c *Config) { c.Queue = &QueueConfig{PollInterval: "-5s"} }, "queue.poll_interval"},
		{"relay", func(c *Config) { c.SMTP.Relay.Host = "[2001:db8::1]:587" }, ""},
		{"relay without port", func(c *Config) { c.SMTP.Relay.Host = "relay.example.com" }, "smtp.relay.host"},
		{"relay without host", func(c *Config) { c.SMTP.Relay.Host = ":25" }, "smtp.relay.host"},
		{"resolver port", func(c *Config) { c.SMTP.Relay.DNSSECResolver = "1.1.1.1:99999" }, "smtp.relay.dnssec_resolver"},
		{"threshold above default high", func(c *Config) { c.Antispam.Builtin.Threshold = 0.95 }, ""},
		{"threshold", func(c *Config) { c.Antispam.Builtin.Threshold = 5 }, "antispam.builtin.threshold"},
		{"high threshold", func(c *Config) { c.Antispam.Builtin.HighThreshold = -0.1 }, "antispam.builtin.high_threshold"},
		{"rspamd url", func(c *Config) { c.Antispam.Rspamd.URL = "rspamd:11333" }, "antispam.rspamd.url"},
		{"spamassassin", sa(SpamAssassinConfig{Host: "spamd", Port: 783, Timeout: "10s", Threshold: 4}), ""},
		{"spamassassin port", sa(SpamAssassinConfig{Port: 70000}), "antispam.spamassassin.port"},
		{"spamassassin timeout", sa(SpamAssassinConfig{Timeout: "30"}), "antispam.spamassassin.timeout"},
		{"spamassassin threshold", sa(SpamAssassinConfig{Threshold: -1}), "antispam.spamassassin.threshold"},
		{"dnsbl timeout", func(c *Config) { c.Antispam.DNSBL = &DNSBLConfig{Timeout: "5"} }, "antispam.dnsbl.timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			tc.set(cfg)
			err := cfg.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want+":")):
				t.Errorf("err = %v, want one naming %s", err, tc.want)
			}
		})
	}
	if got := (LogConfig{Level: "WARN"}).SlogLevel(); got != slog.LevelWarn {
		t.Errorf("SlogLevel(WARN) = %v", got)
	}
	// The value may hold a password.
	cfg := Defaults()
	cfg.Antispam.Rspamd.URL = "ftp://u:hunter2@x"
	if err := cfg.Validate(); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("rspamd url error: %v", err)
	}
}
