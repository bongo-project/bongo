package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
)

// Getter reads the stored record of an area, (nil, nil) when none exists.
type Getter func(area string) (*store.SettingsRecord, error)

// Resolved holds the effective value of every key of every area, with where
// each came from. It carries the rspamd password for the code that builds the
// scanner, so it must never be logged or rendered: String hides everything.
type Resolved struct {
	vals      map[string]map[string]string
	fromStore map[string]map[string]bool
	fromFile  map[string]map[string]bool
}

// String hides the content, so a stray %v or slog attribute cannot leak the
// credential.
func (r *Resolved) String() string { return "settings.Resolved{...}" }

// Value returns the effective value of area.key ("" when unknown).
func (r *Resolved) Value(area, key string) string { return r.vals[area][key] }

// FromStore reports whether the effective value of area.key is the stored one.
func (r *Resolved) FromStore(area, key string) bool { return r.fromStore[area][key] }

// FromFile reports whether the configuration file set area.key.
func (r *Resolved) FromFile(area, key string) bool { return r.fromFile[area][key] }

// Bool returns the effective boolean of area.key.
func (r *Resolved) Bool(area, key string) bool { return r.vals[area][key] == "true" }

// Resolve computes the effective settings from the base configuration, the
// keys its file set and the stored records. A record that cannot be read or
// decoded, an unknown key and a value that fails validation are logged (area
// and key only, never a value) and skipped for that field. It never fails and
// never turns a feature off as a fallback.
func Resolve(cfg *config.Config, fk config.FileKeys, get Getter, logger *slog.Logger) *Resolved {
	if logger == nil {
		logger = slog.Default()
	}
	r := &Resolved{
		vals:      make(map[string]map[string]string),
		fromStore: make(map[string]map[string]bool),
		fromFile:  make(map[string]map[string]bool),
	}
	for _, area := range store.SettingsAreas {
		var rec *store.SettingsRecord
		if get != nil {
			var err error
			rec, err = get(area)
			if err != nil {
				logger.Warn("settings: invalid stored value", "area", area, "reason", "record unreadable")
				rec = nil
			}
		}
		var stored map[string]string
		if rec != nil {
			stored = rec.Values
		}
		r.vals[area], r.fromStore[area], r.fromFile[area] = mergeArea(area, cfg, fk, stored, logger, false)
	}
	return r
}

// mergeArea merges one area. stored may be nil. With strict set, a stored set
// that fails the cross check is kept as is, so Save can report the failure;
// otherwise the related stored keys are discarded together.
func mergeArea(area string, cfg *config.Config, fk config.FileKeys, stored map[string]string, logger *slog.Logger, strict bool) (vals map[string]string, fromStore, fromFile map[string]bool) {
	vals = make(map[string]string, len(specs[area]))
	fromStore = make(map[string]bool)
	fromFile = make(map[string]bool)
	for _, sp := range specs[area] {
		vals[sp.key] = sp.cfgString(cfg, fk)
		fromFile[sp.key] = fk.Has(sp.fileKey)
	}
	for key, v := range stored {
		sp, ok := specFor(area, key)
		if !ok {
			logger.Warn("settings: invalid stored value", "area", area, "key", key, "reason", "unknown key")
			continue
		}
		if fromFile[key] {
			continue // the file is authoritative
		}
		norm, code := sp.validate(v)
		if code != "" {
			logger.Warn("settings: invalid stored value", "area", area, "key", key, "reason", code)
			continue
		}
		vals[key] = norm
		fromStore[key] = true
	}
	if key, code := crossCheck(area, vals); code != "" && !strict {
		logger.Warn("settings: invalid stored value", "area", area, "key", key, "reason", code)
		// Discard the related stored keys together and use the file or
		// default values for them.
		for _, k := range crossKeys(area) {
			if fromStore[k] {
				sp, _ := specFor(area, k)
				vals[k] = sp.cfgString(cfg, fk)
				delete(fromStore, k)
			}
		}
	}
	return vals, fromStore, fromFile
}

// Field is one setting as shown on an admin page.
type Field struct {
	Key string
	// Kind says how to render the input: "bool", "number", "text" or
	// "zones" (one "name weight" pair per line).
	Kind string
	// Value is the effective value as text. It is empty for a secret.
	Value string
	// FromFile is true when the configuration file set the key: it is
	// read-only and the page says "set in the configuration file".
	FromFile bool
	// FromStore is true when Value is the stored value (not the default).
	FromStore bool
	// Secret marks a write-only credential. Value stays empty.
	Secret bool
	// SecretSet reports whether a credential is in effect.
	SecretSet bool
}

// fields renders area for display.
func (r *Resolved) fields(area string) []Field {
	out := make([]Field, 0, len(specs[area]))
	for _, sp := range specs[area] {
		f := Field{
			Key:       sp.key,
			Kind:      sp.kind.String(),
			FromFile:  r.fromFile[area][sp.key],
			FromStore: r.fromStore[area][sp.key],
			Secret:    sp.secret,
		}
		if sp.secret {
			f.SecretSet = r.vals[area][sp.key] != ""
		} else {
			f.Value = r.vals[area][sp.key]
		}
		out = append(out, f)
	}
	return out
}

// Apply writes the effective values that did not come from the configuration
// file into a copy of base and returns it, so the existing builders can run
// on the result. Keys the file set are left exactly as base has them.
func (r *Resolved) Apply(base *config.Config) *config.Config {
	cfg := config.Clone(base)
	set := func(area, key string) (string, bool) {
		if r.fromFile[area][key] {
			return "", false
		}
		return r.vals[area][key], true
	}
	b := &cfg.Antispam.Builtin
	if v, ok := set(store.SettingsAreaAntispamBuiltin, "enabled"); ok {
		b.Enabled = v == "true"
	}
	if v, ok := set(store.SettingsAreaAntispamBuiltin, "threshold"); ok {
		b.Threshold, _ = strconv.ParseFloat(v, 64)
	}
	if v, ok := set(store.SettingsAreaAntispamBuiltin, "high_threshold"); ok {
		b.HighThreshold, _ = strconv.ParseFloat(v, 64)
	}

	rs := &cfg.Antispam.Rspamd
	if v, ok := set(store.SettingsAreaRspamd, "enabled"); ok {
		rs.Enabled = v == "true"
	}
	if v, ok := set(store.SettingsAreaRspamd, "url"); ok {
		rs.URL = v
	}
	if v, ok := set(store.SettingsAreaRspamd, "timeout"); ok {
		rs.Timeout = v
	}
	if v, ok := set(store.SettingsAreaRspamd, "password"); ok {
		rs.Password = v
	}

	if cfg.Antispam.SpamAssassin == nil {
		cfg.Antispam.SpamAssassin = &config.SpamAssassinConfig{}
	}
	sa := cfg.Antispam.SpamAssassin
	if v, ok := set(store.SettingsAreaSpamAssassin, "enabled"); ok {
		sa.Enabled = v == "true"
	}
	if v, ok := set(store.SettingsAreaSpamAssassin, "host"); ok {
		sa.Host = v
	}
	if v, ok := set(store.SettingsAreaSpamAssassin, "port"); ok {
		sa.Port, _ = strconv.Atoi(v)
	}
	if v, ok := set(store.SettingsAreaSpamAssassin, "timeout"); ok {
		sa.Timeout = v
	}
	if v, ok := set(store.SettingsAreaSpamAssassin, "threshold"); ok {
		sa.Threshold, _ = strconv.ParseFloat(v, 64)
	}

	cl := &cfg.Antivirus.ClamAV
	if v, ok := set(store.SettingsAreaClamAV, "enabled"); ok {
		cl.Enabled = v == "true"
	}
	if v, ok := set(store.SettingsAreaClamAV, "socket"); ok {
		cl.Socket = v
	}
	if v, ok := set(store.SettingsAreaClamAV, "on_failure"); ok {
		cl.OnFailure = v
	}

	if cfg.Antispam.DNSBL == nil {
		cfg.Antispam.DNSBL = &config.DNSBLConfig{}
	}
	dn := cfg.Antispam.DNSBL
	if v, ok := set(store.SettingsAreaDNSBL, "enabled"); ok {
		dn.Enabled = v == "true"
	}
	if v, ok := set(store.SettingsAreaDNSBL, "timeout"); ok {
		dn.Timeout = v
	}
	if v, ok := set(store.SettingsAreaDNSBL, "cache_ttl"); ok {
		dn.CacheTTL = v
	}
	if r.fromStore[store.SettingsAreaDNSBL][store.SettingsZonesKey] {
		dn.Zones = nil
		zs, _ := store.ParseSettingsZones(r.vals[store.SettingsAreaDNSBL][store.SettingsZonesKey])
		for _, z := range zs {
			dn.Zones = append(dn.Zones, config.DNSBLZone{Name: z.Name, Weight: z.Weight})
		}
	}

	g := cfg.SMTP.GreylistSettings()
	if v, ok := set(store.SettingsAreaGreylisting, "enabled"); ok {
		g.Enabled = v == "true"
	}
	if v, ok := set(store.SettingsAreaGreylisting, "delay"); ok {
		g.Delay = v
	}
	if v, ok := set(store.SettingsAreaGreylisting, "retry_window"); ok {
		g.RetryWindow = v
	}
	if v, ok := set(store.SettingsAreaGreylisting, "pass_lifetime"); ok {
		g.PassLifetime = v
	}
	cfg.SMTP.Greylisting = &g
	return cfg
}

// GreylistTimings returns the effective greylisting switch and timings.
func (r *Resolved) GreylistTimings() (enabled bool, delay, window, life time.Duration) {
	a := store.SettingsAreaGreylisting
	delay, _ = time.ParseDuration(r.vals[a]["delay"])
	window, _ = time.ParseDuration(r.vals[a]["retry_window"])
	life, _ = time.ParseDuration(r.vals[a]["pass_lifetime"])
	return r.Bool(a, "enabled"), delay, window, life
}

// Fingerprint returns a hash of the effective values named by items, each an
// area ("rspamd") or one key ("antispam_builtin.enabled"). It lets a caller
// tell whether anything it is built from changed, without keeping a value:
// the hash covers credentials but reveals none.
func (r *Resolved) Fingerprint(items ...string) string {
	h := sha256.New()
	for _, it := range items {
		area, key, one := strings.Cut(it, ".")
		var keys []string
		if one {
			keys = []string{key}
		} else {
			for k := range r.vals[area] {
				keys = append(keys, k)
			}
			slices.Sort(keys)
		}
		for _, k := range keys {
			fmt.Fprintf(h, "%s\x00%s\x00%s\x00", area, k, r.vals[area][k])
			if r.fromStore[area][k] {
				h.Write([]byte{1})
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
