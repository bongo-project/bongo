package agent

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/greylist"
	"github.com/bongo-project/bongo/internal/pipeline"
	pipelineantivirus "github.com/bongo-project/bongo/internal/pipeline/antivirus"
	"github.com/bongo-project/bongo/internal/settings"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// settingsPollInterval is the backstop poll. The FSM hook announces a change
// on every node, but a snapshot restore replaces Pebble without calling Apply,
// so the poll is what catches that.
const settingsPollInterval = time.Minute

// swapProcessor is a pipeline stage whose processor can be replaced while
// messages flow. Process loads the current processor once and uses that one
// for the whole message. A nil processor passes the message through.
type swapProcessor struct {
	name    string
	backend string
	p       atomic.Pointer[swapBox]
}

type swapBox struct{ proc pipeline.Processor }

func newSwapProcessor(name, backend string, initial pipeline.Processor) *swapProcessor {
	s := &swapProcessor{name: name, backend: backend}
	s.Swap(initial)
	return s
}

// Swap publishes proc (nil means pass through) for later messages.
func (s *swapProcessor) Swap(proc pipeline.Processor) { s.p.Store(&swapBox{proc: proc}) }

// Current returns the processor now in use, or nil when the stage passes.
func (s *swapProcessor) Current() pipeline.Processor { return s.p.Load().proc }

// Name implements pipeline.Processor with a stable stage name.
func (s *swapProcessor) Name() string { return s.name }

// Process implements pipeline.Processor.
//
// With no processor it still returns a pass result, so the runner sets the
// stage's checked flag (MsgFlagVirusChecked for the antivirus stage) even
// though nothing was scanned. That is accepted: the flag only stops the same
// envelope running the stage again, on crash replay or on release from a
// quarantine that a later stage (the attachment policy) imposed; antispam
// runs first, so a message it quarantines has not reached this stage yet.
// Such a message is delivered unscanned, exactly as it would have been had it
// never stopped, and "rescan" clears the flag. Returning no result instead
// would need a runner contract where a nil result silently skips a stage,
// which would also hide a real stage's bug.
func (s *swapProcessor) Process(ctx context.Context, env *bongov1.QueueEnvelope, msg io.Reader) (*bongov1.StageResult, error) {
	box := s.p.Load()
	if box.proc == nil {
		return &bongov1.StageResult{
			Stage:       s.name,
			Backend:     s.backend,
			Action:      "pass",
			Reasons:     []string{s.name + "_off"},
			ProcessedAt: time.Now().Unix(),
		}, nil
	}
	return box.proc.Process(ctx, env, msg)
}

// baseState is the running configuration the applier merges stored settings
// onto, with the keys its file set. It is replaced whole (never mutated), so a
// reader holding one sees a consistent pair.
type baseState struct {
	cfg *config.Config
	fk  config.FileKeys
}

// settingsApplier turns the effective settings into running behaviour on this
// node. It is the only writer of the spam threshold holder, the ClamAV
// policy, the greylisting timings and the swappable stages, so a SIGHUP and a
// stored value can never fight over them. Applies are serialised by mu;
// processors are built inside it but published by atomic swap, so messages
// are never blocked and never see a half-built stage.
type settingsApplier struct {
	a    *Agent
	svc  *settings.Service
	base atomic.Pointer[baseState]

	mu sync.Mutex
	// registered consumers; set during pipeline construction.
	antispam *antispamConsumer
	av       *swapProcessor
	avBuilt  string // fingerprint of the last built antivirus processor
	table    *greylist.Table

	trigger chan struct{}
}

type antispamConsumer struct {
	swap  *swapProcessor
	build func(eff *config.Config, choice antispamChoice) pipeline.Processor
	fp    string
}

// settingsApplier returns the agent's applier, creating it on first use from
// the startup configuration. It is first used on the single startup
// goroutine (or by a test), before anything else can reach it.
func (a *Agent) settingsApplierOnce() *settingsApplier {
	a.settingsOnce.Do(func() {
		sa := &settingsApplier{a: a, trigger: make(chan struct{}, 1)}
		fk := a.fileKeys
		if fk == nil {
			fk = config.FileKeys{}
		}
		sa.base.Store(&baseState{cfg: config.Clone(a.Config), fk: maps_clone(fk)})
		var backend settings.Backend
		if a.SettingsStore != nil {
			backend = a.SettingsStore
		} else {
			backend = noSettingsBackend{}
		}
		sa.svc = settings.NewService(backend, sa.baseSnapshot, a.logger)
		sa.svc.SetCheck(sa.check)
		sa.svc.SetSaved(sa.applyNow)
		a.settingsApp = sa
		a.Settings = sa.svc
	})
	return a.settingsApp
}

// SettingsService returns the web-editable settings service, creating it on
// first use, so a caller wiring a handler never sees nil whatever the order.
func (a *Agent) SettingsService() *settings.Service { return a.settingsApplierOnce().svc }

func maps_clone(m config.FileKeys) config.FileKeys {
	out := make(config.FileKeys, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// SetFileKeys records which keys the configuration file set. Call it before
// Run; the settings never override those keys.
func (a *Agent) SetFileKeys(fk config.FileKeys) { a.fileKeys = fk }

// FileKeys returns the keys recorded by SetFileKeys.
func (a *Agent) FileKeys() config.FileKeys { return a.fileKeys }

func (s *settingsApplier) baseSnapshot() (*config.Config, config.FileKeys) {
	b := s.base.Load()
	return b.cfg, b.fk
}

// noSettingsBackend is the backend of a node with no Pebble store (edge and
// agent roles): nothing is stored, every record is absent and saving fails.
type noSettingsBackend struct{}

func (noSettingsBackend) Get(string) (*store.SettingsRecord, error) { return nil, nil }
func (noSettingsBackend) Put(string, map[string]string, string) error {
	return fmt.Errorf("settings: this node has no replicated store")
}
func (noSettingsBackend) Lock()   {}
func (noSettingsBackend) Unlock() {}

// check refuses a merged area the running pipeline cannot honour. Today that
// is the ClamAV switch when the file configured the pipeline stages and left
// the antivirus stage out or disabled: the setting would do nothing.
func (s *settingsApplier) check(area string, merged map[string]string) *settings.FieldError {
	if area != store.SettingsAreaClamAV || merged["enabled"] != "true" {
		return nil
	}
	cfg, fk := s.baseSnapshot()
	if !fk.Has("pipeline.stage") {
		return nil
	}
	for _, st := range cfg.Pipeline.Stages {
		if st.Name == "antivirus" && st.Enabled {
			return nil
		}
	}
	return &settings.FieldError{Area: area, Field: "enabled", Code: settings.CodeStageDisabledInCfg}
}

// fileSetsStages reports whether the configuration file lists pipeline stages.
func (s *settingsApplier) fileSetsStages() bool {
	_, fk := s.baseSnapshot()
	return fk.Has("pipeline.stage")
}

// notify asks the apply loop to run. It never blocks, so the FSM can call it.
func (s *settingsApplier) notify() {
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// resolve reads the stored records and merges them onto the current base.
func (s *settingsApplier) resolve() *settings.Resolved {
	cfg, fk := s.baseSnapshot()
	var get settings.Getter
	if s.a.SettingsStore != nil {
		get = s.a.SettingsStore.Get
	}
	return settings.Resolve(cfg, fk, get, s.a.logger)
}

// applyNow re-reads and applies everything.
func (s *settingsApplier) applyNow() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyLocked()
}

// run applies on every trigger and on the poll until ctx ends.
func (s *settingsApplier) run(ctx context.Context) {
	t := time.NewTicker(settingsPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.trigger:
		case <-t.C:
		}
		s.applyNow()
	}
}

// applyHot hands the applier the hot configuration keys a SIGHUP changed, and
// the keys the new file set, then applies. Only the keys named in hot move;
// restart-class keys keep their startup value, as they always did.
func (s *settingsApplier) applyHot(merged *config.Config, fk config.FileKeys, hot map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.base.Load()
	next := &baseState{cfg: config.Clone(cur.cfg), fk: maps_clone(cur.fk)}
	for k := range hot {
		next.fk[k] = fk.Has(k)
	}
	if hot["antispam.builtin.threshold"] || hot["antispam.builtin.high_threshold"] {
		next.cfg.Antispam.Builtin.Threshold = merged.Antispam.Builtin.Threshold
		next.cfg.Antispam.Builtin.HighThreshold = merged.Antispam.Builtin.HighThreshold
	}
	if hot["antivirus.clamav.on_failure"] {
		next.cfg.Antivirus.ClamAV.OnFailure = merged.Antivirus.ClamAV.OnFailure
	}
	s.base.Store(next)
	s.applyLocked()
}

// applyLocked computes the effective settings and publishes them. mu is held.
func (s *settingsApplier) applyLocked() {
	r := s.resolve()
	cfg, _ := s.baseSnapshot()
	eff := r.Apply(cfg)
	log := s.a.logger

	// Thresholds: one atomic pair.
	if h := s.a.spamThresholds; h != nil {
		b := eff.Antispam.Builtin
		if err := h.Store(pipeline.SpamThresholds{Tag: b.SpamThreshold(), High: b.SpamHighThreshold()}); err != nil {
			log.Error("settings: applying spam thresholds", "error", err)
		}
	}

	// Greylisting timings and switch.
	if s.table != nil {
		enabled, d, w, l := r.GreylistTimings()
		s.table.SetSettings(greylist.Settings{Enabled: enabled, Delay: d, RetryWindow: w, PassLifetime: l})
	}

	// Antispam stage: rebuilt only when something it is built from changed, so
	// the one-minute poll does not drop the DNSBL cache.
	if c := s.antispam; c != nil {
		fp := r.Fingerprint(store.SettingsAreaAntispamBuiltin+".enabled", store.SettingsAreaRspamd, store.SettingsAreaSpamAssassin, store.SettingsAreaDNSBL)
		if fp != c.fp {
			choice := antispamChoice{
				heuristicOff: !r.Bool(store.SettingsAreaAntispamBuiltin, "enabled"),
				rspamdStored: r.FromStore(store.SettingsAreaRspamd, "enabled"),
				saStored:     r.FromStore(store.SettingsAreaSpamAssassin, "enabled"),
			}
			c.swap.Swap(c.build(eff, choice))
			c.fp = fp
			log.Info("settings: antispam stage rebuilt")
		}
	}

	// ClamAV: the failure policy is applied in place to every running
	// processor; a new socket or the switch rebuilds the processor.
	policy := pipelineantivirus.OnFailure(eff.Antivirus.ClamAV.FailurePolicy())
	_, clams := s.a.reloadConsumers()
	for _, c := range clams {
		if err := c.SetOnFailure(policy); err != nil {
			log.Error("settings: applying antivirus on_failure", "error", err)
		}
	}
	if s.av != nil {
		fp := r.Fingerprint(store.SettingsAreaClamAV)
		if fp != s.avBuilt {
			var proc pipeline.Processor
			if eff.Antivirus.ClamAV.Enabled {
				if p := buildAntivirusProcessor(eff, "clamav", log); p != nil {
					proc = p
					s.a.replaceClamAV(p)
				}
			} else {
				s.a.replaceClamAV(nil)
				if s.fileSetsStages() {
					log.Error("antivirus stage is enabled but antivirus.clamav.enabled is false; NO SCANNING will happen — enable clamav or disable the stage")
				}
			}
			s.av.Swap(proc)
			s.avBuilt = fp
			log.Info("settings: antivirus stage rebuilt", "enabled", eff.Antivirus.ClamAV.Enabled)
		}
	}
}

// registerAntispam wires the antispam stage and builds its first processor
// from the effective settings. It returns the stage to put in the pipeline.
func (s *settingsApplier) registerAntispam(build func(eff *config.Config, choice antispamChoice) pipeline.Processor) pipeline.Processor {
	s.mu.Lock()
	defer s.mu.Unlock()
	swap := newSwapProcessor("antispam", "builtin", nil)
	s.antispam = &antispamConsumer{swap: swap, build: build}
	s.applyLocked()
	if swap.Current() == nil {
		// Unreachable (applyLocked builds on the first call); never leave the
		// stage passing mail unscored.
		swap.Swap(build(config.Clone(s.base.Load().cfg), antispamChoice{}))
	}
	return swap
}

// registerAntivirus wires the antivirus stage and builds its first processor.
func (s *settingsApplier) registerAntivirus() pipeline.Processor {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.av = newSwapProcessor("antivirus", "clamav", nil)
	s.applyLocked()
	return s.av
}

// attachGreylist gives the applier the table whose timings it owns.
func (s *settingsApplier) attachGreylist(t *greylist.Table) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.table = t
	s.applyLocked()
}

// replaceClamAV makes p the one registered ClamAV processor (nil: none).
func (a *Agent) replaceClamAV(p pipeline.Processor) {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()
	a.clamavProcs = nil
	if cp, ok := p.(*pipelineantivirus.ClamAVProcessor); ok && cp != nil {
		a.clamavProcs = append(a.clamavProcs, cp)
	}
}

// startSettings wires the live-apply triggers: the FSM hook on every node and
// the poll. Nodes with no replicated store keep the configuration file's
// values and say so once.
func (a *Agent) startSettings(ctx context.Context) {
	s := a.settingsApplierOnce()
	if a.SettingsStore == nil || a.Raft == nil {
		a.logger.Info("settings: no replicated store on this node, using the configuration file", "role", a.Config.Server.Role)
		return
	}
	a.Raft.FSM.SetSettingsNotifier(s.notify)
	runCtx, cancel := context.WithCancel(ctx)
	a.settingsCancel = cancel
	a.goWorker("settings-apply", func() { s.run(runCtx) })
	s.applyNow()
}
