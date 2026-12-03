package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/mail"
	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	// ruleRunWindow is the write deadline of a run request.
	ruleRunWindow = 5 * time.Minute
	// ruleRunMargin is how long before that deadline the loop stops, so the
	// response can still be written.
	ruleRunMargin = 10 * time.Second
	// ruleRunsPerHour is the per-user budget of runs and previews.
	ruleRunsPerHour = 10
	// ruleRunSamples is how many matching messages a result describes.
	ruleRunSamples = 10
)

var (
	// errRuleRunFolder is returned for a folder that is not one of the user's
	// own: empty, virtual, in a sharing tree or missing. One error for all, so
	// the route cannot tell which.
	errRuleRunFolder = errors.New("rules run: folder not available")
	// errRuleRunBusy means the user already has a run in progress on this node.
	errRuleRunBusy = errors.New("rules run: a run is already in progress")
	// errRuleRunLimited means the hourly budget is spent.
	errRuleRunLimited = errors.New("rules run: too many runs")
	// errRuleRunCopySelf means a copy action targets the folder being run
	// over: it would match its own copies on the next run.
	errRuleRunCopySelf = errors.New("rules run: copy into the folder being run")
	// errRuleRunTarget means a move or copy target does not exist and cannot be
	// created: a virtual, reserved or sharing-tree name, or a bad shape.
	errRuleRunTarget = errors.New("rules run: target folder not usable")
	// errRuleRunNoApply is returned by a real run that has nothing to apply.
	errRuleRunNoApply = errors.New("rules run: no apply function")
	// errRuleRunRead fails a message whose meta or body cannot be read.
	errRuleRunRead = errors.New("rules run: message could not be read")
	// errRuleRunTagName fails a message whose rule carries a tag name that is
	// not valid. It names no tag, so it is safe to log.
	errRuleRunTagName = errors.New("rules run: tag: invalid tag name")
)

// ruleRunLimits bounds one run. Zero means the package maximum.
type ruleRunLimits struct{ MaxChecked, MaxChanged int }

// ruleRunApply applies a rule's actions to one matching message. With dryRun it
// only reports whether the message would change and writes nothing.
type ruleRunApply func(ctx context.Context, msg *bongov1.MailboxMessage, meta *bongov1.MailMeta, dryRun bool) (changed bool, err error)

type ruleRunOptions struct {
	Folder  string
	Preview bool
	Limits  ruleRunLimits
	Apply   ruleRunApply
}

type ruleRunSample struct {
	Subject    string
	From       string
	ReceivedAt int64
}

type ruleRunResult struct {
	Checked, Matched, Changed, Failed int
	// Skipped counts matches that already had their outcome: the apply found
	// nothing to do.
	Skipped int
	// Remaining counts matches not applied because the change cap was reached.
	Remaining int
	// Cap is the check cap the run used; Capped is true when the folder holds
	// more than that.
	Cap         int
	Capped      bool
	FolderTotal int
	// Stopped is true when the context ended before the set was finished.
	Stopped bool
	Samples []ruleRunSample
}

// ruleRunContext bounds a run so it ends before the write deadline.
func ruleRunContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, ruleRunWindow-ruleRunMargin)
}

// ruleRunFolderOK reports whether name can be one of the user's own folders.
func ruleRunFolderOK(name string) bool {
	if name == "" || store.VirtualMailboxes[name] {
		return false
	}
	// The configured prefixes are not known here; refuse the defaults and any
	// name that can only exist under a sharing tree.
	return !store.DefaultIMAPNamespaces().Reserves(name) && !strings.HasPrefix(name, "/")
}

// runRule evaluates rule against the newest messages of one of the user's own
// folders. Matching is the delivery matching: the raw bytes go through
// rules.ParseMessage, never the stored meta. Preview and a real run take the
// same path and the same caps, so their counts agree; only Apply's dryRun
// differs. ListMessagesPaged loads the whole folder's message list before
// slicing, which is accepted.
func (h *RulesHandler) runRule(ctx context.Context, userID string, rule *bongov1.FilterRule, opts ruleRunOptions) (ruleRunResult, error) {
	var res ruleRunResult
	if !opts.Preview && opts.Apply == nil {
		return res, errRuleRunNoApply
	}
	if !ruleRunFolderOK(opts.Folder) {
		return res, errRuleRunFolder
	}
	if _, err := h.mailboxes.GetMailbox(userID, opts.Folder); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return res, errRuleRunFolder
		}
		return res, fmt.Errorf("rules run: folder: %w", err)
	}
	maxChecked, maxChanged := opts.Limits.MaxChecked, opts.Limits.MaxChanged
	if maxChecked <= 0 {
		maxChecked = rules.MaxRunMessages
	}
	if maxChanged <= 0 {
		maxChanged = rules.MaxRunChanges
	}

	start := time.Now()
	msgs, total, err := h.mailboxes.ListMessagesPaged(userID, opts.Folder, 0, maxChecked)
	if err != nil {
		return res, fmt.Errorf("rules run: list: %w", err)
	}
	res.FolderTotal = total
	res.Cap = maxChecked
	res.Capped = total > maxChecked

	// firstErr is the first failure of the run, for the one warning below.
	var firstErr error
	for _, msg := range msgs {
		if ctx.Err() != nil {
			res.Stopped = true
			break
		}
		res.Checked++
		meta, raw, ok := h.loadRunMessage(userID, msg)
		if !ok {
			res.Failed++
			if firstErr == nil {
				firstErr = errRuleRunRead
			}
			continue
		}
		if !h.engine.Matches(rule, rules.ParseMessage(raw)) {
			continue
		}
		res.Matched++
		if len(res.Samples) < ruleRunSamples {
			res.Samples = append(res.Samples, ruleRunSample{Subject: meta.Subject, From: meta.From, ReceivedAt: meta.ReceivedAt})
		}
		if res.Changed >= maxChanged {
			res.Remaining++
			continue
		}
		if opts.Apply == nil {
			res.Changed++
			continue
		}
		changed, err := opts.Apply(ctx, msg, meta, opts.Preview)
		if err != nil {
			res.Failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if changed {
			res.Changed++
		} else {
			res.Skipped++
		}
	}

	slog.Info("rules: run", "user_id", userID, "rule_id", rule.Id, "preview", opts.Preview,
		"checked", res.Checked, "matched", res.Matched, "changed", res.Changed, "skipped", res.Skipped, "failed", res.Failed,
		"remaining", res.Remaining, "capped", res.Capped, "stopped", res.Stopped,
		"duration", time.Since(start))
	// One warning per run, with the class of the first error only: the error
	// text can carry a folder name, which is never logged.
	if res.Failed > 0 {
		slog.Warn("rules: run had failures", "user_id", userID, "rule_id", rule.Id,
			"failed", res.Failed, "error_class", ruleRunErrorClass(firstErr))
	}
	return res, nil
}

// loadRunMessage reads one message's meta and full raw bytes. ok is false when
// either cannot be read; the caller counts that as a failure.
func (h *RulesHandler) loadRunMessage(userID string, msg *bongov1.MailboxMessage) (*bongov1.MailMeta, []byte, bool) {
	data, err := h.pebble.Get([]byte(fmt.Sprintf("/user/%s/mail/%s", userID, msg.MailGuid)))
	if err != nil {
		return nil, nil, false
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(data, &meta); err != nil {
		return nil, nil, false
	}
	if meta.RawMessage == nil || meta.RawMessage.Hash == "" {
		return nil, nil, false
	}
	raw, err := store.RawMessageBytes(h.blobs, &meta)
	if err != nil {
		return nil, nil, false
	}
	return &meta, raw, true
}

// ruleRunGuard allows one run per user at a time and ruleRunsPerHour per hour.
// The state is in memory and per node: two nodes can each run one at a time.
type ruleRunGuard struct {
	mu      sync.Mutex
	running map[string]struct{}
	limiter *mail.RateLimiter
}

func newRuleRunGuard() *ruleRunGuard {
	return &ruleRunGuard{
		running: make(map[string]struct{}),
		limiter: mail.NewRateLimiterWindow(ruleRunsPerHour, time.Hour),
	}
}

// acquire takes the user's run slot, then charges the hourly budget. A busy
// slot costs no budget. release is idempotent and meant for defer.
func (g *ruleRunGuard) acquire(userID string) (release func(), retryAfter time.Duration, err error) {
	g.mu.Lock()
	if _, busy := g.running[userID]; busy {
		g.mu.Unlock()
		return nil, 0, errRuleRunBusy
	}
	g.running[userID] = struct{}{}
	g.mu.Unlock()

	var once sync.Once
	release = func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.running, userID)
			g.mu.Unlock()
		})
	}
	if !g.limiter.Allow(userID) {
		release()
		return nil, max(g.limiter.RetryAfter(userID), time.Second), errRuleRunLimited
	}
	return release, 0, nil
}

// The classes a failed message is logged under.
const (
	runFailRead    = "read"
	runFailMove    = "move"
	runFailCopy    = "copy"
	runFailFlag    = "flag"
	runFailTag     = "tag"
	runFailDelete  = "delete"
	runFailTimeout = "timeout"
	runFailOther   = "other"
)

// ruleRunFailure marks a run error with the fixed class of the step that
// failed. Only the class is logged.
type ruleRunFailure struct {
	class string
	err   error
}

func (f *ruleRunFailure) Error() string { return f.err.Error() }
func (f *ruleRunFailure) Unwrap() error { return f.err }

func runFailure(class string, err error) error {
	return &ruleRunFailure{class: class, err: err}
}

// ruleRunErrorClass is the fixed class of a run error. A deadline or a
// cancellation is a timeout whichever step it hit.
func ruleRunErrorClass(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return runFailTimeout
	}
	if errors.Is(err, errRuleRunRead) {
		return runFailRead
	}
	var f *ruleRunFailure
	if errors.As(err, &f) {
		return f.class
	}
	return runFailOther
}
