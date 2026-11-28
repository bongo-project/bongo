// Package settings merges the web-editable settings (stored in Pebble, one
// record per area) with the configuration file and the defaults, validates
// them, and offers the read and save API the admin pages use.
//
// Precedence for every key: the value the configuration file set explicitly,
// else the stored value when it passes validation, else the default. A stored
// value that fails validation is logged by area and key (never its value) and
// skipped, so a bad record can never switch a scanner off or crash a node.
package settings

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
)

// Validation codes returned in FieldError.Code. They are stable identifiers,
// not display text: the admin pages translate them.
const (
	CodeRequired           = "required"
	CodeUnknownField       = "unknown_field"
	CodeSetInFile          = "set_in_file"
	CodeInvalidBool        = "invalid_bool"
	CodeInvalidNumber      = "invalid_number"
	CodeOutOfRange         = "out_of_range"
	CodeBelowTag           = "below_threshold"
	CodeInvalidURL         = "invalid_url"
	CodeInvalidHost        = "invalid_host"
	CodeInvalidDuration    = "invalid_duration"
	CodeInvalidPath        = "invalid_path"
	CodeInvalidValue       = "invalid_value"
	CodeInvalidZone        = "invalid_zone"
	CodeDuplicateZone      = "duplicate_zone"
	CodeTooManyZones       = "too_many_zones"
	CodeInvalidSecret      = "invalid_secret"
	CodeStageDisabledInCfg = "stage_disabled_in_file"
	// CodeReentryRequired refuses a scanner address change that would
	// send the credential in effect to the new address: the password must
	// be entered again (or cleared) in the same save.
	CodeReentryRequired = "credential_required"
	// CodeURLPinnedByFile refuses a scanner address change while the
	// configuration file sets the credential, which the web admin must
	// never redirect.
	CodeURLPinnedByFile = "credential_in_file"
)

// MaxZones bounds the DNSBL zone list.
const MaxZones = 20

// maxZonesBytes bounds the submitted zone list before it is parsed: a 253
// byte name, a weight and a line end fit well inside 300 bytes a zone.
const maxZonesBytes = MaxZones * 300

type kind int

const (
	kindBool kind = iota
	kindFloat
	kindString
	kindZones
)

func (k kind) String() string {
	switch k {
	case kindBool:
		return "bool"
	case kindFloat:
		return "number"
	case kindZones:
		return "zones"
	default:
		return "text"
	}
}

// spec describes one setting key.
type spec struct {
	key       string
	fileKey   string // schema path in the configuration file
	kind      kind
	secret    bool
	validate  func(v string) (norm string, code string)
	cfgString func(cfg *config.Config, fk config.FileKeys) string
}

func fmtFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

func boolStr(b bool) string { return strconv.FormatBool(b) }

func vBool(v string) (string, string) {
	v = strings.TrimSpace(v)
	if v != "true" && v != "false" {
		return "", CodeInvalidBool
	}
	return v, ""
}

// vFloat accepts a number in (lo, hi] and rejects NaN and infinities.
func vFloat(lo, hi float64) func(string) (string, string) {
	return func(v string) (string, string) {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", CodeInvalidNumber
		}
		if !(f > lo && f <= hi) {
			return "", CodeOutOfRange
		}
		return fmtFloat(f), ""
	}
}

func vDuration(lo, hi time.Duration) func(string) (string, string) {
	return func(v string) (string, string) {
		v = strings.TrimSpace(v)
		d, err := time.ParseDuration(v)
		if err != nil {
			return "", CodeInvalidDuration
		}
		if d < lo || d > hi {
			return "", CodeOutOfRange
		}
		return v, ""
	}
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f })
}

func vRspamdURL(v string) (string, string) {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 2048 || hasControl(v) {
		return "", CodeInvalidURL
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", CodeInvalidURL
	}
	return v, ""
}

func vSAHost(v string) (string, string) {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 253 || hasControl(v) || strings.ContainsAny(v, "/@?# \t\\") {
		return "", CodeInvalidHost
	}
	return v, ""
}

func vPort(v string) (string, string) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return "", CodeInvalidNumber
	}
	if n < 1 || n > 65535 {
		return "", CodeOutOfRange
	}
	return strconv.Itoa(n), ""
}

func vSocket(v string) (string, string) {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 4096 || !strings.HasPrefix(v, "/") || hasControl(v) {
		return "", CodeInvalidPath
	}
	return v, ""
}

func vOnFailure(v string) (string, string) {
	v = strings.TrimSpace(v)
	if v != "quarantine" && v != "accept" {
		return "", CodeInvalidValue
	}
	return v, ""
}

func vPassword(v string) (string, string) {
	if len(v) > 256 || hasControl(v) {
		return "", CodeInvalidSecret
	}
	return v, ""
}

// vZones parses and normalises the zone lines: "name weight" per line,
// lower-case names without a trailing dot, in the order given.
func vZones(v string) (string, string) {
	if len(v) > maxZonesBytes {
		return "", CodeTooManyZones
	}
	zs, err := store.ParseSettingsZones(v)
	if err != nil {
		return "", CodeInvalidZone
	}
	if len(zs) > MaxZones {
		return "", CodeTooManyZones
	}
	seen := make(map[string]bool, len(zs))
	lines := make([]string, 0, len(zs))
	for _, z := range zs {
		name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(z.Name)), ".")
		if !validDNSName(name) {
			return "", CodeInvalidZone
		}
		if seen[name] {
			return "", CodeDuplicateZone
		}
		seen[name] = true
		if math.IsNaN(z.Weight) || !(z.Weight > 0 && z.Weight <= 1) {
			return "", CodeOutOfRange
		}
		lines = append(lines, name+" "+fmtFloat(z.Weight))
	}
	return strings.Join(lines, "\n"), ""
}

// validDNSName accepts two or more LDH labels of 1 to 63 characters, 253 in
// all, with no leading or trailing hyphen.
func validDNSName(n string) bool {
	if n == "" || len(n) > 253 {
		return false
	}
	labels := strings.Split(n, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

const (
	minTimeout = 100 * time.Millisecond
	maxTimeout = 5 * time.Minute
)

// cfgBool reads an enabled flag from the configuration. When the file did not
// set the key the struct still holds the compiled default, so reading it is
// right; only antispam.builtin.enabled needs the file keys, because its
// default is true while the struct's zero value is false.
func cfgBool(get func(*config.Config) bool) func(*config.Config, config.FileKeys) string {
	return func(c *config.Config, _ config.FileKeys) string { return boolStr(get(c)) }
}

func clampThresholds(b config.AntispamBuiltin) (tag, high float64) {
	tag, high = b.Threshold, b.HighThreshold
	if !(tag > 0 && tag <= 1) {
		tag = 0.5
	}
	if !(high > 0 && high <= 1) {
		high = 0.9
	}
	if high < tag {
		high = tag
	}
	return tag, high
}

var specs = map[string][]spec{
	store.SettingsAreaAntispamBuiltin: {
		{key: "enabled", fileKey: "antispam.builtin.enabled", kind: kindBool, validate: vBool,
			// Defaults to true: the scorer has always run, and the struct's
			// zero value must never be read as "off".
			cfgString: func(c *config.Config, fk config.FileKeys) string {
				if fk.Has("antispam.builtin.enabled") {
					return boolStr(c.Antispam.Builtin.Enabled)
				}
				return "true"
			}},
		{key: "threshold", fileKey: "antispam.builtin.threshold", kind: kindFloat, validate: vFloat(0, 1),
			cfgString: func(c *config.Config, _ config.FileKeys) string {
				t, _ := clampThresholds(c.Antispam.Builtin)
				return fmtFloat(t)
			}},
		{key: "high_threshold", fileKey: "antispam.builtin.high_threshold", kind: kindFloat, validate: vFloat(0, 1),
			cfgString: func(c *config.Config, _ config.FileKeys) string {
				_, h := clampThresholds(c.Antispam.Builtin)
				return fmtFloat(h)
			}},
	},
	store.SettingsAreaRspamd: {
		{key: "enabled", fileKey: "antispam.rspamd.enabled", kind: kindBool, validate: vBool,
			cfgString: cfgBool(func(c *config.Config) bool { return c.Antispam.Rspamd.Enabled })},
		{key: "url", fileKey: "antispam.rspamd.url", kind: kindString, validate: vRspamdURL,
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antispam.Rspamd.RspamdURL() }},
		{key: "timeout", fileKey: "antispam.rspamd.timeout", kind: kindString, validate: vDuration(minTimeout, maxTimeout),
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antispam.Rspamd.RspamdTimeout().String() }},
		{key: "password", fileKey: "antispam.rspamd.password", kind: kindString, secret: true, validate: vPassword,
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antispam.Rspamd.Password }},
	},
	store.SettingsAreaSpamAssassin: {
		{key: "enabled", fileKey: "antispam.spamassassin.enabled", kind: kindBool, validate: vBool,
			cfgString: cfgBool(func(c *config.Config) bool { return c.Antispam.SpamAssassin.SAEnabled() })},
		{key: "host", fileKey: "antispam.spamassassin.host", kind: kindString, validate: vSAHost,
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antispam.SpamAssassin.SAHost() }},
		{key: "port", fileKey: "antispam.spamassassin.port", kind: kindString, validate: vPort,
			cfgString: func(c *config.Config, _ config.FileKeys) string {
				return strconv.Itoa(c.Antispam.SpamAssassin.SAPort())
			}},
		{key: "timeout", fileKey: "antispam.spamassassin.timeout", kind: kindString, validate: vDuration(minTimeout, maxTimeout),
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antispam.SpamAssassin.SATimeout().String() }},
		{key: "threshold", fileKey: "antispam.spamassassin.threshold", kind: kindFloat, validate: vFloat(0, 100),
			cfgString: func(c *config.Config, _ config.FileKeys) string {
				return fmtFloat(c.Antispam.SpamAssassin.SAThreshold())
			}},
	},
	store.SettingsAreaClamAV: {
		{key: "enabled", fileKey: "antivirus.clamav.enabled", kind: kindBool, validate: vBool,
			cfgString: cfgBool(func(c *config.Config) bool { return c.Antivirus.ClamAV.Enabled })},
		{key: "socket", fileKey: "antivirus.clamav.socket", kind: kindString, validate: vSocket,
			cfgString: func(c *config.Config, _ config.FileKeys) string {
				if c.Antivirus.ClamAV.Socket == "" {
					return "/var/run/clamav/clamd.ctl"
				}
				return c.Antivirus.ClamAV.Socket
			}},
		{key: "on_failure", fileKey: "antivirus.clamav.on_failure", kind: kindString, validate: vOnFailure,
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antivirus.ClamAV.FailurePolicy() }},
	},
	store.SettingsAreaDNSBL: {
		{key: "enabled", fileKey: "antispam.dnsbl.enabled", kind: kindBool, validate: vBool,
			cfgString: cfgBool(func(c *config.Config) bool { return c.Antispam.DNSBLEnabled() })},
		{key: "timeout", fileKey: "antispam.dnsbl.timeout", kind: kindString, validate: vDuration(minTimeout, 30*time.Second),
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antispam.DNSBLTimeout().String() }},
		{key: "cache_ttl", fileKey: "antispam.dnsbl.cache_ttl", kind: kindString, validate: vDuration(time.Second, 24*time.Hour),
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.Antispam.DNSBLCacheTTL().String() }},
		{key: store.SettingsZonesKey, fileKey: "antispam.dnsbl.zone", kind: kindZones, validate: vZones,
			cfgString: func(c *config.Config, _ config.FileKeys) string {
				zs := c.Antispam.DNSBLZones()
				lines := make([]string, 0, len(zs))
				for _, z := range zs {
					lines = append(lines, z.Name+" "+fmtFloat(z.Weight))
				}
				return strings.Join(lines, "\n")
			}},
	},
	store.SettingsAreaGreylisting: {
		{key: "enabled", fileKey: "smtp.greylisting.enabled", kind: kindBool, validate: vBool,
			cfgString: cfgBool(func(c *config.Config) bool { return c.SMTP.GreylistSettings().Enabled })},
		{key: "delay", fileKey: "smtp.greylisting.delay", kind: kindString, validate: vDuration(time.Nanosecond, 24*time.Hour),
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.SMTP.GreylistSettings().Delay }},
		{key: "retry_window", fileKey: "smtp.greylisting.retry_window", kind: kindString, validate: vDuration(time.Nanosecond, 365*24*time.Hour),
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.SMTP.GreylistSettings().RetryWindow }},
		{key: "pass_lifetime", fileKey: "smtp.greylisting.pass_lifetime", kind: kindString, validate: vDuration(time.Nanosecond, 10*365*24*time.Hour),
			cfgString: func(c *config.Config, _ config.FileKeys) string { return c.SMTP.GreylistSettings().PassLifetime }},
	},
}

func specFor(area, key string) (spec, bool) {
	for _, s := range specs[area] {
		if s.key == key {
			return s, true
		}
	}
	return spec{}, false
}

// crossCheck validates the relations between the keys of one area on the
// merged values. It returns the offending key and code, or "".
func crossCheck(area string, vals map[string]string) (key, code string) {
	switch area {
	case store.SettingsAreaAntispamBuiltin:
		tag, e1 := strconv.ParseFloat(vals["threshold"], 64)
		high, e2 := strconv.ParseFloat(vals["high_threshold"], 64)
		if e1 != nil || e2 != nil {
			return "threshold", CodeInvalidNumber
		}
		if high < tag {
			return "high_threshold", CodeBelowTag
		}
	case store.SettingsAreaGreylisting:
		d, e1 := time.ParseDuration(vals["delay"])
		w, e2 := time.ParseDuration(vals["retry_window"])
		l, e3 := time.ParseDuration(vals["pass_lifetime"])
		if e1 != nil || e2 != nil || e3 != nil {
			return "delay", CodeInvalidDuration
		}
		if k := config.GreylistTimingProblem(d, w, l); k != "" {
			return k, CodeOutOfRange
		}
	}
	return "", ""
}

// crossKeys lists the keys a cross check relates; a failing stored set of
// them is discarded together.
func crossKeys(area string) []string {
	switch area {
	case store.SettingsAreaAntispamBuiltin:
		return []string{"threshold", "high_threshold"}
	case store.SettingsAreaGreylisting:
		return []string{"delay", "retry_window", "pass_lifetime"}
	}
	return nil
}

// FieldError is a validation failure that names the field. Code is one of the
// Code constants; it never contains the submitted value.
type FieldError struct {
	Area  string
	Field string
	Code  string
}

func (e *FieldError) Error() string {
	return fmt.Sprintf("settings %s.%s: %s", e.Area, e.Field, e.Code)
}
