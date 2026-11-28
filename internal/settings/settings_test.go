package settings

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
)

// memBackend is an in-memory Backend that keeps the strings the store would.
type memBackend struct {
	mu      sync.Mutex
	recs    map[string]*store.SettingsRecord
	puts    int
	putErr  error
	getErrs map[string]error
}

func newMem() *memBackend {
	return &memBackend{recs: map[string]*store.SettingsRecord{}, getErrs: map[string]error{}}
}

func (m *memBackend) Get(area string) (*store.SettingsRecord, error) {
	if err := m.getErrs[area]; err != nil {
		return nil, err
	}
	r := m.recs[area]
	if r == nil {
		return nil, nil
	}
	cp := &store.SettingsRecord{Values: map[string]string{}, UpdatedAt: r.UpdatedAt, UpdatedBy: r.UpdatedBy}
	for k, v := range r.Values {
		cp.Values[k] = v
	}
	return cp, nil
}

func (m *memBackend) Put(area string, v map[string]string, admin string) error {
	if m.putErr != nil {
		return m.putErr
	}
	m.puts++
	cp := map[string]string{}
	for k, val := range v {
		cp[k] = val
	}
	m.recs[area] = &store.SettingsRecord{Values: cp, UpdatedBy: admin, UpdatedAt: 1}
	return nil
}
func (m *memBackend) Lock()   { m.mu.Lock() }
func (m *memBackend) Unlock() { m.mu.Unlock() }

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func newService(t *testing.T, cfg *config.Config, fk config.FileKeys) (*Service, *memBackend, *logBuf) {
	t.Helper()
	mem := newMem()
	logs := &logBuf{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if fk == nil {
		fk = config.FileKeys{}
	}
	return NewService(mem, func() (*config.Config, config.FileKeys) { return cfg, fk }, logger), mem, logs
}

func field(t *testing.T, fs []Field, key string) Field {
	t.Helper()
	for _, f := range fs {
		if f.Key == key {
			return f
		}
	}
	t.Fatalf("no field %q in %v", key, fs)
	return Field{}
}

func TestEffectiveDefaults(t *testing.T) {
	svc, _, _ := newService(t, config.Defaults(), nil)
	tests := []struct {
		area, key, want string
	}{
		{store.SettingsAreaAntispamBuiltin, "enabled", "true"},
		{store.SettingsAreaAntispamBuiltin, "threshold", "0.5"},
		{store.SettingsAreaAntispamBuiltin, "high_threshold", "0.9"},
		{store.SettingsAreaRspamd, "enabled", "false"},
		{store.SettingsAreaRspamd, "url", "http://localhost:11333"},
		{store.SettingsAreaRspamd, "timeout", "30s"},
		{store.SettingsAreaSpamAssassin, "host", "localhost"},
		{store.SettingsAreaSpamAssassin, "port", "783"},
		{store.SettingsAreaClamAV, "enabled", "false"},
		{store.SettingsAreaClamAV, "socket", "/var/run/clamav/clamd.ctl"},
		{store.SettingsAreaClamAV, "on_failure", "quarantine"},
		{store.SettingsAreaDNSBL, "enabled", "false"},
		{store.SettingsAreaGreylisting, "enabled", "false"},
		{store.SettingsAreaGreylisting, "delay", "5m"},
	}
	for _, tc := range tests {
		t.Run(tc.area+"."+tc.key, func(t *testing.T) {
			fs, err := svc.Effective(tc.area)
			if err != nil {
				t.Fatal(err)
			}
			f := field(t, fs, tc.key)
			if f.Value != tc.want || f.FromFile || f.FromStore {
				t.Errorf("got %+v, want value %q from default", f, tc.want)
			}
		})
	}
	if _, err := svc.Effective("require_2fa"); !errors.Is(err, store.ErrSettingsArea) {
		t.Errorf("Effective(require_2fa) = %v", err)
	}
}

// The scorer has always run, so a missing key and an empty builtin block are
// "on"; only the file saying false (or the store) turns it off.
func TestBuiltinEnabledDefaultsToTrue(t *testing.T) {
	zero := config.Defaults()
	zero.Antispam.Builtin = config.AntispamBuiltin{} // the struct's zero value is false

	off := config.Defaults()
	off.Antispam.Builtin.Enabled = false

	tests := []struct {
		name string
		cfg  *config.Config
		fk   config.FileKeys
		want string
	}{
		{"key absent, struct zero", zero, config.FileKeys{}, "true"},
		{"empty builtin block", zero, config.FileKeys{}, "true"},
		{"file sets false", off, config.FileKeys{"antispam.builtin.enabled": true}, "false"},
		{"file sets true", config.Defaults(), config.FileKeys{"antispam.builtin.enabled": true}, "true"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _ := newService(t, tc.cfg, tc.fk)
			fs, _ := svc.Effective(store.SettingsAreaAntispamBuiltin)
			if got := field(t, fs, "enabled").Value; got != tc.want {
				t.Errorf("enabled = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSaveValidation(t *testing.T) {
	tests := []struct {
		name   string
		area   string
		values map[string]string
		field  string
		code   string
	}{
		{"threshold zero", store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "0"}, "threshold", CodeOutOfRange},
		{"threshold above one", store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "1.5"}, "threshold", CodeOutOfRange},
		{"threshold NaN", store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "NaN"}, "threshold", CodeInvalidNumber},
		{"threshold text", store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "high"}, "threshold", CodeInvalidNumber},
		{"high below tag", store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "0.8", "high_threshold": "0.6"}, "high_threshold", CodeBelowTag},
		{"high below default tag", store.SettingsAreaAntispamBuiltin, map[string]string{"high_threshold": "0.3"}, "high_threshold", CodeBelowTag},
		{"enabled not bool", store.SettingsAreaAntispamBuiltin, map[string]string{"enabled": "maybe"}, "enabled", CodeInvalidBool},
		{"empty required value", store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "  "}, "threshold", CodeRequired},
		{"unknown field", store.SettingsAreaAntispamBuiltin, map[string]string{"colour": "red"}, "colour", CodeUnknownField},
		{"rspamd url scheme", store.SettingsAreaRspamd, map[string]string{"url": "ftp://rspamd"}, "url", CodeInvalidURL},
		{"rspamd url user info", store.SettingsAreaRspamd, map[string]string{"url": "http://u:p@rspamd:11333"}, "url", CodeInvalidURL},
		{"rspamd url no host", store.SettingsAreaRspamd, map[string]string{"url": "http://"}, "url", CodeInvalidURL},
		{"rspamd timeout", store.SettingsAreaRspamd, map[string]string{"timeout": "1h"}, "timeout", CodeOutOfRange},
		{"rspamd timeout text", store.SettingsAreaRspamd, map[string]string{"timeout": "soon"}, "timeout", CodeInvalidDuration},
		{"rspamd password newline", store.SettingsAreaRspamd, map[string]string{"password": "a\r\nX: y"}, "password", CodeInvalidSecret},
		{"sa host slash", store.SettingsAreaSpamAssassin, map[string]string{"host": "a/b"}, "host", CodeInvalidHost},
		{"sa port zero", store.SettingsAreaSpamAssassin, map[string]string{"port": "0"}, "port", CodeOutOfRange},
		{"sa port high", store.SettingsAreaSpamAssassin, map[string]string{"port": "70000"}, "port", CodeOutOfRange},
		{"sa port text", store.SettingsAreaSpamAssassin, map[string]string{"port": "x"}, "port", CodeInvalidNumber},
		{"clamav relative socket", store.SettingsAreaClamAV, map[string]string{"socket": "clamd.sock"}, "socket", CodeInvalidPath},
		{"clamav NUL socket", store.SettingsAreaClamAV, map[string]string{"socket": "/run/a\x00b"}, "socket", CodeInvalidPath},
		{"clamav on_failure", store.SettingsAreaClamAV, map[string]string{"on_failure": "ignore"}, "on_failure", CodeInvalidValue},
		{"dnsbl bad zone name", store.SettingsAreaDNSBL, map[string]string{"zones": "-bad.example 0.2"}, "zones", CodeInvalidZone},
		{"dnsbl single label", store.SettingsAreaDNSBL, map[string]string{"zones": "localhost 0.2"}, "zones", CodeInvalidZone},
		{"dnsbl duplicate", store.SettingsAreaDNSBL, map[string]string{"zones": "a.example 0.2\nA.example. 0.3"}, "zones", CodeDuplicateZone},
		{"dnsbl weight zero", store.SettingsAreaDNSBL, map[string]string{"zones": "a.example 0"}, "zones", CodeOutOfRange},
		{"dnsbl weight above one", store.SettingsAreaDNSBL, map[string]string{"zones": "a.example 2"}, "zones", CodeOutOfRange},
		{"dnsbl no weight", store.SettingsAreaDNSBL, map[string]string{"zones": "a.example"}, "zones", CodeInvalidZone},
		{"dnsbl too many", store.SettingsAreaDNSBL, map[string]string{"zones": manyZones(MaxZones + 1)}, "zones", CodeTooManyZones},
		// Blank lines parse to nothing, so only the raw length check stops
		// an oversized submission before it is parsed.
		{"dnsbl oversized raw", store.SettingsAreaDNSBL, map[string]string{"zones": "a.example 0.2" + strings.Repeat("\n", maxZonesBytes)}, "zones", CodeTooManyZones},
		{"dnsbl timeout", store.SettingsAreaDNSBL, map[string]string{"timeout": "5m"}, "timeout", CodeOutOfRange},
		{"greylist delay too long", store.SettingsAreaGreylisting, map[string]string{"delay": "2h"}, "delay", CodeOutOfRange},
		{"greylist window not above delay", store.SettingsAreaGreylisting, map[string]string{"delay": "30m", "retry_window": "10m"}, "retry_window", CodeOutOfRange},
		{"greylist life below window", store.SettingsAreaGreylisting, map[string]string{"pass_lifetime": "1h"}, "pass_lifetime", CodeOutOfRange},
		{"greylist text", store.SettingsAreaGreylisting, map[string]string{"delay": "five minutes"}, "delay", CodeInvalidDuration},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, mem, logs := newService(t, config.Defaults(), nil)
			err := svc.Save(tc.area, "admin-1", tc.values, nil)
			fe, ok := IsFieldError(err)
			if !ok {
				t.Fatalf("Save error = %v, want a FieldError", err)
			}
			if fe.Field != tc.field || fe.Code != tc.code || fe.Area != tc.area {
				t.Errorf("got %+v, want field %q code %q", fe, tc.field, tc.code)
			}
			if mem.puts != 0 {
				t.Error("a refused save wrote a record")
			}
			for _, v := range tc.values {
				if len(v) > 4 && strings.Contains(fe.Error(), v) {
					t.Errorf("error text echoes the submitted value %q", v)
				}
			}
			if strings.Contains(logs.String(), "settings: changed") {
				t.Error("a refused save logged a change")
			}
		})
	}
}

func manyZones(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("z")
		b.WriteString(strings.Repeat("a", i%5+1))
		b.WriteString(string(rune('a' + i/5)))
		b.WriteString(".example 0.1\n")
	}
	return b.String()
}

func TestSaveAcceptsAndEffectiveReflects(t *testing.T) {
	svc, mem, _ := newService(t, config.Defaults(), nil)
	err := svc.Save(store.SettingsAreaAntispamBuiltin, "admin-1", map[string]string{"threshold": "0.4", "high_threshold": "0.8", "enabled": "false"}, nil)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if mem.puts != 1 || mem.recs[store.SettingsAreaAntispamBuiltin].UpdatedBy != "admin-1" {
		t.Errorf("record = %+v puts %d", mem.recs[store.SettingsAreaAntispamBuiltin], mem.puts)
	}
	fs, _ := svc.Effective(store.SettingsAreaAntispamBuiltin)
	for k, want := range map[string]string{"threshold": "0.4", "high_threshold": "0.8", "enabled": "false"} {
		f := field(t, fs, k)
		if f.Value != want || !f.FromStore || f.FromFile {
			t.Errorf("%s = %+v, want %q from the store", k, f, want)
		}
	}

	// Clear reverts a key to its default.
	if err := svc.Save(store.SettingsAreaAntispamBuiltin, "admin-1", nil, []string{"enabled"}); err != nil {
		t.Fatal(err)
	}
	fs, _ = svc.Effective(store.SettingsAreaAntispamBuiltin)
	if f := field(t, fs, "enabled"); f.Value != "true" || f.FromStore {
		t.Errorf("cleared enabled = %+v, want default true", f)
	}

	// Zones are normalised and an empty list is a real value.
	if err := svc.Save(store.SettingsAreaDNSBL, "a", map[string]string{"zones": "ZEN.Example. 0.30\nbl.example 0.5"}, nil); err != nil {
		t.Fatal(err)
	}
	fs, _ = svc.Effective(store.SettingsAreaDNSBL)
	if got := field(t, fs, "zones").Value; got != "zen.example 0.3\nbl.example 0.5" {
		t.Errorf("zones = %q", got)
	}
	if err := svc.Save(store.SettingsAreaDNSBL, "a", map[string]string{"zones": ""}, nil); err != nil {
		t.Fatal(err)
	}
	fs, _ = svc.Effective(store.SettingsAreaDNSBL)
	if f := field(t, fs, "zones"); f.Value != "" || !f.FromStore {
		t.Errorf("empty zone list = %+v, want stored and empty", f)
	}
}

func TestSaveRefusesKeysSetInFile(t *testing.T) {
	cfg := config.Defaults()
	cfg.Antispam.Builtin.Threshold = 0.7
	cfg.Antispam.Rspamd.Password = "from-file"
	fk := config.FileKeys{"antispam.builtin.threshold": true, "antispam.rspamd.password": true}
	svc, mem, _ := newService(t, cfg, fk)

	err := svc.Save(store.SettingsAreaAntispamBuiltin, "a", map[string]string{"threshold": "0.3"}, nil)
	if fe, ok := IsFieldError(err); !ok || fe.Code != CodeSetInFile || fe.Field != "threshold" {
		t.Fatalf("Save over a file key = %v, want set_in_file on threshold", err)
	}
	err = svc.Save(store.SettingsAreaAntispamBuiltin, "a", nil, []string{"threshold"})
	if fe, ok := IsFieldError(err); !ok || fe.Code != CodeSetInFile {
		t.Fatalf("clear of a file key = %v, want set_in_file", err)
	}
	err = svc.Save(store.SettingsAreaRspamd, "a", map[string]string{"password": "new"}, nil)
	if fe, ok := IsFieldError(err); !ok || fe.Code != CodeSetInFile {
		t.Fatalf("password over a file key = %v, want set_in_file", err)
	}
	if mem.puts != 0 {
		t.Error("a refused save wrote")
	}

	fs, _ := svc.Effective(store.SettingsAreaAntispamBuiltin)
	if f := field(t, fs, "threshold"); !f.FromFile || f.Value != "0.7" {
		t.Errorf("threshold = %+v, want file value 0.7 flagged FromFile", f)
	}
	// An unrelated key of the same area is still editable.
	if err := svc.Save(store.SettingsAreaAntispamBuiltin, "a", map[string]string{"high_threshold": "0.95"}, nil); err != nil {
		t.Errorf("save of a free key: %v", err)
	}
	// A stored value for a key the file later set is ignored.
	mem.recs[store.SettingsAreaAntispamBuiltin].Values["threshold"] = "0.2"
	fs, _ = svc.Effective(store.SettingsAreaAntispamBuiltin)
	if f := field(t, fs, "threshold"); f.Value != "0.7" || f.FromStore {
		t.Errorf("stored value beat the file: %+v", f)
	}
}

func TestCredentialsAreWriteOnly(t *testing.T) {
	const secret = "hunter2-very-secret"
	svc, mem, logs := newService(t, config.Defaults(), nil)

	fs, _ := svc.Effective(store.SettingsAreaRspamd)
	if f := field(t, fs, "password"); f.SecretSet || f.Value != "" || !f.Secret {
		t.Fatalf("fresh password field = %+v", f)
	}

	if err := svc.Save(store.SettingsAreaRspamd, "admin-7", map[string]string{"password": secret, "enabled": "true"}, nil); err != nil {
		t.Fatal(err)
	}
	if mem.recs[store.SettingsAreaRspamd].Values["password"] != secret {
		t.Fatal("password was not stored")
	}
	fs, _ = svc.Effective(store.SettingsAreaRspamd)
	if f := field(t, fs, "password"); !f.SecretSet || f.Value != "" {
		t.Errorf("password field = %+v, want set and valueless", f)
	}
	for _, f := range fs {
		if strings.Contains(f.Value, secret) {
			t.Errorf("field %s carries the secret", f.Key)
		}
	}

	// An empty credential keeps the stored one.
	if err := svc.Save(store.SettingsAreaRspamd, "admin-7", map[string]string{"password": "", "timeout": "20s"}, nil); err != nil {
		t.Fatal(err)
	}
	if mem.recs[store.SettingsAreaRspamd].Values["password"] != secret {
		t.Error("an empty credential replaced the stored one")
	}

	// Explicit clear removes it.
	if err := svc.Save(store.SettingsAreaRspamd, "admin-7", nil, []string{"password"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := mem.recs[store.SettingsAreaRspamd].Values["password"]; ok {
		t.Error("clear did not remove the credential")
	}
	fs, _ = svc.Effective(store.SettingsAreaRspamd)
	if f := field(t, fs, "password"); f.SecretSet {
		t.Error("password still reported set after clear")
	}

	out := logs.String()
	if strings.Contains(out, secret) {
		t.Errorf("the credential reached the log:\n%s", out)
	}
	if !strings.Contains(out, "admin-7") || !strings.Contains(out, "change=changed") || !strings.Contains(out, "change=cleared") {
		t.Errorf("audit lines for the credential missing:\n%s", out)
	}
}

func TestAuditLogNamesAdminKeyAndValues(t *testing.T) {
	svc, _, logs := newService(t, config.Defaults(), nil)
	if err := svc.Save(store.SettingsAreaAntispamBuiltin, "admin-42", map[string]string{"threshold": "0.4"}, nil); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, want := range []string{"settings: changed", "admin=admin-42", "area=antispam_builtin", "key=threshold", "old=0.5", "new=0.4"} {
		if !strings.Contains(out, want) {
			t.Errorf("audit log lacks %q:\n%s", want, out)
		}
	}
	// A save that changes nothing logs nothing.
	logs.mu.Lock()
	logs.b.Reset()
	logs.mu.Unlock()
	if err := svc.Save(store.SettingsAreaAntispamBuiltin, "admin-42", map[string]string{"threshold": "0.4"}, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "settings: changed") {
		t.Errorf("an unchanged save logged a change:\n%s", logs.String())
	}
}

func TestSavePropagatesWriteFailure(t *testing.T) {
	svc, mem, logs := newService(t, config.Defaults(), nil)
	mem.putErr = errors.New("raft: not leader")
	err := svc.Save(store.SettingsAreaClamAV, "a", map[string]string{"enabled": "true"}, nil)
	if err == nil {
		t.Fatal("a failed write reported success")
	}
	if _, ok := IsFieldError(err); ok {
		t.Error("a write failure is not a field error")
	}
	if strings.Contains(logs.String(), "settings: changed") {
		t.Error("a failed write was audited as a change")
	}
}

func TestSaveCheckHookAndSavedHook(t *testing.T) {
	svc, mem, _ := newService(t, config.Defaults(), nil)
	svc.SetCheck(func(area string, merged map[string]string) *FieldError {
		if area == store.SettingsAreaClamAV && merged["enabled"] == "true" {
			return &FieldError{Field: "enabled", Code: CodeStageDisabledInCfg}
		}
		return nil
	})
	saved := 0
	svc.SetSaved(func() { saved++ })
	err := svc.Save(store.SettingsAreaClamAV, "a", map[string]string{"enabled": "true"}, nil)
	if fe, ok := IsFieldError(err); !ok || fe.Code != CodeStageDisabledInCfg || fe.Area != store.SettingsAreaClamAV {
		t.Fatalf("check hook error = %v", err)
	}
	if mem.puts != 0 || saved != 0 {
		t.Errorf("puts %d saved %d after a refused save", mem.puts, saved)
	}
	if err := svc.Save(store.SettingsAreaClamAV, "a", map[string]string{"socket": "/run/c.sock"}, nil); err != nil {
		t.Fatal(err)
	}
	if saved != 1 {
		t.Errorf("saved hook ran %d times, want 1", saved)
	}
}

// A bad stored value is logged by area and key, never by value, and only that
// field falls back; a scanner is never switched off by the fallback.
func TestInvalidStoredValuesFallBack(t *testing.T) {
	const secretish = "p@ss-never-log-me"
	mem := newMem()
	mem.recs[store.SettingsAreaClamAV] = &store.SettingsRecord{Values: map[string]string{
		"enabled": "true", "socket": "relative/path.sock", "on_failure": "ignore",
	}}
	mem.recs[store.SettingsAreaRspamd] = &store.SettingsRecord{Values: map[string]string{
		"enabled": "true", "password": secretish + "\n", "timeout": "forever", "url": "http://u:" + secretish + "@h",
	}}
	mem.recs[store.SettingsAreaAntispamBuiltin] = &store.SettingsRecord{Values: map[string]string{
		"threshold": "0.9", "high_threshold": "0.2", "bogus": "1",
	}}
	mem.getErrs[store.SettingsAreaGreylisting] = errors.New("record does not decode: " + secretish)

	logs := &logBuf{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	r := Resolve(config.Defaults(), config.FileKeys{}, mem.Get, logger)

	if !r.Bool(store.SettingsAreaClamAV, "enabled") {
		t.Error("an invalid sibling switched ClamAV off")
	}
	if got := r.Value(store.SettingsAreaClamAV, "socket"); got != "/var/run/clamav/clamd.ctl" {
		t.Errorf("socket = %q, want the default", got)
	}
	if got := r.Value(store.SettingsAreaClamAV, "on_failure"); got != "quarantine" {
		t.Errorf("on_failure = %q, want quarantine", got)
	}
	if !r.Bool(store.SettingsAreaRspamd, "enabled") {
		t.Error("valid rspamd enabled was dropped")
	}
	if r.Value(store.SettingsAreaRspamd, "password") != "" {
		t.Error("an invalid password was applied")
	}
	if got := r.Value(store.SettingsAreaRspamd, "url"); got != "http://localhost:11333" {
		t.Errorf("url = %q, want the default", got)
	}
	// The pair is inconsistent (high below tag): both stored values go.
	if r.Value(store.SettingsAreaAntispamBuiltin, "threshold") != "0.5" || r.Value(store.SettingsAreaAntispamBuiltin, "high_threshold") != "0.9" {
		t.Errorf("inconsistent thresholds kept: %q %q",
			r.Value(store.SettingsAreaAntispamBuiltin, "threshold"), r.Value(store.SettingsAreaAntispamBuiltin, "high_threshold"))
	}
	if r.Value(store.SettingsAreaGreylisting, "delay") != "5m" {
		t.Error("an unreadable record did not fall back to the default")
	}

	out := logs.String()
	if strings.Contains(out, secretish) {
		t.Errorf("a stored value reached the log:\n%s", out)
	}
	for _, want := range []string{"settings: invalid stored value", "area=clamav", "key=socket", "key=on_failure", "area=rspamd", "key=password", "key=bogus", "area=greylisting"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

func TestApplyWritesStoredValuesButNotFileKeys(t *testing.T) {
	cfg := config.Defaults()
	cfg.Antivirus.ClamAV.Socket = "/run/file.sock"
	fk := config.FileKeys{"antivirus.clamav.socket": true}
	mem := newMem()
	mem.recs[store.SettingsAreaClamAV] = &store.SettingsRecord{Values: map[string]string{"enabled": "true", "socket": "/run/stored.sock", "on_failure": "accept"}}
	mem.recs[store.SettingsAreaDNSBL] = &store.SettingsRecord{Values: map[string]string{"enabled": "true", "zones": "zen.example 0.4"}}
	mem.recs[store.SettingsAreaRspamd] = &store.SettingsRecord{Values: map[string]string{"password": "pw", "timeout": "7s"}}
	mem.recs[store.SettingsAreaGreylisting] = &store.SettingsRecord{Values: map[string]string{"enabled": "true", "delay": "2m"}}
	mem.recs[store.SettingsAreaSpamAssassin] = &store.SettingsRecord{Values: map[string]string{"enabled": "true", "host": "spamd", "port": "784"}}

	r := Resolve(cfg, fk, mem.Get, slog.New(slog.NewTextHandler(&logBuf{}, nil)))
	eff := r.Apply(cfg)

	if eff.Antivirus.ClamAV.Socket != "/run/file.sock" {
		t.Errorf("socket = %q, the file value must win", eff.Antivirus.ClamAV.Socket)
	}
	if !eff.Antivirus.ClamAV.Enabled || eff.Antivirus.ClamAV.FailurePolicy() != "accept" {
		t.Errorf("clamav = %+v", eff.Antivirus.ClamAV)
	}
	if !eff.Antispam.DNSBLEnabled() || len(eff.Antispam.DNSBLZones()) != 1 || eff.Antispam.DNSBLZones()[0].Weight != 0.4 {
		t.Errorf("dnsbl zones = %+v", eff.Antispam.DNSBLZones())
	}
	if eff.Antispam.Rspamd.Password != "pw" || eff.Antispam.Rspamd.RspamdTimeout().Seconds() != 7 {
		t.Errorf("rspamd = timeout %v", eff.Antispam.Rspamd.RspamdTimeout())
	}
	if g := eff.SMTP.GreylistSettings(); !g.Enabled || g.Delay != "2m" || g.RetryWindow != "4h" {
		t.Errorf("greylisting = %+v", g)
	}
	if !eff.Antispam.SpamAssassin.SAEnabled() || eff.Antispam.SpamAssassin.SAPort() != 784 || eff.Antispam.SpamAssassin.SAHost() != "spamd" {
		t.Errorf("spamassassin = %+v", eff.Antispam.SpamAssassin)
	}
	if cfg.Antivirus.ClamAV.Enabled || cfg.Antispam.Rspamd.Password != "" {
		t.Error("Apply mutated its input")
	}
	if got := r.String(); strings.Contains(got, "pw") {
		t.Errorf("String leaks: %q", got)
	}
	enabled, d, _, _ := r.GreylistTimings()
	if !enabled || d.Minutes() != 2 {
		t.Errorf("GreylistTimings = %v %v", enabled, d)
	}
}

func TestFingerprintChangesWithValuesAndSource(t *testing.T) {
	cfg := config.Defaults()
	mem := newMem()
	logger := slog.New(slog.NewTextHandler(&logBuf{}, nil))
	a := Resolve(cfg, nil, mem.Get, logger).Fingerprint(store.SettingsAreaRspamd)
	mem.recs[store.SettingsAreaRspamd] = &store.SettingsRecord{Values: map[string]string{"password": "x"}}
	b := Resolve(cfg, nil, mem.Get, logger).Fingerprint(store.SettingsAreaRspamd)
	mem.recs[store.SettingsAreaRspamd] = &store.SettingsRecord{Values: map[string]string{"password": "y"}}
	c := Resolve(cfg, nil, mem.Get, logger).Fingerprint(store.SettingsAreaRspamd)
	if a == b || b == c || a == c {
		t.Errorf("fingerprints do not distinguish the states: %s %s %s", a, b, c)
	}
	if strings.Contains(b, "x") && len(b) < 60 {
		t.Errorf("fingerprint looks like a value: %s", b)
	}
	if d := Resolve(cfg, nil, mem.Get, logger).Fingerprint(store.SettingsAreaClamAV); d == c {
		t.Error("different areas share a fingerprint")
	}
}

func TestFieldKinds(t *testing.T) {
	svc, _, _ := newService(t, config.Defaults(), nil)
	want := map[string]map[string]string{
		store.SettingsAreaAntispamBuiltin: {"enabled": "bool", "threshold": "number"},
		store.SettingsAreaRspamd:          {"url": "text", "password": "text"},
		store.SettingsAreaDNSBL:           {"zones": "zones"},
	}
	for area, keys := range want {
		fs, err := svc.Effective(area)
		if err != nil {
			t.Fatal(err)
		}
		for k, kind := range keys {
			if got := field(t, fs, k).Kind; got != kind {
				t.Errorf("%s.%s kind = %q, want %q", area, k, got, kind)
			}
		}
	}
}

func TestRspamdURLChangeNeedsCredential(t *testing.T) {
	const (
		oldURL = "http://rspamd.internal:11333"
		newURL = "http://elsewhere.example:11333"
	)
	tests := []struct {
		name string
		// filePassword sets the password in the configuration file.
		filePassword bool
		// storedPassword stores a password through the web admin first.
		storedPassword bool
		values         map[string]string
		clear          []string
		field, code    string // empty: the save is accepted
	}{
		{name: "stored password, url only", storedPassword: true,
			values: map[string]string{"url": newURL}, field: "password", code: CodeReentryRequired},
		{name: "stored password, url with empty password", storedPassword: true,
			values: map[string]string{"url": newURL, "password": ""}, field: "password", code: CodeReentryRequired},
		{name: "stored password, url cleared to default", storedPassword: true,
			clear: []string{"url"}, field: "password", code: CodeReentryRequired},
		{name: "stored password, url with new password", storedPassword: true,
			values: map[string]string{"url": newURL, "password": "fresh"}},
		{name: "stored password, url with password cleared", storedPassword: true,
			values: map[string]string{"url": newURL}, clear: []string{"password"}},
		{name: "stored password, same url resubmitted", storedPassword: true,
			values: map[string]string{"url": oldURL, "timeout": "10s"}},
		{name: "file password, url only", filePassword: true,
			values: map[string]string{"url": newURL}, field: "url", code: CodeURLPinnedByFile},
		{name: "file password, url cleared to default", filePassword: true,
			clear: []string{"url"}, field: "url", code: CodeURLPinnedByFile},
		{name: "file password, unrelated key", filePassword: true,
			values: map[string]string{"timeout": "10s"}},
		{name: "no password, url only",
			values: map[string]string{"url": newURL}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			fk := config.FileKeys{}
			if tc.filePassword {
				cfg.Antispam.Rspamd.Password = "from-file"
				fk["antispam.rspamd.password"] = true
			}
			svc, mem, _ := newService(t, cfg, fk)
			seed := map[string]string{"url": oldURL}
			if tc.storedPassword {
				seed["password"] = "stored-secret"
			}
			// Seeded directly: an earlier save (or a file edit since) put
			// the url in place.
			mem.recs[store.SettingsAreaRspamd] = &store.SettingsRecord{Values: seed}

			err := svc.Save(store.SettingsAreaRspamd, "a", tc.values, tc.clear)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("Save = %v, want accepted", err)
				}
				return
			}
			fe, ok := IsFieldError(err)
			if !ok || fe.Field != tc.field || fe.Code != tc.code {
				t.Fatalf("Save = %v, want %s on %s", err, tc.code, tc.field)
			}
			if mem.puts != 0 {
				t.Error("a refused save wrote a record")
			}
		})
	}
}
