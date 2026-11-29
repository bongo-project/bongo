package agent

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/antispam"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/pipeline"
	pipelineantispam "github.com/bongo-project/bongo/internal/pipeline/antispam"
	"github.com/bongo-project/bongo/internal/settings"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// settingsApplier is a RaftApplier over one Pebble store that applies a PUT
// or DELETE directly, as the FSM does, and calls notify for a key under
// /system/settings/ so the live-apply hook is exercised too.
type settingsTestApplier struct {
	ps     *store.PebbleStore
	notify func()
}

func (a *settingsTestApplier) ApplyCommand(cmd *bongov1.RaftCommand, _ time.Duration) error {
	switch cmd.Op {
	case bongov1.Op_OP_PUT:
		if err := a.ps.Set(cmd.Key, cmd.Value); err != nil {
			return err
		}
	case bongov1.Op_OP_DELETE:
		if err := a.ps.Delete(cmd.Key); err != nil {
			return err
		}
	}
	if strings.HasPrefix(string(cmd.Key), store.SettingsPrefix) && a.notify != nil {
		a.notify()
	}
	return nil
}

type settingsEnv struct {
	a      *Agent
	app    *settingsApplier
	ps     *store.PebbleStore
	logs   *syncBuf
	logger *slog.Logger
}

// newSettingsEnv builds an Agent with a real Pebble settings store and the
// threshold holder, with no listeners. fk are the keys the "file" set.
func newSettingsEnv(t *testing.T, cfg *config.Config, fk config.FileKeys) *settingsEnv {
	t.Helper()
	ps, err := store.NewPebbleStore(filepath.Join(t.TempDir(), "pebble"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	logs := &syncBuf{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	holder, err := newSpamThresholdHolder(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{Config: cfg, logger: logger, Store: ps, spamThresholds: holder, fileKeys: fk}
	ta := &settingsTestApplier{ps: ps}
	a.SettingsStore = store.NewSettingsStore(ps, ta)
	app := a.settingsApplierOnce()
	ta.notify = app.notify
	return &settingsEnv{a: a, app: app, ps: ps, logs: logs, logger: logger}
}

// antispamStage registers the antispam stage the way buildPipelineStages does.
func (e *settingsEnv) antispamStage(backend string) pipeline.Processor {
	holder := e.a.spamThresholdHolder()
	scorer := antispam.NewScorer()
	build := func(eff *config.Config, choice antispamChoice) pipeline.Processor {
		return buildAntispamProcessorWith(eff, backend, choice, scorer, nil, nil, e.logger, holder)
	}
	return e.app.registerAntispam(build)
}

func (e *settingsEnv) save(t *testing.T, area string, values map[string]string, clear ...string) {
	t.Helper()
	if err := e.a.Settings.Save(area, "admin-1", values, clear); err != nil {
		t.Fatalf("Save(%s, %v): %v", area, values, err)
	}
}

const spammyMessage = "From: promo@bulk.example\r\nTo: bob@example.com\r\nSubject: FREE MONEY!!! CLICK NOW\r\n" +
	"Message-ID: <spam-1@bulk.example>\r\nContent-Type: text/plain\r\n\r\n" +
	"Congratulations winner! Claim your free prize now. Click here to buy cheap viagra, " +
	"100% guaranteed, no obligation, act now, limited time offer, unsubscribe here.\r\n"

func classify(t *testing.T, p pipeline.Processor, msg string) *bongov1.StageResult {
	t.Helper()
	env := &bongov1.QueueEnvelope{Sender: "promo@bulk.example", Recipients: []string{"bob@example.com"}}
	res, err := p.Process(context.Background(), env, strings.NewReader(msg))
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	return res
}

// The acceptance test: change the threshold through the settings and classify
// one message either side of it, with no restart.
func TestSettingsThresholdAppliesToNextMessage(t *testing.T) {
	cfg := config.Defaults()
	e := newSettingsEnv(t, cfg, nil)
	stage := e.antispamStage("builtin")

	base := classify(t, stage, spammyMessage)
	score := float64(base.Score)
	if score < 0.1 || score > 0.98 {
		t.Fatalf("test message scores %v; pick one that scores inside (0.1, 0.98)", score)
	}
	below := score - 0.01
	above := score + 0.01

	e.save(t, store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": fmtF(below), "high_threshold": "1"})
	if got := classify(t, stage, spammyMessage).Action; got != "tag" {
		t.Errorf("threshold %v below score %v: action %q, want tag", below, score, got)
	}

	e.save(t, store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": fmtF(above), "high_threshold": "1"})
	if got := classify(t, stage, spammyMessage).Action; got != "pass" {
		t.Errorf("threshold %v above score %v: action %q, want pass", above, score, got)
	}
	if th := e.a.spamThresholds.Thresholds(); float64(th.Tag) < above-1e-6 || float64(th.Tag) > above+1e-6 {
		t.Errorf("shared holder tag = %v, want %v (the deliver stage reads this one)", th.Tag, above)
	}

	// Clearing the stored values returns to the defaults on the next message.
	e.save(t, store.SettingsAreaAntispamBuiltin, nil, "threshold", "high_threshold")
	if th := e.a.spamThresholds.Thresholds(); th.Tag != 0.5 || th.High != 0.9 {
		t.Errorf("holder after clear = %+v, want the defaults", th)
	}
}

func fmtF(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// A threshold the file sets is not overridden by a stored value, and a SIGHUP
// that changes it still applies, as it did before settings existed.
func TestSettingsFileThresholdWinsAndSIGHUPStillApplies(t *testing.T) {
	f := newReloadFixture(t, defaultConf(), nil)
	// Give the fixture agent a real settings store and the keys its file sets.
	_, _, fk, err := config.LoadFileWithKeys(f.file)
	if err != nil {
		t.Fatal(err)
	}
	f.a.fileKeys = fk
	ps, err := store.NewPebbleStore(filepath.Join(t.TempDir(), "pebble"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	f.a.Store = ps
	ta := &settingsTestApplier{ps: ps}
	f.a.SettingsStore = store.NewSettingsStore(ps, ta)
	app := f.a.settingsApplierOnce()
	ta.notify = app.notify

	// The file sets threshold and high_threshold: a stored pair is refused...
	err = f.a.Settings.Save(store.SettingsAreaAntispamBuiltin, "admin-1", map[string]string{"threshold": "0.2"}, nil)
	if fe, ok := settings.IsFieldError(err); !ok || fe.Code != settings.CodeSetInFile {
		t.Fatalf("Save over a file key = %v, want set_in_file", err)
	}
	// ...and one planted in Pebble behind the API's back is ignored.
	if err := ps.Set([]byte("/system/settings/antispam_builtin"), mustEncode(t, store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "0.2", "high_threshold": "0.25"})); err != nil {
		t.Fatal(err)
	}
	app.applyNow()
	if got := f.a.spamThresholds.Thresholds(); got != (pipeline.SpamThresholds{Tag: 0.5, High: 0.9}) {
		t.Fatalf("holder = %+v, a stored value overrode the file", got)
	}

	next := defaultConf()
	next.Threshold, next.High = "0.3", "0.7"
	f.write(next)
	if err := f.reload(); err != nil {
		t.Fatal(err)
	}
	if got := f.a.spamThresholds.Thresholds(); got != (pipeline.SpamThresholds{Tag: 0.3, High: 0.7}) {
		t.Errorf("after SIGHUP holder = %+v, want {0.3 0.7}", got)
	}
	// A later apply (poll, FSM hook) keeps the reloaded file value.
	app.applyNow()
	if got := f.a.spamThresholds.Thresholds(); got != (pipeline.SpamThresholds{Tag: 0.3, High: 0.7}) {
		t.Errorf("after a later apply holder = %+v, the poll undid the reload", got)
	}
}

func mustEncode(t *testing.T, area string, v map[string]string) []byte {
	t.Helper()
	ps, err := store.NewPebbleStore(filepath.Join(t.TempDir(), "enc"))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	s := store.NewSettingsStore(ps, &settingsTestApplier{ps: ps})
	if err := s.Put(area, v, "x"); err != nil {
		t.Fatal(err)
	}
	b, err := ps.Get([]byte(store.SettingsPrefix + area))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSettingsBuiltinEnabledOffDropsOnlyTheHeuristic(t *testing.T) {
	e := newSettingsEnv(t, config.Defaults(), nil)
	stage := e.antispamStage("builtin")
	on := classify(t, stage, spammyMessage)
	if on.Score <= 0 {
		t.Fatalf("heuristic score %v, want > 0 with the scorer on", on.Score)
	}
	e.save(t, store.SettingsAreaAntispamBuiltin, map[string]string{"enabled": "false"})
	off := classify(t, stage, spammyMessage)
	if off.Score != 0 || off.Action != "pass" {
		t.Errorf("scorer off: score %v action %q, want 0 and pass", off.Score, off.Action)
	}
	e.save(t, store.SettingsAreaAntispamBuiltin, nil, "enabled")
	if back := classify(t, stage, spammyMessage); back.Score != on.Score {
		t.Errorf("after clear score %v, want %v", back.Score, on.Score)
	}
}

// Which scanners run: HCL-only setups behave exactly as before, and a scanner
// switched on in the web runs even though the file's stage backend is the
// builtin.
func TestSettingsExternalScannerSelection(t *testing.T) {
	rspamd := httptestRspamd(t)

	tests := []struct {
		name      string
		prepare   func(*config.Config)
		fk        config.FileKeys
		backend   string
		save      map[string]map[string]string
		wantExtra bool
	}{
		{"file backend builtin, rspamd off in file", func(c *config.Config) {}, config.FileKeys{"antispam.rspamd.enabled": true}, "builtin", nil, false},
		{"file enables rspamd but backend is builtin", func(c *config.Config) { c.Antispam.Rspamd.Enabled = true; c.Antispam.Rspamd.URL = rspamd },
			config.FileKeys{"antispam.rspamd.enabled": true}, "builtin", nil, false},
		{"file enables rspamd and backend names it", func(c *config.Config) { c.Antispam.Rspamd.Enabled = true; c.Antispam.Rspamd.URL = rspamd },
			config.FileKeys{"antispam.rspamd.enabled": true}, "rspamd", nil, true},
		{"web enables rspamd with backend builtin", func(c *config.Config) {}, nil, "builtin",
			map[string]map[string]string{store.SettingsAreaRspamd: {"enabled": "true", "url": rspamd}}, true},
		{"web enables spamassassin with backend builtin", func(c *config.Config) {}, nil, "builtin",
			map[string]map[string]string{store.SettingsAreaSpamAssassin: {"enabled": "true", "host": "spamd.invalid"}}, true},
		{"web enables both", func(c *config.Config) {}, nil, "builtin",
			map[string]map[string]string{store.SettingsAreaRspamd: {"enabled": "true", "url": rspamd}, store.SettingsAreaSpamAssassin: {"enabled": "true", "host": "spamd.invalid"}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			tc.prepare(cfg)
			e := newSettingsEnv(t, cfg, tc.fk)
			stage := e.antispamStage(tc.backend)
			for area, vals := range tc.save {
				e.save(t, area, vals)
			}
			cur := stage.(*swapProcessor).Current()
			_, composite := cur.(*pipelineantispam.CompositeProcessor)
			if composite != tc.wantExtra {
				t.Errorf("current processor %T, composite = %v, want %v", cur, composite, tc.wantExtra)
			}
		})
	}
}

func newRspamdServer(t *testing.T, password *atomic.Value) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		password.Store(r.Header.Get("Password"))
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"action":"no action","score":0.5,"required_score":15,"symbols":{}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func httptestRspamd(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return "http://" + ln.Addr().String() // nothing serves: calls fail and the composite degrades
}

// A stored rspamd password reaches the scanner as the Password header, and
// never reaches a log or a result.
func TestSettingsRspamdPasswordHeader(t *testing.T) {
	const secret = "rspamd-pass-1234"
	var got atomic.Value
	srv := newRspamdServer(t, &got)
	e := newSettingsEnv(t, config.Defaults(), nil)
	stage := e.antispamStage("builtin")
	e.save(t, store.SettingsAreaRspamd, map[string]string{"enabled": "true", "url": srv, "password": secret, "timeout": "5s"})
	res := classify(t, stage, spammyMessage)
	if hdr, _ := got.Load().(string); hdr != secret {
		t.Errorf("rspamd saw Password %q, want the stored credential", hdr)
	}
	if strings.Contains(e.logs.String(), secret) {
		t.Errorf("the credential reached the log:\n%s", e.logs.String())
	}
	if strings.Contains(strings.Join(res.Reasons, " "), secret) {
		t.Error("the credential reached the result")
	}
	fs, _ := e.a.Settings.Effective(store.SettingsAreaRspamd)
	for _, f := range fs {
		if f.Secret && (f.Value != "" || !f.SecretSet) {
			t.Errorf("password field = %+v", f)
		}
	}
}

// A bad record in Pebble is logged and skipped; the scanners stay on and the
// node keeps running.
func TestSettingsCorruptAndInvalidStoredValues(t *testing.T) {
	const planted = "planted-secret-value"
	e := newSettingsEnv(t, config.Defaults(), nil)
	stage := e.antispamStage("builtin")
	// A record that is not a protobuf at all, and one with bad values.
	if err := e.ps.Set([]byte("/system/settings/clamav"), []byte{0xff, 0xfe, 0xfd}); err != nil {
		t.Fatal(err)
	}
	if err := e.ps.Set([]byte("/system/settings/antispam_builtin"), mustEncode(t, store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "0.9", "high_threshold": "0.95"})); err != nil {
		t.Fatal(err)
	}
	// An rspamd record whose url carries user information and the planted text.
	rs := &bongov1.RspamdSettings{}
	en := true
	u := "http://user:" + planted + "@rspamd:11333"
	rs.Enabled, rs.Url = &en, &u
	raw, err := proto.Marshal(rs)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ps.Set([]byte("/system/settings/rspamd"), raw); err != nil {
		t.Fatal(err)
	}

	e.app.applyNow() // must not panic

	if th := e.a.spamThresholds.Thresholds(); th.Tag < 0.89 || th.Tag > 0.91 {
		t.Errorf("valid stored thresholds not applied: %+v", th)
	}
	r := e.app.resolve()
	if r.Value(store.SettingsAreaRspamd, "url") != "http://localhost:11333" {
		t.Errorf("an invalid url was applied")
	}
	if !r.Bool(store.SettingsAreaRspamd, "enabled") {
		t.Error("the valid enabled flag was dropped with its invalid sibling")
	}
	if r.Bool(store.SettingsAreaClamAV, "enabled") {
		t.Error("an unreadable record changed the default")
	}
	_ = classify(t, stage, spammyMessage) // the stage still works
	out := e.logs.String()
	if strings.Contains(out, planted) {
		t.Errorf("a stored value reached the log:\n%s", out)
	}
	if !strings.Contains(out, "settings: invalid stored value") {
		t.Errorf("no log line for the bad records:\n%s", out)
	}
}

func TestSettingsClamAVRefusedWhenFileDisablesStage(t *testing.T) {
	cfg := config.Defaults()
	cfg.Pipeline.Stages = []config.StageConfig{{Name: "antispam", Enabled: true, Backend: "builtin"}, {Name: "rules", Enabled: true}}
	e := newSettingsEnv(t, cfg, config.FileKeys{"pipeline.stage": true})
	err := e.a.Settings.Save(store.SettingsAreaClamAV, "admin-1", map[string]string{"enabled": "true"}, nil)
	if fe, ok := settings.IsFieldError(err); !ok || fe.Code != settings.CodeStageDisabledInCfg || fe.Field != "enabled" {
		t.Fatalf("Save = %v, want stage_disabled_in_file on enabled", err)
	}
	// Other ClamAV keys are still editable, and switching it off is allowed.
	e.save(t, store.SettingsAreaClamAV, map[string]string{"socket": "/run/c.sock", "enabled": "false"})

	// With the stage enabled in the file it is accepted.
	cfg2 := config.Defaults()
	cfg2.Pipeline.Stages = []config.StageConfig{{Name: "antispam", Enabled: true}, {Name: "antivirus", Enabled: true}}
	e2 := newSettingsEnv(t, cfg2, config.FileKeys{"pipeline.stage": true})
	e2.save(t, store.SettingsAreaClamAV, map[string]string{"enabled": "true"})
}

// With the stage list at its defaults the antivirus stage is always built, in
// its usual place, and passes mail through while scanning is off.
// The rules stage needs a rules store, which this agent does not have, so it
// is absent from every case.
func TestBuildPipelineStagesAlwaysHasAntivirusStage(t *testing.T) {
	tests := []struct {
		name      string
		fk        config.FileKeys
		stages    []config.StageConfig
		wantNames []string
	}{
		{"defaults", nil, nil, []string{"antispam", "antivirus", "attachment_policy", "deliver"}},
		{"file lists stages without antivirus", config.FileKeys{"pipeline.stage": true},
			[]config.StageConfig{{Name: "antispam", Enabled: true, Backend: "builtin"}, {Name: "rules", Enabled: true}},
			[]string{"antispam", "deliver"}},
		{"file enables antivirus", config.FileKeys{"pipeline.stage": true},
			[]config.StageConfig{{Name: "antispam", Enabled: true}, {Name: "antivirus", Enabled: true}, {Name: "rules", Enabled: true}},
			[]string{"antispam", "antivirus", "deliver"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			if tc.stages != nil {
				cfg.Pipeline.Stages = tc.stages
			}
			a := &Agent{Config: cfg, logger: testLogger(), fileKeys: tc.fk}
			holder, err := newSpamThresholdHolder(cfg)
			if err != nil {
				t.Fatal(err)
			}
			a.spamThresholds = holder
			stages, _ := a.buildPipelineStages(nil)
			var names []string
			for _, s := range stages {
				names = append(names, s.Name())
			}
			if strings.Join(names, ",") != strings.Join(tc.wantNames, ",") {
				t.Errorf("stages = %v, want %v", names, tc.wantNames)
			}
			for _, s := range stages {
				if s.Name() == "antivirus" {
					res, err := s.Process(context.Background(), &bongov1.QueueEnvelope{}, strings.NewReader("x"))
					if err != nil || res.Action != "pass" || res.Stage != "antivirus" {
						t.Errorf("antivirus with scanning off = %+v, %v; want a pass", res, err)
					}
				}
			}
		})
	}
}

// fakeClamd answers INSTREAM on a unix socket and counts the scans.
type fakeClamd struct {
	path  string
	scans atomic.Int64
	reply atomic.Value // string
}

func startFakeClamd(t *testing.T) *fakeClamd {
	t.Helper()
	// A unix socket path is limited to about 100 bytes, which t.TempDir()
	// under a long test name exceeds, so use a short directory.
	dir, err := os.MkdirTemp("", "bgc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeClamd{path: filepath.Join(dir, "c.sock")}
	f.reply.Store("stream: OK\n")
	ln, err := net.Listen("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				cmd := make([]byte, len("zINSTREAM\x00"))
				if _, err := io.ReadFull(c, cmd); err != nil {
					return
				}
				for {
					var l [4]byte
					if _, err := io.ReadFull(c, l[:]); err != nil {
						return
					}
					n := binary.BigEndian.Uint32(l[:])
					if n == 0 {
						break
					}
					if _, err := io.CopyN(io.Discard, c, int64(n)); err != nil {
						return
					}
				}
				f.scans.Add(1)
				_, _ = c.Write([]byte(f.reply.Load().(string)))
			}()
		}
	}()
	return f
}

func TestSettingsClamAVSwitchedOnLive(t *testing.T) {
	clamd := startFakeClamd(t)
	e := newSettingsEnv(t, config.Defaults(), nil)
	av := e.app.registerAntivirus()

	res := classify(t, av, "From: a@b.example\r\n\r\nhello\r\n")
	if res.Action != "pass" || clamd.scans.Load() != 0 {
		t.Fatalf("scanning off: action %q scans %d", res.Action, clamd.scans.Load())
	}

	e.save(t, store.SettingsAreaClamAV, map[string]string{"enabled": "true", "socket": clamd.path})
	res = classify(t, av, "From: a@b.example\r\n\r\nhello\r\n")
	if res.Action != "pass" || res.Backend != "clamav" || clamd.scans.Load() != 1 {
		t.Fatalf("scanning on: %+v scans %d, want one clean scan", res, clamd.scans.Load())
	}

	clamd.reply.Store("stream: Eicar-Test-Signature FOUND\n")
	if res = classify(t, av, "From: a@b.example\r\n\r\nX5O!\r\n"); res.Action != "quarantine" {
		t.Errorf("infected message action %q, want quarantine", res.Action)
	}

	// The failure policy changes in place; a dead socket now follows it.
	e.save(t, store.SettingsAreaClamAV, map[string]string{"socket": filepath.Join(filepath.Dir(clamd.path), "gone.sock"), "on_failure": "accept"})
	if res = classify(t, av, "From: a@b.example\r\n\r\nhi\r\n"); res.Action != "pass" {
		t.Errorf("unreachable clamd with accept policy: action %q, want pass", res.Action)
	}
	e.save(t, store.SettingsAreaClamAV, map[string]string{"on_failure": "quarantine"})
	if res = classify(t, av, "From: a@b.example\r\n\r\nhi\r\n"); res.Action != "quarantine" {
		t.Errorf("unreachable clamd with quarantine policy: action %q, want quarantine", res.Action)
	}

	before := clamd.scans.Load()
	e.save(t, store.SettingsAreaClamAV, map[string]string{"enabled": "false", "socket": clamd.path})
	if res = classify(t, av, "From: a@b.example\r\n\r\nhi\r\n"); res.Action != "pass" || clamd.scans.Load() != before {
		t.Errorf("scanning switched off: action %q, scans %d -> %d", res.Action, before, clamd.scans.Load())
	}
}

func TestSettingsGreylistSwitchedOnAndOffLive(t *testing.T) {
	cfg := config.Defaults()
	cfg.Server.Role = "dev"
	e := newSettingsEnv(t, cfg, nil)
	table := e.a.initGreylist(context.Background())
	t.Cleanup(func() {
		if e.a.greylistCancel != nil {
			e.a.greylistCancel()
		}
		e.a.bgWG.Wait()
	})
	if table == nil {
		t.Fatal("no greylist table on a dev node")
	}
	ip := net.ParseIP("203.0.113.9")
	if !table.Check(ip, "s@x.example", "r@y.example") {
		t.Fatal("greylisting is off by default but the first attempt was deferred")
	}
	e.save(t, store.SettingsAreaGreylisting, map[string]string{"enabled": "true", "delay": "2m"})
	if table.Check(net.ParseIP("203.0.113.77"), "s@x.example", "r@y.example") {
		t.Error("greylisting switched on but a first attempt passed")
	}
	e.save(t, store.SettingsAreaGreylisting, map[string]string{"enabled": "false"})
	if !table.Check(net.ParseIP("203.0.113.78"), "s@x.example", "r@y.example") {
		t.Error("greylisting switched off but a first attempt was deferred")
	}
}

// N goroutines classify while the applier alternates the settings. Run with
// -race: a half-built stage, a torn threshold pair or a shared mutable
// processor shows up here.
func TestSettingsRaceClassifyWhileApplying(t *testing.T) {
	clamd := startFakeClamd(t)
	cfg := config.Defaults()
	cfg.Server.Role = "dev"
	e := newSettingsEnv(t, cfg, nil)
	stage := e.antispamStage("builtin")
	av := e.app.registerAntivirus()
	rspamd := httptestRspamd(t)

	stop := make(chan struct{})
	var readers sync.WaitGroup
	var classified atomic.Int64
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				env := &bongov1.QueueEnvelope{Sender: "promo@bulk.example", Recipients: []string{"bob@example.com"}}
				res, err := stage.Process(context.Background(), env, strings.NewReader(spammyMessage))
				if err != nil || res == nil || res.Stage != "antispam" {
					t.Errorf("antispam Process = %+v, %v", res, err)
					return
				}
				th := e.a.spamThresholds.Thresholds()
				if th.High < th.Tag {
					t.Errorf("torn threshold pair %+v", th)
					return
				}
				if _, err := av.Process(context.Background(), env, strings.NewReader("hello")); err != nil {
					t.Errorf("antivirus Process: %v", err)
					return
				}
				classified.Add(1)
			}
		}()
	}

	steps := []func(i int){
		func(i int) {
			e.save(t, store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": []string{"0.3", "0.6"}[i%2], "high_threshold": "0.95"})
		},
		func(i int) {
			e.save(t, store.SettingsAreaDNSBL, map[string]string{"enabled": []string{"true", "false"}[i%2], "zones": "zen.example 0.3"})
		},
		func(i int) {
			e.save(t, store.SettingsAreaRspamd, map[string]string{"enabled": []string{"true", "false"}[i%2], "url": rspamd, "timeout": "200ms"})
		},
		func(i int) {
			e.save(t, store.SettingsAreaClamAV, map[string]string{"enabled": []string{"true", "false"}[i%2], "socket": clamd.path})
		},
		func(i int) {
			e.save(t, store.SettingsAreaAntispamBuiltin, map[string]string{"enabled": []string{"false", "true"}[i%2]})
		},
	}
	for i := range 20 {
		steps[i%len(steps)](i)
	}
	// Let the readers see the final state for a moment.
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) && classified.Load() < 16 {
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	readers.Wait()
	if classified.Load() == 0 {
		t.Fatal("no message was classified")
	}
}

// A stage swap must not rebuild the DNSBL checker (and drop its cache) when
// nothing it is built from changed: the poll applies every minute.
func TestSettingsApplyIsIdempotent(t *testing.T) {
	cfg := config.Defaults()
	e := newSettingsEnv(t, cfg, nil)
	stage := e.antispamStage("builtin").(*swapProcessor)
	e.save(t, store.SettingsAreaDNSBL, map[string]string{"enabled": "true", "zones": "zen.example 0.3"})
	first := stage.Current()
	e.app.applyNow()
	e.app.applyNow()
	if stage.Current() != first {
		t.Error("an apply with no change rebuilt the antispam processor")
	}
	e.save(t, store.SettingsAreaClamAV, map[string]string{"socket": "/run/other.sock"})
	if stage.Current() != first {
		t.Error("a ClamAV change rebuilt the antispam processor")
	}
	e.save(t, store.SettingsAreaDNSBL, map[string]string{"zones": "zen.example 0.4"})
	if stage.Current() == first {
		t.Error("a DNSBL change did not rebuild the antispam processor")
	}
}

// End to end through a real dev agent: the Raft write, the FSM hook on the
// apply path, the swapped stages and the greylisting table.
func TestRunAppliesSettingsLive(t *testing.T) {
	clamd := startFakeClamd(t)
	cfg := config.Defaults()
	isolatePorts(t, cfg)
	cfg.Server.Role = "dev"
	cfg.POP3.Enabled = false
	cfg.IMAP.Enabled = false
	cfg.SMTP.Enabled = true
	cfg.SMTP.Hostname = "mx.settings.test"

	a, err := NewAgent(cfg, testLogger())
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run returned error: %v", err)
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && !a.Ready() {
		time.Sleep(20 * time.Millisecond)
	}
	if !a.Ready() {
		t.Fatal("agent did not become ready")
	}
	if a.Settings == nil || a.SettingsStore == nil || a.settingsApp == nil || a.settingsApp.antispam == nil || a.settingsApp.av == nil || a.Greylist == nil {
		t.Fatal("Run did not wire the settings applier, its stages and the greylisting table")
	}
	stage := a.settingsApp.antispam.swap

	// A write that bypasses Save (as another node's does) reaches this node
	// through the FSM hook alone, well inside the 60 second poll.
	if err := a.SettingsStore.Put(store.SettingsAreaAntispamBuiltin, map[string]string{"threshold": "0.123", "high_threshold": "0.456"}, "other-node"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "threshold applied through the FSM hook", func() bool {
		th := a.spamThresholds.Thresholds()
		return th.Tag > 0.12 && th.Tag < 0.13 && th.High > 0.45 && th.High < 0.46
	})
	if err := a.SettingsStore.Put(store.SettingsAreaGreylisting, map[string]string{"enabled": "true"}, "other-node"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "greylisting switched on through the FSM hook", func() bool {
		return !a.Greylist.Check(net.ParseIP("198.51.100.20"), "s@x.example", "bob@settings.test")
	})
	if err := a.SettingsStore.Put(store.SettingsAreaClamAV, map[string]string{"enabled": "true", "socket": clamd.path}, "other-node"); err != nil {
		t.Fatal(err)
	}
	av := a.settingsApp.av
	waitFor(t, "ClamAV switched on through the FSM hook", func() bool { return av.Current() != nil })
	_ = classify(t, av, "From: a@b.example\r\n\r\nhello\r\n")
	if clamd.scans.Load() != 1 {
		t.Errorf("clamd scans = %d, want 1", clamd.scans.Load())
	}
	_ = stage

	// Save through the API on the same node applies at once.
	if err := a.Settings.Save(store.SettingsAreaClamAV, "admin-1", map[string]string{"enabled": "false"}, nil); err != nil {
		t.Fatal(err)
	}
	if av.Current() != nil {
		t.Error("Save did not apply on the writing node")
	}
}

// TestSettingsServiceNeverNil pins that the service is there for whoever asks
// first, so a handler wired before the pipeline is built cannot capture nil.
func TestSettingsServiceNeverNil(t *testing.T) {
	tests := []struct {
		name      string
		withStore bool
	}{
		{"node with a replicated store", true},
		{"node without a store", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{Config: config.Defaults(), logger: testLogger()}
			if tc.withStore {
				ps, err := store.NewPebbleStore(filepath.Join(t.TempDir(), "pebble"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { ps.Close() })
				a.SettingsStore = store.NewSettingsStore(ps, &settingsTestApplier{ps: ps})
			}
			if a.Settings != nil {
				t.Fatal("service set before first use")
			}
			svc := a.SettingsService()
			if svc == nil || a.Settings != svc || a.SettingsService() != svc {
				t.Fatalf("SettingsService = %p, a.Settings = %p; want one non-nil instance", svc, a.Settings)
			}
			if _, err := svc.Effective(store.SettingsAreaRspamd); err != nil {
				t.Errorf("Effective: %v", err)
			}
		})
	}
}

// TestAgentRoleHonoursBuiltinEnabled pins that the agent-role processor
// follows antispam.builtin.enabled from the file, the only source it has, and
// that a file without the key keeps the heuristic on (the struct's zero value
// is false and must never read as "off").
func TestAgentRoleHonoursBuiltinEnabled(t *testing.T) {
	ref := func() float32 {
		a := &Agent{Config: config.Defaults(), logger: testLogger()}
		return classify(t, a.buildAgentAntispamProcessor(), spammyMessage).Score
	}()
	if ref < 0.1 {
		t.Fatalf("reference score %v; the message must score with the heuristic on", ref)
	}
	tests := []struct {
		name    string
		fk      config.FileKeys
		enabled bool
		wantOn  bool
	}{
		{"file leaves the key out", nil, false, true},
		{"file turns it on", config.FileKeys{"antispam.builtin.enabled": true}, true, true},
		{"file turns it off", config.FileKeys{"antispam.builtin.enabled": true}, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.Antispam.Builtin.Enabled = tc.enabled
			a := &Agent{Config: cfg, logger: testLogger(), fileKeys: tc.fk}
			got := classify(t, a.buildAgentAntispamProcessor(), spammyMessage).Score
			if on := got == ref; on != tc.wantOn {
				t.Errorf("score %v (reference %v), want heuristic on = %v", got, ref, tc.wantOn)
			}
		})
	}
}

// fixedProcessor is a pipeline.Processor that returns one result.
type fixedProcessor struct{ action string }

func (p fixedProcessor) Name() string { return "fixed" }

func (p fixedProcessor) Process(context.Context, *bongov1.QueueEnvelope, io.Reader) (*bongov1.StageResult, error) {
	return &bongov1.StageResult{Stage: "antivirus", Action: p.action}, nil
}

// Process loads the processor once per message. One goroutine flips the stage
// between a processor and nil as fast as it can while others push messages
// through; a second load after the nil check would sometimes see nil and
// panic. Each message must get either the processor's result or the pass.
func TestSwapProcessorLoadsOncePerMessage(t *testing.T) {
	sp := newSwapProcessor("antivirus", "clamav", nil)
	fake := fixedProcessor{action: "fake"}
	const readers, calls = 4, 5000

	done := make(chan struct{})
	var swapper sync.WaitGroup
	swapper.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			sp.Swap(fake)
			sp.Swap(nil)
		}
	})

	var wg sync.WaitGroup
	var panics, got atomic.Int64
	for range readers {
		wg.Go(func() {
			for range calls {
				func() {
					defer func() {
						if r := recover(); r != nil {
							panics.Add(1)
						}
					}()
					res, err := sp.Process(context.Background(), &bongov1.QueueEnvelope{}, strings.NewReader("x"))
					if err != nil {
						t.Errorf("Process: %v", err)
						return
					}
					switch {
					case res.Action == "fake":
					case res.Action == "pass" && len(res.Reasons) == 1 && res.Reasons[0] == "antivirus_off":
					default:
						t.Errorf("unexpected result %+v", res)
						return
					}
					got.Add(1)
				}()
			}
		})
	}
	wg.Wait()
	close(done)
	swapper.Wait()
	if n := panics.Load(); n > 0 {
		t.Fatalf("%d of %d messages panicked: the processor was loaded twice", n, readers*calls)
	}
	if got.Load() != readers*calls {
		t.Errorf("results = %d, want %d", got.Load(), readers*calls)
	}
}

// attachSettings gives a reload fixture's agent a real settings store and the
// keys fk the file sets, and returns its applier.
func attachSettings(t *testing.T, f *reloadFixture, fk config.FileKeys) *settingsApplier {
	t.Helper()
	f.a.fileKeys = fk
	ps, err := store.NewPebbleStore(filepath.Join(t.TempDir(), "pebble"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	f.a.Store = ps
	ta := &settingsTestApplier{ps: ps}
	f.a.SettingsStore = store.NewSettingsStore(ps, ta)
	app := f.a.settingsApplierOnce()
	ta.notify = app.notify
	return app
}

// stripThresholds removes the builtin threshold pair from a rendered config.
func stripThresholds(body string) string {
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "threshold ") || strings.HasPrefix(trim, "high_threshold ") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// A SIGHUP moves file ownership of a hot key: adding the threshold to the
// file takes it from the store, removing it hands it back.
func TestSettingsSIGHUPMovesThresholdOwnership(t *testing.T) {
	f := newReloadFixture(t, defaultConf(), nil)
	// Start from a file that leaves the threshold pair out.
	f.writeRaw(stripThresholds(defaultConf().render(f.socket)))
	startCfg, _, fk, err := config.LoadFileWithKeys(f.file)
	if err != nil {
		t.Fatal(err)
	}
	if fk.Has("antispam.builtin.threshold") {
		t.Fatal("precondition: the stripped file still sets the threshold")
	}
	f.a.Config = startCfg
	f.a.EnableReload(f.v, f.file, false, config.Clone(startCfg))
	app := attachSettings(t, f, fk)

	stored := pipeline.SpamThresholds{Tag: 0.2, High: 0.25}
	if err := f.a.Settings.Save(store.SettingsAreaAntispamBuiltin, "admin-1", map[string]string{"threshold": "0.2", "high_threshold": "0.25"}, nil); err != nil {
		t.Fatalf("Save: %v", err)
	}
	app.applyNow()
	if got := f.a.spamThresholds.Thresholds(); got != stored {
		t.Fatalf("holder = %+v, want the stored %+v", got, stored)
	}

	// The operator adds the pair to the file: the file now wins.
	next := defaultConf()
	next.Threshold, next.High = "0.3", "0.7"
	f.write(next)
	if err := f.reload(); err != nil {
		t.Fatal(err)
	}
	if got := f.a.spamThresholds.Thresholds(); got != (pipeline.SpamThresholds{Tag: 0.3, High: 0.7}) {
		t.Errorf("after adding the keys holder = %+v, want the file's {0.3 0.7}", got)
	}
	app.applyNow()
	if got := f.a.spamThresholds.Thresholds(); got != (pipeline.SpamThresholds{Tag: 0.3, High: 0.7}) {
		t.Errorf("after a later apply holder = %+v, the stored value took the key back", got)
	}

	// The operator removes it again: the stored value wins once more.
	f.writeRaw(stripThresholds(next.render(f.socket)))
	if err := f.reload(); err != nil {
		t.Fatal(err)
	}
	if got := f.a.spamThresholds.Thresholds(); got != stored {
		t.Errorf("after removing the keys holder = %+v, want the stored %+v", got, stored)
	}
}

// A SIGHUP hands the applier only the hot keys. A restart-class value it
// builds stages from (the rspamd url) keeps its startup value, and so does
// the file ownership of every key outside the hot set.
func TestSettingsSIGHUPMovesOnlyHotKeys(t *testing.T) {
	f := newReloadFixture(t, defaultConf(), nil)
	startCfg, _, fk, err := config.LoadFileWithKeys(f.file)
	if err != nil {
		t.Fatal(err)
	}
	app := attachSettings(t, f, fk)
	cfg0, fk0 := app.baseSnapshot()
	startURL := cfg0.Antispam.Rspamd.URL
	if startURL != startCfg.Antispam.Rspamd.URL || !fk0.Has("antivirus.clamav.socket") || fk0.Has("smtp.greylisting.enabled") {
		t.Fatalf("precondition: unexpected startup base (url %q, keys %v)", startURL, fk0)
	}

	next := defaultConf()
	next.Threshold, next.High = "0.3", "0.7"
	body := next.render(f.socket)
	// A restart-class change the applier reads, a key added and a key removed.
	edits := []struct{ old, new string }{
		{`url     = "http://localhost:11333"`, `url     = "http://rspamd.changed.example:11333"`},
		{"  relay {\n", "  greylisting {\n    enabled = true\n  }\n\n  relay {\n"},
		{"    socket     = \"" + f.socket + "\"\n", ""},
	}
	for _, e := range edits {
		if !strings.Contains(body, e.old) {
			t.Fatalf("config template lacks %q", e.old)
		}
		body = strings.Replace(body, e.old, e.new, 1)
	}
	f.writeRaw(body)
	if err := f.reload(); err != nil {
		t.Fatal(err)
	}
	if got := f.a.spamThresholds.Thresholds(); got != (pipeline.SpamThresholds{Tag: 0.3, High: 0.7}) {
		t.Fatalf("hot threshold not applied: %+v", got)
	}

	cfg1, fk1 := app.baseSnapshot()
	if cfg1.Antispam.Rspamd.URL != startURL {
		t.Errorf("rspamd url in the applier base = %q, want the startup %q", cfg1.Antispam.Rspamd.URL, startURL)
	}
	if cfg1.Antivirus.ClamAV.Socket != cfg0.Antivirus.ClamAV.Socket {
		t.Errorf("clamav socket in the applier base = %q, want the startup %q", cfg1.Antivirus.ClamAV.Socket, cfg0.Antivirus.ClamAV.Socket)
	}
	if cfg1.SMTP.Greylisting != nil {
		t.Errorf("greylisting block reached the applier base: %+v", cfg1.SMTP.Greylisting)
	}
	if fk1.Has("smtp.greylisting.enabled") {
		t.Error("a key the reloaded file added outside the hot set became file-owned")
	}
	if !fk1.Has("antivirus.clamav.socket") {
		t.Error("a key the reloaded file removed outside the hot set lost its file ownership")
	}
	if !fk1.Has("antispam.builtin.threshold") || !fk1.Has("antispam.builtin.high_threshold") {
		t.Error("the hot threshold keys are no longer file-owned")
	}
}
