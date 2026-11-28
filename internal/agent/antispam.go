package agent

import (
	"fmt"
	"log/slog"

	"github.com/bongo-project/bongo/internal/antispam"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/dnsbl"
	"github.com/bongo-project/bongo/internal/mail"
	"github.com/bongo-project/bongo/internal/pipeline"
	pipelineantispam "github.com/bongo-project/bongo/internal/pipeline/antispam"
)

// buildAntispamProcessor constructs the antispam pipeline stage processor for
// the given backend selection ("builtin", "rspamd", "spamassassin", or "" —
// treated the same as "builtin").
//
// The builtin processor is built identically for every branch — same option
// order, same dev-mode DMARC skip, same resolver wiring — before the switch
// decides what is composed with it, because the builtin is not just a scorer:
// it is where DMARC evaluation happens (applyDMARC), where the Bayes blend
// happens, and where the Trusted flag is honoured. An external backend never
// replaces it outright — doing so would silently drop all three. Externals are
// composed via CompositeProcessor, which degrades to the builtin verdict
// whenever the external is unreachable or erroring and never returns a verdict
// weaker than the builtin's own (see composite.go). Externals run for Trusted
// mail too: trust removes origin authentication, never content filtering.
//
// For backend ""/"builtin" the bare *BuiltinProcessor is returned rather than a
// composite with zero externals, which would add a full-message buffer copy per
// message on the deployed (default) path for no behavioural change.
//
// Precedence between stage.Backend and a backend block's own Enabled flag:
// enabled = false WINS and the builtin alone is used. An operator switching a
// scanner off — typically in a hurry, because it is misbehaving — must get the
// behaviour the flag plainly promises rather than a warning and a still-running
// scanner. The mismatch is logged either way so the stale stage.Backend value
// gets noticed and tidied.
func buildAntispamProcessor(
	cfg *config.Config,
	backend string,
	scorer *antispam.Scorer,
	bayesFilter *antispam.BayesFilter,
	resolver pipelineantispam.RecipientResolver,
	logger *slog.Logger,
	thresholds *pipeline.SpamThresholdHolder,
	extra ...pipelineantispam.Option,
) pipeline.Processor {
	return buildAntispamProcessorWith(cfg, backend, antispamChoice{}, scorer, bayesFilter, resolver, logger, thresholds, extra...)
}

// antispamChoice carries what the web-editable settings add to the stage
// builder. The zero value is the behaviour of a configuration file alone.
type antispamChoice struct {
	// heuristicOff stops the built-in heuristic score being counted
	// (antispam.builtin.enabled false). DMARC, DNSBL, Bayes and the Trusted
	// rule still run.
	heuristicOff bool
	// rspamdStored and saStored say the scanner's enabled flag came from the
	// stored settings. Such a scanner runs even when stage.backend names the
	// builtin: switching it on in the web admin is the operator's choice, and
	// the stage backend in the file predates it. A scanner whose flag the
	// file set runs only when stage.backend names it, as before.
	rspamdStored bool
	saStored     bool
}

// buildAntispamProcessorWith is buildAntispamProcessor with the choices the
// settings applier adds. Externals are composed with the builtin; both may be
// present, and the composite uses the first that is available.
func buildAntispamProcessorWith(
	cfg *config.Config,
	backend string,
	choice antispamChoice,
	scorer *antispam.Scorer,
	bayesFilter *antispam.BayesFilter,
	resolver pipelineantispam.RecipientResolver,
	logger *slog.Logger,
	thresholds *pipeline.SpamThresholdHolder,
	extra ...pipelineantispam.Option,
) pipeline.Processor {
	builtinCfg := cfg.Antispam.Builtin
	antispamOpts := []pipelineantispam.Option{
		pipelineantispam.WithBayes(bayesFilter),
		pipelineantispam.WithThreshold(builtinCfg.SpamThreshold()),
		pipelineantispam.WithHighThreshold(builtinCfg.SpamHighThreshold()),
		pipelineantispam.WithLogger(logger),
	}
	if choice.heuristicOff {
		antispamOpts = append(antispamOpts, pipelineantispam.WithHeuristicScoring(false))
	}
	// The shared holder, when given, supersedes the fixed values above.
	if thresholds != nil {
		antispamOpts = append(antispamOpts, pipelineantispam.WithThresholdSource(thresholds))
	}
	// DMARC is skipped in dev mode: it does live DNS lookups and would
	// quarantine local test mail sent from real DMARC-reject domains
	// (e.g. example.com). Production roles evaluate and enforce it.
	if cfg.Antispam.DMARCEnabled() && cfg.Server.Role != "dev" {
		antispamOpts = append(antispamOpts, pipelineantispam.WithDMARC(mail.NewDMARCEvaluator(), cfg.Antispam.DMARCEnforce()))
	}
	if opt := dnsblOption(cfg, logger); opt != nil {
		antispamOpts = append(antispamOpts, opt)
	}
	antispamOpts = append(antispamOpts, extra...)
	builtin := pipelineantispam.NewBuiltinProcessor(scorer, antispamOpts...)
	builtin.SetResolver(resolver)

	switch backend {
	case "", "builtin", "rspamd", "spamassassin":
	default:
		// Config validation (knownBackends) should have already rejected an
		// unknown backend, but keep this fallback as defence in depth in case
		// Validate() was bypassed. Fail safe: never drop mail because
		// of a bad config value, fall back to the builtin.
		logger.Warn("pipeline: unknown antispam backend, falling back to builtin", "backend", backend)
		return builtin
	}

	var rspamdProc *pipelineantispam.RspamdProcessor
	switch {
	case cfg.Antispam.Rspamd.Enabled && (backend == "rspamd" || choice.rspamdStored):
		rc := cfg.Antispam.Rspamd
		ropts := []pipelineantispam.RspamdOption{
			pipelineantispam.WithRspamdURL(rc.RspamdURL()),
			pipelineantispam.WithRspamdTimeout(rc.RspamdTimeout()),
			pipelineantispam.WithRspamdLogger(logger),
		}
		if rc.Password != "" {
			ropts = append(ropts, pipelineantispam.WithRspamdHeaders(map[string]string{"Password": rc.Password}))
		}
		rspamdProc = pipelineantispam.NewRspamdProcessor(ropts...)
	case backend == "rspamd":
		logger.Warn("pipeline: antispam stage backend is \"rspamd\" but antispam.rspamd.enabled is false; using the builtin scorer only (enabled=false wins). Clear the stage backend or set enabled=true.")
	}

	var saProc *pipelineantispam.SpamAssassinProcessor
	sa := cfg.Antispam.SpamAssassin
	switch {
	case sa.SAEnabled() && (backend == "spamassassin" || choice.saStored):
		saProc = pipelineantispam.NewSpamAssassinProcessor(
			pipelineantispam.WithSAHost(sa.SAHost()),
			pipelineantispam.WithSAPort(sa.SAPort()),
			pipelineantispam.WithSATimeout(sa.SATimeout()),
			pipelineantispam.WithSAThreshold(float32(sa.SAThreshold())),
			pipelineantispam.WithSALogger(logger),
		)
	case backend == "spamassassin":
		logger.Warn("pipeline: antispam stage backend is \"spamassassin\" but antispam.spamassassin.enabled is false; using the builtin scorer only (enabled=false wins). Clear the stage backend or set enabled=true.")
	}

	switch {
	case rspamdProc != nil && saProc != nil:
		return pipelineantispam.NewCompositeProcessorFor(builtin, logger, rspamdProc, saProc)
	case rspamdProc != nil:
		return pipelineantispam.NewCompositeProcessorFor(builtin, logger, rspamdProc)
	case saProc != nil:
		return pipelineantispam.NewCompositeProcessorFor(builtin, logger, saProc)
	}
	// No externals: the bare builtin, not a composite with zero externals,
	// which would copy every message into a buffer for nothing.
	return builtin
}

// dnsblOption builds the pipelineantispam.WithDNSBL option from cfg, or returns
// nil when DNSBL is disabled or has no zones configured. It is shared by both
// places that construct a *BuiltinProcessor — buildAntispamProcessor above for
// server-role pipeline stages, and the agent-role builder below — so the two
// can never independently drift on DNSBL wiring: the agent-role path hand-rolls
// its own option slice (no Bayes filter, deliberately, since agent mode has no
// local per-user store) and would otherwise silently end up with no DNSBL at
// all, the same class of divergence the antivirus comment beside it warns about.
//
// The length guard on the zone list matters on its own, independent of
// DNSBLEnabled: DNSBLConfig.Validate runs from internal/agent.Run, separately from
// cfg.Validate() (which serve also runs at startup),
// and this function has non-validating callers (unit tests constructing a
// *config.Config by hand). An enabled=true block with zero zones would
// otherwise construct a checker that can never list anything — harmless, but
// pure waste on every message.
//
// The checker is constructed exactly once per call and each call site calls this
// exactly once at startup, so the checker (and its per-IP cache) is shared for
// the life of the process, never rebuilt per message.
func dnsblOption(cfg *config.Config, logger *slog.Logger) pipelineantispam.Option {
	if !cfg.Antispam.DNSBLEnabled() {
		return nil
	}
	zones := cfg.Antispam.DNSBLZones()
	if len(zones) == 0 {
		return nil
	}
	weights := make(map[string]float64, len(zones))
	names := make([]string, 0, len(zones))
	for _, z := range zones {
		weights[z.Name] = z.Weight
		names = append(names, z.Name)
	}
	checker := dnsbl.NewChecker(names, cfg.Antispam.DNSBLTimeout(), cfg.Antispam.DNSBLCacheTTL(), logger)
	return pipelineantispam.WithDNSBL(checker, weights)
}

// buildAgentAntispamProcessor constructs the antispam processor for an
// agent-role node (startProcessorAgent's "antispam" case). It is a named
// method rather than an inline switch case so the DNSBL wiring can be tested
// on its own, without starting the gRPC listener and registration that
// startProcessorAgent performs.
//
// It deliberately differs from buildAntispamProcessor: an agent node has no
// local Pebble store or Raft, so the Bayes filter (which needs per-user
// trained data) is unavailable and the heuristic scorer runs standalone
// without blending. DNSBL goes through the same dnsblOption helper both
// sites share, so the two cannot drift in how the option is built.
//
// An agent has no store, so it cannot check who an authenticated user may send
// as. It therefore wires a deny-all SenderAuthorizer: an envelope carrying
// Trusted and AuthUserId runs DMARC instead of keeping the bypass, and the
// verdict is recorded as trusted_from_unauthorised. A Trusted envelope with no
// AuthUserId (a trusted network) still bypasses, as it does on the server; the
// agent cannot verify that flag either (the deposit channel strips it today),
// so widening this is a decision for whoever wires AgentServer.DispatchOrLocal.
func (a *Agent) buildAgentAntispamProcessor() pipeline.Processor {
	builtin := a.Config.Antispam.Builtin
	opts := []pipelineantispam.Option{
		pipelineantispam.WithThreshold(builtin.SpamThreshold()),
		pipelineantispam.WithHighThreshold(builtin.SpamHighThreshold()),
		pipelineantispam.WithLogger(a.logger),
	}
	if thresholds := a.spamThresholdHolder(); thresholds != nil {
		opts = append(opts, pipelineantispam.WithThresholdSource(thresholds))
	}
	if a.Config.Antispam.DMARCEnabled() && a.Config.Server.Role != "dev" {
		eval := a.dmarcEvaluator
		if eval == nil {
			eval = mail.NewDMARCEvaluator()
		}
		opts = append(opts, pipelineantispam.WithDMARC(eval, a.Config.Antispam.DMARCEnforce()))
	}
	// Agent-role envelopes do carry SourceIp (see
	// internal/smtp/agent_delivery.go), so DNSBL is wired here too.
	if opt := dnsblOption(a.Config, a.logger); opt != nil {
		opts = append(opts, opt)
	}
	opts = append(opts, pipelineantispam.WithSenderAuthorizer(denyAllAuthorizer{}))
	// An agent has no settings store, so only the file can switch the
	// heuristic off; a file that does not set the key leaves it on.
	if a.fileKeys.Has("antispam.builtin.enabled") && !builtin.Enabled {
		opts = append(opts, pipelineantispam.WithHeuristicScoring(false))
	}
	return pipelineantispam.NewBuiltinProcessor(antispam.NewScorer(), opts...)
}

// denyAllAuthorizer is the agent's SenderAuthorizer: with no store there is no
// way to grant any user any From address, so none is granted.
type denyAllAuthorizer struct{}

func (denyAllAuthorizer) CanSendAs(string, string) (bool, error) { return false, nil }

// newSpamThresholdHolder builds the process-wide holder from config. The
// accessors clamp, so a valid pair always results; the error path guards
// future changes to either side.
func newSpamThresholdHolder(cfg *config.Config) (*pipeline.SpamThresholdHolder, error) {
	b := cfg.Antispam.Builtin
	h, err := pipeline.NewSpamThresholdHolder(pipeline.SpamThresholds{
		Tag:  b.SpamThreshold(),
		High: b.SpamHighThreshold(),
	})
	if err != nil {
		return nil, fmt.Errorf("antispam thresholds: %w", err)
	}
	return h, nil
}

// spamThresholdHolder returns the one per-process holder, creating it on
// first use. Called only during single-goroutine startup.
func (a *Agent) spamThresholdHolder() *pipeline.SpamThresholdHolder {
	if a.spamThresholds == nil {
		h, err := newSpamThresholdHolder(a.Config)
		if err != nil {
			// Unreachable: config accessors always yield a valid pair.
			a.logger.Error("antispam: threshold holder", "error", err)
			return nil
		}
		a.spamThresholds = h
	}
	return a.spamThresholds
}

// spamTagThreshold is the current antispam tag threshold, read on every call
// so a reload shows. It is 0 (the web handlers then use their default) when no
// holder exists. The unsubscribe gate uses it to refuse spam-tagged mail.
func (a *Agent) spamTagThreshold() float64 {
	if a.spamThresholds == nil {
		return 0
	}
	return float64(a.spamThresholds.Thresholds().Tag)
}
