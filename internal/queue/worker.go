package queue

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bongo-project/bongo/internal/mail"
	"github.com/bongo-project/bongo/internal/observability"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	defaultPollInterval = 5 * time.Second
	batchSize           = 100

	defaultMaxLifetime      = 5 * 24 * time.Hour
	defaultMaxRetryInterval = time.Hour
	defaultConcurrency      = 5
	defaultDelayWarning     = 4 * time.Hour
	maxConcurrency          = 64

	// deliveryTimeout bounds one attempt for one message, every recipient domain
	// and mail server included. What is left is tried again later.
	deliveryTimeout = 30 * time.Minute
	// shutdownGrace is how long deliveries may go on after a stop was asked for.
	// Cutting one off after its last byte would send that message twice.
	shutdownGrace = 10 * time.Second
)

// LeaderChecker returns whether this node is the Raft leader.
type LeaderChecker interface {
	IsLeader() bool
}

// Worker processes the outbound message queue.
type Worker struct {
	store    *QueueStore
	relay    messageRelay
	registry *mail.DKIMRegistry
	leader   LeaderChecker
	bouncer  *mail.BounceGenerator
	blobs    *store.BlobStore
	logger   *slog.Logger

	pollInterval     time.Duration
	maxLifetime      time.Duration
	maxRetryInterval time.Duration
	concurrency      int
	delayWarning     time.Duration
	now              func() time.Time
}

// Option is a functional option for Worker.
type Option func(*Worker)

// WithPollInterval sets how often the worker polls the queue for ready
// messages. Non-positive values are ignored (the default is retained).
func WithPollInterval(d time.Duration) Option {
	return func(w *Worker) {
		if d > 0 {
			w.pollInterval = d
		}
	}
}

// WithMaxLifetime sets how long a message may stay queued, from created_at,
// before it is bounced. Non-positive values are ignored.
func WithMaxLifetime(d time.Duration) Option {
	return func(w *Worker) {
		if d > 0 {
			w.maxLifetime = d
		}
	}
}

// WithMaxRetryInterval caps the doubling retry delay. Non-positive values are
// ignored.
func WithMaxRetryInterval(d time.Duration) Option {
	return func(w *Worker) {
		if d > 0 {
			w.maxRetryInterval = d
		}
	}
}

// WithDelayWarningAfter sets how long a message may stay queued, from
// created_at, before a recipient that asked for NOTIFY=DELAY gets one delay
// report. Non-positive values are ignored. A value at or above the lifetime
// means no delay report is ever sent.
func WithDelayWarningAfter(d time.Duration) Option {
	return func(w *Worker) {
		if d > 0 {
			w.delayWarning = d
		}
	}
}

// WithConcurrency sets the number of simultaneous deliveries. Values outside
// 1 to 64 are ignored.
func WithConcurrency(n int) Option {
	return func(w *Worker) {
		if n >= 1 && n <= maxConcurrency {
			w.concurrency = n
		}
	}
}

// NewWorker creates a new queue worker. registry may be nil, in which case
// all messages are sent unsigned.
// messageRelay is the delivery surface the worker needs, declared here at the
// consumer rather than in internal/smtp, per the repo's interface convention.
// *smtp.Relay satisfies it.
//
// It also makes the mixed-outcome path testable. Deliver can return permanent
// failures AND a non-nil error in the same call, and the handling of that
// combination is the difference between one bounce per dead address and one per
// delivery attempt.
type messageRelay interface {
	Deliver(ctx context.Context, from string, recipients []string, rawMsg []byte) (permanentFails []string, err error)
}

// partialDelivery is the error of an attempt that reached some recipients. They
// must not be sent the message again. *smtp.PartialError satisfies it.
type partialDelivery interface {
	error
	DeliveredRecipients() []string
}

// dsnRelay is the optional richer surface of the relay: it passes the
// message's DSN parameters to the remote and reports the recipients that asked
// for a success notice but went to a remote that cannot send one. The worker
// uses it when the relay offers it and falls back to Deliver otherwise, so
// test relays implementing only messageRelay keep working. *smtp.Relay
// satisfies both.
type dsnRelay interface {
	DeliverOutbound(ctx context.Context, msg *bongov1.OutboundMessage, rawMsg []byte) (permanentFails, relayedNoDSN []string, err error)
}

func NewWorker(
	queueStore *QueueStore,
	relay messageRelay,
	registry *mail.DKIMRegistry,
	leader LeaderChecker,
	bouncer *mail.BounceGenerator,
	blobs *store.BlobStore,
	logger *slog.Logger,
	opts ...Option,
) *Worker {
	w := &Worker{
		store:        queueStore,
		relay:        relay,
		registry:     registry,
		leader:       leader,
		bouncer:      bouncer,
		blobs:        blobs,
		logger:       logger,
		pollInterval: defaultPollInterval,

		maxLifetime:      defaultMaxLifetime,
		maxRetryInterval: defaultMaxRetryInterval,
		concurrency:      defaultConcurrency,
		delayWarning:     defaultDelayWarning,
		now:              time.Now,
	}
	for _, o := range opts {
		o(w)
	}
	return w
}

// Run starts the queue worker loop. Blocks until ctx is cancelled and the
// deliveries in progress have ended, which they get shutdownGrace for.
//
// Deliveries are independent of each other: a slow one keeps its own slot and
// nothing else, so new messages are started while older ones still run.
func (w *Worker) Run(ctx context.Context) {
	w.logger.Info("queue worker started")
	defer w.logger.Info("queue worker stopped")

	deliveries, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(shutdownGrace, cancel) })()

	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	d := newDispatcher(w)
	defer d.wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.refresh()
		case <-d.done:
		}
		if ctx.Err() == nil {
			d.start(deliveries)
		}
	}
}

// dispatcher starts deliveries while there are free slots. Its methods are
// called from one goroutine only; the deliveries report back through done.
type dispatcher struct {
	w       *Worker
	ready   []*bongov1.OutboundMessage // read from the store, not started yet
	running map[string]bool            // message ids
	load    map[string]int             // deliveries running, by sender and by recipient domain
	done    chan struct{}

	mu       sync.Mutex
	finished []delivery
	wg       sync.WaitGroup
}

// delivery is a slot in use: the message and what it counts against.
type delivery struct {
	id   string
	keys []string
}

func newDispatcher(w *Worker) *dispatcher {
	return &dispatcher{w: w, running: map[string]bool{}, load: map[string]int{}, done: make(chan struct{}, 1)}
}

// share is how many slots one sender, or one recipient domain, may hold. The
// rest stays free for others however slow those deliveries are.
func (d *dispatcher) share() int { return (d.w.concurrency + 1) / 2 }

// loadKeys returns what a message counts against: its sender and the domains it
// goes to. The addresses are kept apart from the reports the server sends, which
// have no sender and count as one.
func loadKeys(msg *bongov1.OutboundMessage) []string {
	sender := msg.GetSenderId()
	if sender == "" {
		sender = strings.ToLower(msg.GetSenderEmail())
	}
	keys := []string{"from " + sender}
	for _, r := range msg.GetRecipients() {
		if _, domain, ok := strings.Cut(r, "@"); ok {
			if k := "to " + strings.ToLower(domain); !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// startable reports whether msg may take a slot now.
func (d *dispatcher) startable(msg *bongov1.OutboundMessage) bool {
	if d.running[msg.Id] {
		return false
	}
	return !slices.ContainsFunc(loadKeys(msg), func(k string) bool { return d.load[k] >= d.share() })
}

// refresh reads the next messages that are due. Those that could not start now
// are passed over, so that they do not hide the ones behind them.
func (d *dispatcher) refresh() {
	d.collect()
	d.ready = nil
	w := d.w
	if !w.leader.IsLeader() {
		return
	}

	// Publish queue-depth gauges (leader-only; the leader owns delivery).
	if stats, err := w.store.Stats(); err == nil {
		observability.QueueDepth.Set(float64(stats.PendingCount))
		observability.QueueOldestPendingSeconds.Set(float64(stats.OldestPendingSeconds))
	}

	msgs, err := w.store.GetReadyFunc(w.now(), batchSize, d.startable)
	if err != nil {
		w.logger.Error("queue: failed to get ready messages", "error", err)
		return
	}
	if len(msgs) > 0 {
		w.logger.Debug("queue: processing messages", "count", len(msgs))
	}
	d.ready = msgs
}

// start gives the free slots to the messages read last, oldest first.
func (d *dispatcher) start(ctx context.Context) {
	d.collect()
	waiting := d.ready[:0]
	for _, msg := range d.ready {
		if len(d.running) >= d.w.concurrency || !d.startable(msg) {
			waiting = append(waiting, msg)
			continue
		}
		slot := delivery{id: msg.Id, keys: loadKeys(msg)}
		d.running[slot.id] = true
		for _, k := range slot.keys {
			d.load[k]++
		}
		d.wg.Go(func() {
			defer d.finish(slot)
			mctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
			defer cancel()
			d.w.processMessage(mctx, msg)
		})
	}
	d.ready = waiting
}

// finish hands a delivery back and wakes the loop.
func (d *dispatcher) finish(slot delivery) {
	d.mu.Lock()
	d.finished = append(d.finished, slot)
	d.mu.Unlock()
	select {
	case d.done <- struct{}{}:
	default:
	}
}

// collect frees the slots of the deliveries that have ended.
func (d *dispatcher) collect() {
	d.mu.Lock()
	finished := d.finished
	d.finished = nil
	d.mu.Unlock()
	for _, slot := range finished {
		delete(d.running, slot.id)
		for _, k := range slot.keys {
			if d.load[k]--; d.load[k] <= 0 {
				delete(d.load, k)
			}
		}
	}
}

func (d *dispatcher) wait() { d.wg.Wait() }

func (w *Worker) processMessage(ctx context.Context, msg *bongov1.OutboundMessage) {
	// Read the full raw message. A split record stores a skeleton +
	// attachment blobs; the queue reconstructs the exact original bytes here
	// before signing/relaying, so DKIM and the wire message are unchanged.
	var rawMsg []byte
	if len(msg.Layout) > 0 {
		meta := &bongov1.MailMeta{
			RawMessage:  &bongov1.BlobRef{Hash: msg.BlobHash},
			Attachments: msg.Attachments,
			Layout:      msg.Layout,
		}
		reconstructed, err := store.RawMessageBytes(w.blobs, meta)
		if err != nil {
			w.logger.Error("queue: reconstructing split message", "hash", msg.BlobHash, "error", err)
			// A missing skeleton or attachment blob is permanent: the bytes are
			// gone and no later attempt can reassemble them.
			if errors.Is(err, store.ErrNotFound) {
				w.handlePermanentFailure(msg, "message body no longer in the blob store: "+err.Error())
				return
			}
			w.handleFailure(msg, "reconstructing message: "+err.Error())
			return
		}
		rawMsg = reconstructed
	} else {
		rc, err := w.blobs.Get(msg.BlobHash)
		if err != nil {
			w.logger.Error("queue: blob not found", "hash", msg.BlobHash, "error", err)
			// Distinguish "the body is gone" from "the blob store is unwell".
			// Only the first is permanent. An I/O error, a permissions problem
			// or a store that has not finished starting are all transient and
			// must keep their retries.
			if errors.Is(err, store.ErrNotFound) {
				w.handlePermanentFailure(msg, "message body no longer in the blob store: "+err.Error())
				return
			}
			w.handleFailure(msg, "blob not found: "+err.Error())
			return
		}
		raw, err := io.ReadAll(rc)
		closeErr := rc.Close()
		if err != nil {
			w.logger.Error("queue: reading blob", "error", err)
			w.handleFailure(msg, "reading blob: "+err.Error())
			return
		}
		if closeErr != nil {
			w.logger.Error("queue: closing blob", "error", closeErr)
			w.handleFailure(msg, "closing blob: "+closeErr.Error())
			return
		}
		rawMsg = raw
	}

	// DKIM sign — registry selects signer by From domain; unkeyed domains are
	// sent unsigned (skip is logged inside Sign). A nil registry also passes
	// through unsigned. Forwarded inbound mail is never signed (see shouldSign):
	// it keeps its original bytes and any DKIM-Signature from the author.
	signed := rawMsg
	if shouldSign(msg) {
		var err error
		var expires time.Time
		if msg.SenderEmail == "" {
			// A delivery report: it quotes the message it is about.
			expires = time.Now().Add(reportSignatureLifetime)
		}
		signed, err = w.registry.SignUntil(rawMsg, expires, w.logger)
		if err != nil {
			// Sign only returns a non-nil error on unexpected internal failures;
			// "no key for domain" is a silent skip handled inside Sign.
			w.logger.Error("queue: DKIM signing failed, sending unsigned", "error", err)
			signed = rawMsg
		}
	} else {
		w.logger.Debug("dkim: not signing forwarded message", "id", msg.Id)
	}

	// Deliver via relay.
	var permanentFails, relayedNoDSN []string
	var deliveryErr error
	if dr, ok := w.relay.(dsnRelay); ok {
		permanentFails, relayedNoDSN, deliveryErr = dr.DeliverOutbound(ctx, msg, signed)
	} else {
		permanentFails, deliveryErr = w.relay.Deliver(ctx, msg.SenderEmail, msg.Recipients, signed)
	}

	// Handle permanent failures.
	//
	// Deliver can return permanent failures AND a non-nil error together: some
	// recipients 5xx at RCPT, then the transaction fails for the rest. Pruning
	// the dead recipients here is what stops the retry below re-sending to
	// them. Without it they were relayed again on every attempt, each one
	// producing another DSN, so the sender received one copy per attempt of
	// the same bounce for the same address.
	//
	// Pruning is not conditional on having a bouncer: retrying an address that
	// permanently failed is wrong whether or not we can tell anyone about it.
	if len(permanentFails) > 0 {
		if w.bouncer != nil {
			reason := "delivery permanently failed"
			if msg.StatusReason != "" {
				reason = msg.StatusReason
			}
			w.generateBounce(msg, permanentFails, reason)
		}
		msg.FailedRecipients = append(msg.FailedRecipients, permanentFails...)
		msg.Recipients = pruneRecipients(msg.Recipients, permanentFails)
	}

	// Some recipient domains may have taken the message although others failed.
	// Their recipients are done: a retry would send them another copy.
	var partial partialDelivery
	if errors.As(deliveryErr, &partial) {
		done := partial.DeliveredRecipients()
		msg.Recipients = pruneRecipients(msg.Recipients, done)
		w.logger.Info("queue: message delivered to some recipients", "id", msg.Id, "recipients", done)
		defer w.reportRelayed(msg, relayedNoDSN)
	}

	if deliveryErr != nil {
		// Every remaining recipient permanently failed, so there is nothing
		// left to retry. Rescheduling here would relay a message with an empty
		// recipient list once per attempt until the budget ran out.
		if len(msg.Recipients) == 0 {
			w.logger.Info("queue: all recipients permanently failed, not retrying",
				"id", msg.Id, "failed", msg.FailedRecipients)
			if err := w.store.MarkDelivered(msg.Id); err != nil {
				w.logger.Error("queue: dequeuing fully-failed message", "id", msg.Id, "error", err)
			}
			return
		}
		msg.StatusReason = deliveryErr.Error()
		w.handleFailure(msg, deliveryErr.Error())
		return
	}

	// Success — mark delivered.
	if err := w.store.MarkDelivered(msg.Id); err != nil {
		w.logger.Error("queue: marking delivered", "id", msg.Id, "error", err)
	} else {
		observability.QueueMessagesTotal.WithLabelValues("delivered").Inc()
		latency := -1.0
		if msg.CreatedAt > 0 {
			latency = time.Since(time.Unix(msg.CreatedAt, 0)).Seconds()
			observability.QueueDeliverySeconds.Observe(latency)
		}
		// latency_seconds is emitted for the Loki dashboard (unwrap); -1 means the
		// message predates enqueue-time tracking.
		w.logger.Info("queue: message delivered", "id", msg.Id, "recipients", msg.Recipients, "latency_seconds", latency)
		// Only after the message is recorded as delivered, so a failed write
		// (which retries the message) cannot repeat the report.
		w.reportRelayed(msg, relayedNoDSN)
	}
}

// reportRelayed sends the "Action: relayed" report (RFC 3464) for recipients
// that asked for NOTIFY=SUCCESS and were handed to a remote without the DSN
// extension. It goes through the same sender gate as every report, so a null
// sender and an unauthenticated forward get nothing. A failure is logged: the
// message itself is delivered.
func (w *Worker) reportRelayed(msg *bongov1.OutboundMessage, recipients []string) {
	if len(recipients) == 0 || !w.mayReport(msg, recipients, "relayed") {
		return
	}
	if err := w.bouncer.GenerateRelayedReport(msg, recipients); err != nil {
		w.logger.Error("queue: relayed report generation failed", "id", msg.Id, "error", err)
	}
}

// handlePermanentFailure bounces a message immediately, without waiting out
// queue.max_lifetime, for a condition no later attempt can change.
//
// The case this exists for is a body blob that no longer exists. A message
// enqueued before the 2026-08-30 blob-GC incident kept cycling through
// attempts that each failed identically, because handleFailure treats every
// error as worth retrying and only bounces once the next attempt would fall
// past created_at + max_lifetime. The wasted deliveries are the smaller cost;
// the larger one is that the DSN the sender eventually receives blames
// delivery, when the truth is that the body is gone and resending is the only
// remedy.
//
// Reserve this for genuinely unrecoverable conditions. Anything that might
// succeed later -- a peer that is down, a blob store mid-startup, a transient
// I/O error -- belongs in handleFailure, where the backoff can do its job.
func (w *Worker) handlePermanentFailure(msg *bongov1.OutboundMessage, reason string) {
	w.logger.Warn("queue: permanent failure, bouncing without further retries",
		"id", msg.Id, "reason", reason, "attempts_used", msg.AttemptCount)

	if w.bouncer != nil {
		w.generateBounce(msg, msg.Recipients, reason)
	}
	if err := w.store.MarkBounced(msg); err != nil {
		w.logger.Error("queue: marking bounced", "id", msg.Id, "error", err)
		return
	}
	observability.QueueMessagesTotal.WithLabelValues("bounced").Inc()
}

// handleFailure reschedules a failed message with a doubling delay capped at
// max_retry_interval, or bounces it when the next attempt would fall after
// created_at + max_lifetime. The attempt count is still incremented and shown
// in /admin/queue but is no longer the bounce criterion, so messages queued
// before the upgrade are judged by their created_at.
func (w *Worker) handleFailure(msg *bongov1.OutboundMessage, reason string) {
	now := w.now()
	if msg.CreatedAt == 0 {
		// Predates enqueue-time tracking. Judged against epoch 0 it would bounce
		// at once; stamp it so it gets a full lifetime (MarkFailed persists it).
		msg.CreatedAt = now.Unix()
	}
	next := now.Add(retryDelay(msg.AttemptCount+1, w.maxRetryInterval))
	deadline := time.Unix(msg.CreatedAt, 0).Add(w.maxLifetime)
	if next.After(deadline) {
		w.logger.Warn("queue: queue lifetime exceeded, bouncing", "id", msg.Id,
			"attempts", msg.AttemptCount, "age", now.Sub(time.Unix(msg.CreatedAt, 0)).Round(time.Second).String())
		if w.bouncer != nil {
			w.generateBounce(msg, msg.Recipients, reason)
		}
		if err := w.store.MarkBounced(msg); err != nil {
			w.logger.Error("queue: marking bounced", "id", msg.Id, "error", err)
		} else {
			observability.QueueMessagesTotal.WithLabelValues("bounced").Inc()
		}
		return
	}

	msg.StatusReason = reason

	// A delay report is due once, on the first failed attempt at least
	// delayWarning after creation, and only to recipients that asked for
	// NOTIFY=DELAY. The flag is set before MarkFailed so the persisted record
	// carries it, and the report is generated only after MarkFailed succeeded:
	// a crash in between loses the report rather than repeating it (at most
	// once). It belongs in this reschedule branch only; a bounce or permanent
	// failure ends the message and the failure report is the last word.
	delayTo := w.delayReportRecipients(msg, now)
	if len(delayTo) > 0 {
		msg.DelayReportSent = true
	}
	if err := w.store.MarkFailed(msg, next.Unix()); err != nil {
		msg.DelayReportSent = false
		w.logger.Error("queue: marking failed", "id", msg.Id, "error", err)
		return
	}
	observability.QueueMessagesTotal.WithLabelValues("failed").Inc()
	w.logger.Info("queue: message retry scheduled", "id", msg.Id, "attempt", msg.AttemptCount)
	if len(delayTo) > 0 {
		retryUntil := deadline
		if err := w.bouncer.GenerateDelayReport(msg, delayTo, reason, retryUntil); err != nil {
			w.logger.Error("queue: delay report generation failed", "id", msg.Id, "error", err)
		}
	}
}

// delayReportRecipients returns the remaining recipients that should be sent
// an Action: delayed report now, or nil. It applies the same sender gate as a
// bounce (mayReport), so a delay report is never backscatter either.
func (w *Worker) delayReportRecipients(msg *bongov1.OutboundMessage, now time.Time) []string {
	if w.bouncer == nil || msg.DelayReportSent || w.delayWarning <= 0 ||
		now.Sub(time.Unix(msg.CreatedAt, 0)) < w.delayWarning {
		return nil
	}
	var to []string
	for _, r := range msg.Recipients {
		if mail.NotifyWantsDelay(mail.RecipientNotify(msg, r)) {
			to = append(to, r)
		}
	}
	if len(to) == 0 || !w.mayReport(msg, to, "delay") {
		return nil
	}
	return to
}

// mayReport reports whether msg's sender may be sent a delivery status report
// of any kind (failure, delay). It is the single backscatter gate, shared by
// every report type so a new one cannot get it half-right.
//
// RFC 3464 section 6 prohibits a DSN in response to a null-sender message; that
// is what stops bounce loops between two servers. A forward of mail whose
// sender was not authenticated may carry a forged sender, and a report to it
// would be backscatter; records queued before the field existed read as
// unauthenticated, so they default to no report. Only FORWARD is affected:
// every other origin never sets the field.
//
// It also reports false without a bounce generator (an edge node).
func (w *Worker) mayReport(msg *bongov1.OutboundMessage, recipients []string, report string) bool {
	if w.bouncer == nil {
		return false
	}
	// A suppressed delay report is re-checked on every later failure, so it
	// logs at Debug; a failure report is decided once and logs at Info.
	level := slog.LevelInfo
	if report == "delay" {
		level = slog.LevelDebug
	}
	if strings.TrimSpace(msg.SenderEmail) == "" {
		w.logger.Log(context.Background(), level, "queue: DSN suppressed for null sender (RFC 3464 s6)", "id", msg.Id, "report", report, "recipients", recipients)
		return false
	}
	if msg.GetOrigin() == bongov1.OutboundOrigin_OUTBOUND_ORIGIN_FORWARD && !msg.GetSenderAuthenticated() {
		w.logger.Log(context.Background(), level, "queue: DSN suppressed for unauthenticated forwarded sender", "id", msg.Id, "report", report, "user", msg.SenderId)
		return false
	}
	return true
}

// generateBounce sends the failure report for recipients, unless the sender may
// not be reported to (mayReport) or no recipient wants one. A recipient wants a
// failure report when it gave no NOTIFY, or NOTIFY includes FAILURE (RFC 3461
// section 4.1); NOTIFY=NEVER, SUCCESS alone and DELAY alone all mean none.
// When nothing is left to report, nothing is sent, and there is no postmaster
// copy of a report that was not sent.
//
// Both current call sites already check w.bouncer != nil, but mayReport checks
// too: the whole point of routing every site through one helper is that a
// future caller cannot get it half-right, and a caller that forgets the nil
// check would panic on an edge node where no bounce generator is configured.
func (w *Worker) generateBounce(msg *bongov1.OutboundMessage, recipients []string, reason string) {
	if !w.mayReport(msg, recipients, "failure") {
		return
	}
	var wanted []string
	for _, r := range recipients {
		if mail.NotifyWantsFailure(mail.RecipientNotify(msg, r)) {
			wanted = append(wanted, r)
		}
	}
	if len(wanted) == 0 {
		w.logger.Info("queue: failure report suppressed by NOTIFY", "id", msg.Id, "recipients", recipients)
		return
	}
	if err := w.bouncer.GenerateAndDeliver(msg, wanted, reason); err != nil {
		w.logger.Error("queue: bounce generation failed", "error", err)
	}
}

// pruneRecipients returns all minus remove, comparing addresses
// case-insensitively.
//
// The local part of an address is technically case-sensitive per RFC 5321, but
// no real mail system treats it that way, and the alternative failure here is
// to keep retrying an address the remote server has already refused outright.
func pruneRecipients(all, remove []string) []string {
	if len(remove) == 0 {
		return all
	}
	drop := make(map[string]bool, len(remove))
	for _, r := range remove {
		drop[strings.ToLower(strings.TrimSpace(r))] = true
	}
	out := make([]string, 0, len(all))
	for _, r := range all {
		if drop[strings.ToLower(strings.TrimSpace(r))] {
			continue
		}
		out = append(out, r)
	}
	return out
}

// reportSignatureLifetime is how long the DKIM signature of a delivery report
// is valid. Every attempt signs again, so it only has to outlast one delivery.
const reportSignatureLifetime = 3 * 24 * time.Hour

// shouldSign reports whether the worker may DKIM-sign msg with a hosted-domain
// key. Forwarded inbound mail is relayed byte-for-byte: signing it by header
// From domain would let an outsider who spoofs a hosted domain obtain a valid
// signature for it. UNSPECIFIED (records queued before Origin existed) keeps
// the previous behaviour and is signed.
func shouldSign(msg *bongov1.OutboundMessage) bool {
	return msg.GetOrigin() != bongov1.OutboundOrigin_OUTBOUND_ORIGIN_FORWARD
}

// WorkerSettings is a read-only snapshot of the delivery tuning a Worker was
// built with.
type WorkerSettings struct {
	MaxLifetime       time.Duration
	MaxRetryInterval  time.Duration
	Concurrency       int
	DelayWarningAfter time.Duration
}

// Settings returns the delivery tuning in effect. The fields are set only in
// NewWorker, so reading them while Run is active is race-free.
func (w *Worker) Settings() WorkerSettings {
	return WorkerSettings{
		MaxLifetime:       w.maxLifetime,
		MaxRetryInterval:  w.maxRetryInterval,
		Concurrency:       w.concurrency,
		DelayWarningAfter: w.delayWarning,
	}
}
