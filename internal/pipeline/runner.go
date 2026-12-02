package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	defaultWorkers      = 5
	defaultPollInterval = time.Second

	// defaultMessageTimeout bounds one message's trip through all stages. It is
	// generous because clamd and rspamd scans of large attachments are slow.
	defaultMessageTimeout = 2 * time.Minute
)

// Runner polls the spool incoming/ directory, dispatches messages to a worker pool,
// and routes each message through the configured pipeline stages.
type Runner struct {
	spool        *SpoolStore
	stages       []Processor
	blobs        BlobReader
	logger       *slog.Logger
	workers      int
	queueDepth   int // work channel capacity; zero means workers (tests raise it)
	pollInterval time.Duration

	messageTimeout time.Duration
}

// RunnerOption is a functional option for Runner.
type RunnerOption func(*Runner)

// WithWorkers sets the number of concurrent message-processing workers.
func WithWorkers(n int) RunnerOption {
	return func(r *Runner) {
		if n > 0 {
			r.workers = n
		}
	}
}

// WithPollInterval sets how often the runner checks incoming/ for new messages.
func WithPollInterval(d time.Duration) RunnerOption {
	return func(r *Runner) {
		if d > 0 {
			r.pollInterval = d
		}
	}
}

// WithMessageTimeout sets the time budget for one message across all stages.
// A message that exceeds it is moved to error/. Non-positive values are ignored.
func WithMessageTimeout(d time.Duration) RunnerOption {
	return func(r *Runner) {
		if d > 0 {
			r.messageTimeout = d
		}
	}
}

// NewRunner creates a Runner with the given spool, blob reader, stages, and options.
func NewRunner(spool *SpoolStore, blobs BlobReader, stages []Processor, logger *slog.Logger, opts ...RunnerOption) *Runner {
	r := &Runner{
		spool:        spool,
		stages:       stages,
		blobs:        blobs,
		logger:       logger,
		workers:      defaultWorkers,
		pollInterval: defaultPollInterval,

		messageTimeout: defaultMessageTimeout,
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// Run starts the worker pool and polls incoming/ until ctx is cancelled.
// In-flight messages are allowed to complete before Run returns.
func (r *Runner) Run(ctx context.Context) error {
	depth := r.queueDepth
	if depth <= 0 {
		depth = r.workers
	}
	work := make(chan *bongov1.QueueEnvelope, depth)

	var wg sync.WaitGroup
	for i := 0; i < r.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for env := range work {
				if ctx.Err() != nil {
					// Shutting down: do not start new work against the grace
					// period. Hand the envelope back to incoming/ so the next
					// start picks it up. If the move fails it stays in
					// processing/, which RecoverCrashed returns to incoming/ at
					// the next start, so it is neither lost nor duplicated.
					// Keep draining (continue, not return) so every buffered
					// envelope is returned now rather than at the next start.
					if moveErr := r.spool.Move(env.Id, "processing", "incoming"); moveErr != nil {
						r.logger.Error("pipeline: failed to return unstarted envelope on shutdown",
							append(envIdentity(env), "error", moveErr)...)
					}
					continue
				}
				if err := r.processMessage(ctx, env); err != nil {
					r.logger.Error("pipeline: process message failed",
						append(envIdentity(env), "error", err)...)
				}
			}
		}()
	}

	ticker := time.NewTicker(r.pollInterval)
	defer ticker.Stop()

poll:
	for {
		select {
		case <-ctx.Done():
			break poll
		case <-ticker.C:
			for {
				env, err := r.spool.Dequeue()
				if err != nil {
					r.logger.Error("pipeline: dequeue failed", "error", err)
					break
				}
				if env == nil {
					break
				}
				select {
				case work <- env:
				case <-ctx.Done():
					// Put the envelope back into incoming/ so it is not lost.
					if moveErr := r.spool.Move(env.Id, "processing", "incoming"); moveErr != nil {
						r.logger.Error("pipeline: failed to return envelope on shutdown",
							append(envIdentity(env), "error", moveErr)...,
						)
					}
					break poll
				}
			}
		}
	}

	close(work)
	wg.Wait()
	return nil
}

// maxLoggedRecipients bounds the recipients logged per line. SMTP caps
// recipients via Limits.MaxRecipients (operator-configurable), but gRPC
// DepositMessage accepts a caller-supplied envelope with no recipient limit,
// so an uncapped list would be a log-amplification vector.
const maxLoggedRecipients = 20

// envIdentity returns the slog attributes that identify whose message a
// pipeline log line is about: envelope id, sender (empty for a null
// reverse-path), at most maxLoggedRecipients recipients and the true
// recipient_count. The field is "recipients" (a list); the deliver stage logs
// "recipient" because it logs one address per line. The envelope carries no
// resolved user ids (the deliver stage logs those) and no subject or body, and
// none is ever logged here.
func envIdentity(env *bongov1.QueueEnvelope) []any {
	n := min(len(env.Recipients), maxLoggedRecipients)
	return []any{
		"id", env.Id,
		"sender", env.Sender,
		"recipients", slices.Clone(env.Recipients[:n]),
		"recipient_count", len(env.Recipients),
	}
}

// processMessage runs the configured pipeline stages sequentially on a single
// envelope. Stages that have already been recorded in env.Flags are skipped
// (idempotent). On completion the envelope is removed from the spool; on
// quarantine or error it is moved to the appropriate directory.
//
// The message gets a time budget (messageTimeout) shared by all its stages. The
// budget derives from context.WithoutCancel(ctx), not ctx: cancelling the Run
// context at shutdown must not abort an in-flight message, which is documented
// to complete. The deadline is a backstop for stages that honour their context
// (network calls to rspamd and clamd, the deliver stage's pre-write check). It
// cannot interrupt CPU-bound work such as an MIME parse, which is why parsing is
// bounded up front by internal/mimesafe. There is deliberately no
// goroutine-and-abandon: an abandoned deliver could keep writing to Raft after
// the envelope moved to error/, and a retry would then deliver twice.
func (r *Runner) processMessage(ctx context.Context, env *bongov1.QueueEnvelope) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.messageTimeout)
	defer cancel()

	for _, stage := range r.stages {
		checkedFlag, spamFlag := flagsForStage(stage.Name())

		// Idempotent: skip stages already completed.
		if checkedFlag != 0 && HasFlag(env.Flags, checkedFlag) {
			r.logger.Debug("pipeline: skipping stage (already done)",
				"id", env.Id,
				"stage", stage.Name(),
			)
			continue
		}

		// Re-read the blob for each stage so readers are independent.
		rc, err := r.blobs.ReadBlob(env.BlobHash)
		if err != nil {
			if moveErr := r.spool.Move(env.Id, "processing", "error"); moveErr != nil {
				r.logger.Error("pipeline: move to error failed", append(envIdentity(env), "error", moveErr)...)
			}
			return fmt.Errorf("pipeline: read blob for %s stage %s: %w", env.Id, stage.Name(), err)
		}

		env.CurrentStage = stage.Name()
		result, err := stage.Process(ctx, env, rc)
		if closeErr := rc.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				r.logger.Error("pipeline: message exceeded time budget",
					append(envIdentity(env), "stage", stage.Name(), "budget", r.messageTimeout)...)
			}
			if moveErr := r.spool.Move(env.Id, "processing", "error"); moveErr != nil {
				r.logger.Error("pipeline: move to error failed", append(envIdentity(env), "error", moveErr)...)
			}
			return fmt.Errorf("pipeline: stage %s for %s: %w", stage.Name(), env.Id, err)
		}

		env.Stages = append(env.Stages, result)

		// Update checked flag.
		if checkedFlag != 0 {
			env.Flags = SetFlag(env.Flags, checkedFlag)
		}

		// Update outcome flags based on the action.
		switch result.Action {
		case "tag":
			if spamFlag != 0 {
				env.Flags = SetFlag(env.Flags, spamFlag)
			}
		case "reject", "quarantine":
			if spamFlag != 0 {
				env.Flags = SetFlag(env.Flags, spamFlag)
			}
			env.Flags = SetFlag(env.Flags, MsgFlagQuarantined)

			// Persist updated envelope before moving.
			if writeErr := r.spool.WriteEnvelope("processing", env); writeErr != nil {
				r.logger.Error("pipeline: write envelope before quarantine failed",
					append(envIdentity(env), "error", writeErr)...)
			}
			if moveErr := r.spool.Move(env.Id, "processing", "quarantine"); moveErr != nil {
				return fmt.Errorf("pipeline: move %s to quarantine: %w", env.Id, moveErr)
			}
			r.logger.Info("pipeline: message quarantined",
				append(envIdentity(env), "stage", stage.Name(), "action", result.Action)...)
			return nil
		}

		// Persist envelope state after each stage.
		if err := r.spool.WriteEnvelope("processing", env); err != nil {
			if moveErr := r.spool.Move(env.Id, "processing", "error"); moveErr != nil {
				r.logger.Error("pipeline: move to error failed", append(envIdentity(env), "error", moveErr)...)
			}
			return fmt.Errorf("pipeline: write envelope %s after stage %s: %w", env.Id, stage.Name(), err)
		}
	}

	// Every stage has run, the deliver stage included, so the envelope has
	// nothing left to do: removing it keeps the spool from growing and releases
	// its blob reference (the stored mail and any queued forward hold their
	// own). If the remove fails the envelope stays in processing/, and the next
	// start returns it to incoming/; each stage's flag was written to it above
	// before the next stage ran, so the replay skips every stage, the deliver
	// stage included, and only removes it.
	env.CurrentStage = ""
	if err := r.spool.Remove("processing", env.Id); err != nil {
		return fmt.Errorf("pipeline: remove completed envelope %s: %w", env.Id, err)
	}

	r.logger.Debug("pipeline: message processed", envIdentity(env)...)
	return nil
}

// flagsForStage returns the (checkedFlag, outcomeFlag) pair for a named stage.
// outcomeFlag is the flag set when the stage result is negative (spam/virus found).
func flagsForStage(name string) (checkedFlag, outcomeFlag uint32) {
	switch name {
	case "antispam":
		return MsgFlagSpamChecked, MsgFlagSpam
	case "antivirus":
		return MsgFlagVirusChecked, MsgFlagVirus
	case "rules":
		return MsgFlagRulesChecked, 0
	case "attachment_policy":
		return MsgFlagAttachmentChecked, 0
	case "deliver":
		return MsgFlagDelivered, 0
	default:
		return 0, 0
	}
}
