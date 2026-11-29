package store

import (
	"errors"
	"reflect"
	"testing"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func newSettingsEnv(t *testing.T) (*PebbleStore, *SettingsStore) {
	t.Helper()
	ps, err := NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { ps.Close() })
	return ps, NewSettingsStore(ps, &directApplier{store: ps})
}

func TestSettingsRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		area string
		in   map[string]string
	}{
		{"builtin", SettingsAreaAntispamBuiltin, map[string]string{"enabled": "false", "threshold": "0.4", "high_threshold": "0.8"}},
		{"rspamd", SettingsAreaRspamd, map[string]string{"enabled": "true", "url": "http://rspamd:11333", "timeout": "10s", "password": "s3cret"}},
		{"spamassassin", SettingsAreaSpamAssassin, map[string]string{"enabled": "true", "host": "spamd.internal", "port": "783", "timeout": "20s", "threshold": "5"}},
		{"clamav", SettingsAreaClamAV, map[string]string{"enabled": "true", "socket": "/run/clamd.sock", "on_failure": "accept"}},
		{"dnsbl", SettingsAreaDNSBL, map[string]string{"enabled": "true", "timeout": "3s", "cache_ttl": "5m", "zones": "zen.example 0.25\nbl.example 0.5"}},
		{"greylisting", SettingsAreaGreylisting, map[string]string{"enabled": "true", "delay": "2m", "retry_window": "3h", "pass_lifetime": "720h"}},
		{"dnsbl empty zone list", SettingsAreaDNSBL, map[string]string{"zones": ""}},
		// No zones key saved: the record must not read back as a stored
		// empty list, which would switch every zone off over the file's.
		{"dnsbl without zones", SettingsAreaDNSBL, map[string]string{"enabled": "true", "timeout": "3s"}},
		{"dnsbl cache_ttl only", SettingsAreaDNSBL, map[string]string{"cache_ttl": "10m"}},
		{"clamav partial", SettingsAreaClamAV, map[string]string{"socket": "/run/other.sock"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			area := tc.area
			ps, s := newSettingsEnv(t)
			if rec, err := s.Get(area); err != nil || rec != nil {
				t.Fatalf("Get before Put = %v, %v; want nil, nil", rec, err)
			}
			if err := s.Put(area, tc.in, "admin-1"); err != nil {
				t.Fatalf("Put: %v", err)
			}
			if _, err := ps.Get([]byte("/system/settings/" + area)); err != nil {
				t.Fatalf("key /system/settings/%s not written: %v", area, err)
			}
			rec, err := s.Get(area)
			if err != nil || rec == nil {
				t.Fatalf("Get: %v, %v", rec, err)
			}
			if !reflect.DeepEqual(rec.Values, tc.in) {
				t.Errorf("round trip = %v, want %v", rec.Values, tc.in)
			}
			if rec.UpdatedBy != "admin-1" || rec.UpdatedAt == 0 {
				t.Errorf("audit fields = %q, %d", rec.UpdatedBy, rec.UpdatedAt)
			}
		})
	}
}

func TestSettingsPutRefusals(t *testing.T) {
	tests := []struct {
		name string
		area string
		in   map[string]string
	}{
		{"unknown area", "require_2fa", map[string]string{"enabled": "true"}},
		{"unknown key", SettingsAreaClamAV, map[string]string{"nope": "x"}},
		{"bad bool", SettingsAreaClamAV, map[string]string{"enabled": "yes"}},
		{"bad number", SettingsAreaAntispamBuiltin, map[string]string{"threshold": "high"}},
		{"bad zone line", SettingsAreaDNSBL, map[string]string{"zones": "only-a-name"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ps, s := newSettingsEnv(t)
			if err := s.Put(tc.area, tc.in, "a"); err == nil {
				t.Fatal("Put succeeded")
			}
			if _, err := ps.Get([]byte("/system/settings/" + tc.area)); !errors.Is(err, ErrNotFound) {
				t.Errorf("a refused Put wrote a key (err %v)", err)
			}
		})
	}
}

// The unrelated require_2fa flag shares the prefix. The store reads point
// keys only, so it never sees or disturbs it.
func TestSettingsStoreIgnoresRequire2FA(t *testing.T) {
	ps, s := newSettingsEnv(t)
	if err := ps.Set([]byte("/system/settings/require_2fa"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("require_2fa"); !errors.Is(err, ErrSettingsArea) {
		t.Errorf("Get(require_2fa) = %v, want ErrSettingsArea", err)
	}
	if err := s.Put(SettingsAreaClamAV, map[string]string{"enabled": "true"}, "a"); err != nil {
		t.Fatal(err)
	}
	if v, err := ps.Get([]byte("/system/settings/require_2fa")); err != nil || string(v) != "1" {
		t.Errorf("require_2fa = %q, %v", v, err)
	}
}

func TestSettingsGetCorruptRecord(t *testing.T) {
	ps, s := newSettingsEnv(t)
	if err := ps.Set([]byte("/system/settings/clamav"), []byte{0xff, 0xff, 0xff}); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Get(SettingsAreaClamAV)
	if err == nil || rec != nil {
		t.Fatalf("Get of a corrupt record = %v, %v; want an error", rec, err)
	}
}

// settingsFailApplier refuses every command with err, as a follower with no
// leader or a timed-out Raft write does.
type settingsFailApplier struct{ err error }

func (a settingsFailApplier) ApplyCommand(*bongov1.RaftCommand, time.Duration) error { return a.err }

// A failed Raft write is returned, so the caller never reports or audits a
// save that did not replicate.
func TestSettingsPutReturnsRaftError(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { ps.Close() })
	sentinel := errors.New("no leader")
	s := NewSettingsStore(ps, settingsFailApplier{err: sentinel})
	err = s.Put(SettingsAreaGreylisting, map[string]string{"enabled": "true"}, "admin")
	if !errors.Is(err, sentinel) {
		t.Fatalf("Put = %v, want the applier error", err)
	}
	if rec, err := s.Get(SettingsAreaGreylisting); rec != nil || err != nil {
		t.Errorf("Get after a failed Put = %v, %v; want nil, nil", rec, err)
	}
}
