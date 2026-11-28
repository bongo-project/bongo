package store

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Settings areas. Each is one key, /system/settings/{area}, holding one
// protobuf. /system/settings/require_2fa is a different record and is never
// read or written here: only the keys below are ever touched, by point read.
const (
	SettingsAreaAntispamBuiltin = "antispam_builtin"
	SettingsAreaRspamd          = "rspamd"
	SettingsAreaSpamAssassin    = "spamassassin"
	SettingsAreaClamAV          = "clamav"
	SettingsAreaDNSBL           = "dnsbl"
	SettingsAreaGreylisting     = "greylisting"
)

// SettingsPrefix is the key prefix shared by every settings record, and by
// the unrelated require_2fa flag. The FSM hook that announces a settings
// change matches on it.
const SettingsPrefix = "/system/settings/"

// SettingsAreas lists the areas in display order.
var SettingsAreas = []string{
	SettingsAreaAntispamBuiltin,
	SettingsAreaRspamd,
	SettingsAreaSpamAssassin,
	SettingsAreaClamAV,
	SettingsAreaDNSBL,
	SettingsAreaGreylisting,
}

// ErrSettingsArea is returned for an area name that is not one of the above.
var ErrSettingsArea = errors.New("unknown settings area")

// SettingsZonesKey is the Values key under which a DNSBL record carries its
// zone list: one "name weight" pair per line. Its presence (even empty)
// means the zone list was set explicitly.
const SettingsZonesKey = "zones"

// SettingsKey returns the Pebble key of an area.
func SettingsKey(area string) ([]byte, error) {
	for _, a := range SettingsAreas {
		if a == area {
			return []byte(SettingsPrefix + area), nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrSettingsArea, area)
}

// SettingsRecord is the decoded form of one area. Values holds only the keys
// that were set explicitly, as strings (bool "true"/"false", numbers in their
// shortest form, durations as typed, zones as lines). Keys are the setting
// names used by the settings package.
type SettingsRecord struct {
	Values    map[string]string
	UpdatedAt int64
	UpdatedBy string
}

// SettingsStore reads and writes the web-editable settings. A write is one
// plain PUT through Raft (last writer wins); reads are point reads.
type SettingsStore struct {
	pebble  *PebbleStore
	applier RaftApplier
	// writeMu serialises Put with the caller's read-modify-write on this node
	// (see Lock). Another node's concurrent save is not excluded.
	writeMu sync.Mutex
}

// NewSettingsStore creates a SettingsStore.
func NewSettingsStore(pebble *PebbleStore, applier RaftApplier) *SettingsStore {
	return &SettingsStore{pebble: pebble, applier: applier}
}

// Lock and Unlock bracket a read-modify-write of one area on this node.
func (s *SettingsStore) Lock()   { s.writeMu.Lock() }
func (s *SettingsStore) Unlock() { s.writeMu.Unlock() }

// Get returns the stored record of area, or (nil, nil) when none is stored. A
// record that does not decode is an error and carries no value text.
func (s *SettingsStore) Get(area string) (*SettingsRecord, error) {
	key, err := SettingsKey(area)
	if err != nil {
		return nil, err
	}
	data, err := s.pebble.Get(key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("settings get %q: %w", area, err)
	}
	rec, err := decodeSettings(area, data)
	if err != nil {
		return nil, fmt.Errorf("settings get %q: %w", area, err)
	}
	return rec, nil
}

// Put stores the record of area as one plain PUT, stamping updated_at and
// updated_by. Values must hold only keys of the area, in the string forms
// above; anything else is refused before the write.
func (s *SettingsStore) Put(area string, values map[string]string, adminID string) error {
	key, err := SettingsKey(area)
	if err != nil {
		return err
	}
	data, err := encodeSettings(area, values, time.Now().Unix(), adminID)
	if err != nil {
		return fmt.Errorf("settings put %q: %w", area, err)
	}
	cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: key, Value: data}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("settings put %q: raft: %w", area, err)
	}
	return nil
}

// optStr, optBool, optFloat and optInt turn a stored string into the proto3
// optional pointer, or fail naming the key (never the value).
func optBool(key, v string) (*bool, error) {
	b, err := strconv.ParseBool(v)
	if err != nil || (v != "true" && v != "false") {
		return nil, fmt.Errorf("%s: not a boolean", key)
	}
	return &b, nil
}

func optFloat(key, v string) (*float64, error) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return nil, fmt.Errorf("%s: not a number", key)
	}
	return &f, nil
}

func optInt(key, v string) (*int32, error) {
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("%s: not an integer", key)
	}
	i := int32(n)
	return &i, nil
}

func fmtFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// ParseSettingsZones parses the zone lines "name weight" (weight optional on
// input only through the caller; here it is required) into pairs.
func ParseSettingsZones(v string) ([]*bongov1.DNSBLZoneSetting, error) {
	var out []*bongov1.DNSBLZoneSetting
	for _, line := range strings.Split(v, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, errors.New("zones: expected \"name weight\" per line")
		}
		w, err := strconv.ParseFloat(f[1], 64)
		if err != nil {
			return nil, errors.New("zones: weight is not a number")
		}
		out = append(out, &bongov1.DNSBLZoneSetting{Name: f[0], Weight: w})
	}
	return out, nil
}

func formatSettingsZones(zs []*bongov1.DNSBLZoneSetting) string {
	var b strings.Builder
	for i, z := range zs {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(z.GetName() + " " + fmtFloat(z.GetWeight()))
	}
	return b.String()
}

// checkKeys refuses a key outside allowed.
func checkKeys(values map[string]string, allowed ...string) error {
	for k := range values {
		ok := false
		for _, a := range allowed {
			if a == k {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("unknown key %q", k)
		}
	}
	return nil
}

func encodeSettings(area string, v map[string]string, at int64, by string) ([]byte, error) {
	var m proto.Message
	var err error
	switch area {
	case SettingsAreaAntispamBuiltin:
		if err = checkKeys(v, "enabled", "threshold", "high_threshold"); err != nil {
			return nil, err
		}
		x := &bongov1.AntispamBuiltinSettings{UpdatedAt: at, UpdatedBy: by}
		if s, ok := v["enabled"]; ok {
			if x.Enabled, err = optBool("enabled", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["threshold"]; ok {
			if x.Threshold, err = optFloat("threshold", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["high_threshold"]; ok {
			if x.HighThreshold, err = optFloat("high_threshold", s); err != nil {
				return nil, err
			}
		}
		m = x
	case SettingsAreaRspamd:
		if err = checkKeys(v, "enabled", "url", "timeout", "password"); err != nil {
			return nil, err
		}
		x := &bongov1.RspamdSettings{UpdatedAt: at, UpdatedBy: by}
		if s, ok := v["enabled"]; ok {
			if x.Enabled, err = optBool("enabled", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["url"]; ok {
			x.Url = &s
		}
		if s, ok := v["timeout"]; ok {
			x.Timeout = &s
		}
		if s, ok := v["password"]; ok {
			x.Password = &s
		}
		m = x
	case SettingsAreaSpamAssassin:
		if err = checkKeys(v, "enabled", "host", "port", "timeout", "threshold"); err != nil {
			return nil, err
		}
		x := &bongov1.SpamAssassinSettings{UpdatedAt: at, UpdatedBy: by}
		if s, ok := v["enabled"]; ok {
			if x.Enabled, err = optBool("enabled", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["host"]; ok {
			x.Host = &s
		}
		if s, ok := v["port"]; ok {
			if x.Port, err = optInt("port", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["timeout"]; ok {
			x.Timeout = &s
		}
		if s, ok := v["threshold"]; ok {
			if x.Threshold, err = optFloat("threshold", s); err != nil {
				return nil, err
			}
		}
		m = x
	case SettingsAreaClamAV:
		if err = checkKeys(v, "enabled", "socket", "on_failure"); err != nil {
			return nil, err
		}
		x := &bongov1.ClamAVSettings{UpdatedAt: at, UpdatedBy: by}
		if s, ok := v["enabled"]; ok {
			if x.Enabled, err = optBool("enabled", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["socket"]; ok {
			x.Socket = &s
		}
		if s, ok := v["on_failure"]; ok {
			x.OnFailure = &s
		}
		m = x
	case SettingsAreaDNSBL:
		if err = checkKeys(v, "enabled", "timeout", "cache_ttl", SettingsZonesKey); err != nil {
			return nil, err
		}
		x := &bongov1.DNSBLSettings{UpdatedAt: at, UpdatedBy: by}
		if s, ok := v["enabled"]; ok {
			if x.Enabled, err = optBool("enabled", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["timeout"]; ok {
			x.Timeout = &s
		}
		if s, ok := v["cache_ttl"]; ok {
			x.CacheTtl = &s
		}
		if s, ok := v[SettingsZonesKey]; ok {
			x.HasZones = true
			if x.Zones, err = ParseSettingsZones(s); err != nil {
				return nil, err
			}
		}
		m = x
	case SettingsAreaGreylisting:
		if err = checkKeys(v, "enabled", "delay", "retry_window", "pass_lifetime"); err != nil {
			return nil, err
		}
		x := &bongov1.GreylistingSettings{UpdatedAt: at, UpdatedBy: by}
		if s, ok := v["enabled"]; ok {
			if x.Enabled, err = optBool("enabled", s); err != nil {
				return nil, err
			}
		}
		if s, ok := v["delay"]; ok {
			x.Delay = &s
		}
		if s, ok := v["retry_window"]; ok {
			x.RetryWindow = &s
		}
		if s, ok := v["pass_lifetime"]; ok {
			x.PassLifetime = &s
		}
		m = x
	default:
		return nil, fmt.Errorf("%w: %q", ErrSettingsArea, area)
	}
	return proto.Marshal(m)
}

func decodeSettings(area string, data []byte) (*SettingsRecord, error) {
	v := map[string]string{}
	rec := &SettingsRecord{Values: v}
	putStr := func(k string, p *string) {
		if p != nil {
			v[k] = *p
		}
	}
	putBool := func(k string, p *bool) {
		if p != nil {
			v[k] = strconv.FormatBool(*p)
		}
	}
	putFloat := func(k string, p *float64) {
		if p != nil {
			v[k] = fmtFloat(*p)
		}
	}
	switch area {
	case SettingsAreaAntispamBuiltin:
		var x bongov1.AntispamBuiltinSettings
		if err := proto.Unmarshal(data, &x); err != nil {
			return nil, errors.New("record does not decode")
		}
		putBool("enabled", x.Enabled)
		putFloat("threshold", x.Threshold)
		putFloat("high_threshold", x.HighThreshold)
		rec.UpdatedAt, rec.UpdatedBy = x.UpdatedAt, x.UpdatedBy
	case SettingsAreaRspamd:
		var x bongov1.RspamdSettings
		if err := proto.Unmarshal(data, &x); err != nil {
			return nil, errors.New("record does not decode")
		}
		putBool("enabled", x.Enabled)
		putStr("url", x.Url)
		putStr("timeout", x.Timeout)
		putStr("password", x.Password)
		rec.UpdatedAt, rec.UpdatedBy = x.UpdatedAt, x.UpdatedBy
	case SettingsAreaSpamAssassin:
		var x bongov1.SpamAssassinSettings
		if err := proto.Unmarshal(data, &x); err != nil {
			return nil, errors.New("record does not decode")
		}
		putBool("enabled", x.Enabled)
		putStr("host", x.Host)
		if x.Port != nil {
			v["port"] = strconv.Itoa(int(*x.Port))
		}
		putStr("timeout", x.Timeout)
		putFloat("threshold", x.Threshold)
		rec.UpdatedAt, rec.UpdatedBy = x.UpdatedAt, x.UpdatedBy
	case SettingsAreaClamAV:
		var x bongov1.ClamAVSettings
		if err := proto.Unmarshal(data, &x); err != nil {
			return nil, errors.New("record does not decode")
		}
		putBool("enabled", x.Enabled)
		putStr("socket", x.Socket)
		putStr("on_failure", x.OnFailure)
		rec.UpdatedAt, rec.UpdatedBy = x.UpdatedAt, x.UpdatedBy
	case SettingsAreaDNSBL:
		var x bongov1.DNSBLSettings
		if err := proto.Unmarshal(data, &x); err != nil {
			return nil, errors.New("record does not decode")
		}
		putBool("enabled", x.Enabled)
		putStr("timeout", x.Timeout)
		putStr("cache_ttl", x.CacheTtl)
		if x.HasZones {
			v[SettingsZonesKey] = formatSettingsZones(x.Zones)
		}
		rec.UpdatedAt, rec.UpdatedBy = x.UpdatedAt, x.UpdatedBy
	case SettingsAreaGreylisting:
		var x bongov1.GreylistingSettings
		if err := proto.Unmarshal(data, &x); err != nil {
			return nil, errors.New("record does not decode")
		}
		putBool("enabled", x.Enabled)
		putStr("delay", x.Delay)
		putStr("retry_window", x.RetryWindow)
		putStr("pass_lifetime", x.PassLifetime)
		rec.UpdatedAt, rec.UpdatedBy = x.UpdatedAt, x.UpdatedBy
	default:
		return nil, fmt.Errorf("%w: %q", ErrSettingsArea, area)
	}
	return rec, nil
}
