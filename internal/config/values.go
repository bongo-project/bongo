package config

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// logLevels and logFormats are the valid telemetry.log values. An empty value
// means the default. Levels are compared in lower case.
var (
	logLevels  = map[string]bool{"": true, "debug": true, "info": true, "warn": true, "error": true}
	logFormats = map[string]bool{"": true, "json": true, "text": true}
)

// validateValues refuses values that the accessors would otherwise replace with
// a default without a word, or that could only fail later, at the first use.
// An unset key stays valid everywhere.
func (c *Config) validateValues() error {
	if !logLevels[strings.ToLower(c.Telemetry.Log.Level)] {
		return fmt.Errorf("telemetry.log.level: unknown level %q (valid: debug, info, warn, error)", c.Telemetry.Log.Level)
	}
	if !logFormats[c.Telemetry.Log.Format] {
		return fmt.Errorf("telemetry.log.format: unknown format %q (valid: json, text)", c.Telemetry.Log.Format)
	}

	if _, ok := parseBlobGCMode(c.Storage.BlobGC); !ok {
		return fmt.Errorf("storage.blob_gc: unknown mode %q (valid: off, dryrun, on)", c.Storage.BlobGC)
	}
	if v := c.Storage.AttachmentDedupMinSize; v != "" {
		if _, err := ParseSize(v); err != nil {
			return fmt.Errorf("storage.attachment_dedup_min_size: invalid value %q (use a size like \"32KB\", or \"0\" to never split)", v)
		}
	}
	if v := c.SMTP.Limits.MaxMessageSize; v != "" {
		if n, err := ParseSize(v); err != nil || n <= 0 {
			return fmt.Errorf("smtp.limits.max_message_size: invalid value %q (use a positive size like \"25MB\")", v)
		}
	}

	r := c.Cluster.Raft
	if r.SnapshotThreshold < 0 {
		return fmt.Errorf("cluster.raft.snapshot_threshold: must not be negative, got %d", r.SnapshotThreshold)
	}
	if r.TrailingLogs < 0 {
		return fmt.Errorf("cluster.raft.trailing_logs: must not be negative, got %d", r.TrailingLogs)
	}
	if err := positiveDuration("cluster.raft.snapshot_interval", r.SnapshotInterval); err != nil {
		return err
	}
	if err := positiveDuration("pipeline.poll_interval", c.Pipeline.PollInterval); err != nil {
		return err
	}
	if q := c.Queue; q != nil {
		if err := positiveDuration("queue.poll_interval", q.PollInterval); err != nil {
			return err
		}
	}

	if err := hostPort("smtp.relay.host", c.SMTP.Relay.Host); err != nil {
		return err
	}
	if err := hostPort("smtp.relay.dnssec_resolver", c.SMTP.Relay.DNSSECResolver); err != nil {
		return err
	}

	for _, k := range []struct {
		key string
		v   float64
	}{
		{"antispam.builtin.threshold", c.Antispam.Builtin.Threshold},
		{"antispam.builtin.high_threshold", c.Antispam.Builtin.HighThreshold},
	} {
		if !(k.v >= 0 && k.v <= 1) {
			return fmt.Errorf("%s: must be above 0 and at most 1, got %v (0 means the default)", k.key, k.v)
		}
	}
	if v := c.Antispam.Rspamd.URL; v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			// The value may hold credentials, so it is not quoted.
			return fmt.Errorf("antispam.rspamd.url: must be an http or https URL with a host")
		}
	}
	if sa := c.Antispam.SpamAssassin; sa != nil {
		if sa.Port < 0 || sa.Port > 65535 {
			return fmt.Errorf("antispam.spamassassin.port: must be 1 to 65535, got %d (0 means the default, %d)", sa.Port, saDefaultPort)
		}
		if err := positiveDuration("antispam.spamassassin.timeout", sa.Timeout); err != nil {
			return err
		}
		if !(sa.Threshold >= 0) {
			return fmt.Errorf("antispam.spamassassin.threshold: must not be negative, got %v (0 means the default, %v)", sa.Threshold, saDefaultThreshold)
		}
	}
	return c.Antispam.DNSBL.Validate()
}

// positiveDuration accepts an empty value (the default) or a positive Go
// duration.
func positiveDuration(key, v string) error {
	if v == "" {
		return nil
	}
	if d, err := time.ParseDuration(v); err != nil || d <= 0 {
		return fmt.Errorf("%s: invalid value %q (use a positive duration like \"5s\")", key, v)
	}
	return nil
}

// hostPort accepts an empty value or host:port with a numeric port.
func hostPort(key, v string) error {
	if v == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(v)
	if err == nil {
		var n int
		n, err = strconv.Atoi(port)
		if err == nil && host != "" && n >= 1 && n <= 65535 {
			return nil
		}
	}
	return fmt.Errorf("%s: invalid value %q (use host:port, such as \"mail.example.com:587\")", key, v)
}

// ValidateSessionSecret applies the session-secret rules shared by startup,
// reload and `bongo config check`. Every session, 2FA and setup cookie is
// HMAC'd with a key derived from this value; a weak secret is offline-guessable
// from a single observed cookie, after which an attacker can forge any cookie.
// Outside dev a secret is required and must be at least minSessionSecretLen
// bytes. The error never contains the secret.
func ValidateSessionSecret(role, secret string) error {
	const minSessionSecretLen = 32
	if role == "dev" {
		return nil
	}
	if secret == "" {
		return fmt.Errorf("web.session_secret is required outside dev mode")
	}
	if len(secret) < minSessionSecretLen {
		return fmt.Errorf("web.session_secret must be at least %d bytes (got %d); generate one with `openssl rand -base64 32`", minSessionSecretLen, len(secret))
	}
	return nil
}
