package handlers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// ruleRunTagger adds tags to one stored message. *MailHandler implements it,
// so a run tags through the same path as web tagging.
type ruleRunTagger interface {
	AddMessageTags(userID, mailbox string, uid uint32, tags []string) error
}

// SetMessageTagger injects the tagger a run uses. Without it a tag action
// fails the message.
func (h *RulesHandler) SetMessageTagger(t ruleRunTagger) { h.tagger = t }

// ruleRunPlan describes what a rule would do on existing mail that the
// per-message apply does not show.
type ruleRunPlan struct {
	// HasForward is true when the rule has a forward action. A run never
	// forwards; the caller says so.
	HasForward bool
}

// ruleRunSteps is a rule's actions reduced to what a run does.
type ruleRunSteps struct {
	flag, markRead bool
	tags           []string
	copies         []string
	// terminal is "", "move" or "delete": the first of the two in rule order,
	// as delivery picks it. target is the move target.
	terminal string
	target   string
}

// sameRunFolder compares folder names: INBOX in any case, others exactly.
func sameRunFolder(a, b string) bool {
	if strings.EqualFold(a, "INBOX") && strings.EqualFold(b, "INBOX") {
		return true
	}
	return a == b
}

// runTarget canonicalises a rule's folder target: INBOX in any case is
// "INBOX", since mailbox keys are case-sensitive and a run must not create a
// separate literal "inbox" folder. Other names are kept exactly.
func runTarget(name string) string {
	if strings.EqualFold(name, "INBOX") {
		return "INBOX"
	}
	return name
}

// newRuleRunApplier maps rule's actions onto stored messages of folder and
// returns the per-message apply for runRule. The actions are checked once, up
// front, so a refusal happens before anything is written.
//
// Per message the order is flag, mark read, tag, copy, then the one terminal
// action (move, or delete as a move to Trash). Flags and tags are written by
// uid before the move and the move command carries both, so they land on the
// message in its new folder; the guid is unchanged.
//
// The steps of one message are separate Raft commands and are not atomic. On
// the first error the message's remaining steps, including the terminal move
// or delete, are not run and runRule counts it as failed; steps already done
// stay done. Every step is idempotent (flags and tags are only added, a copy
// skips a guid already in the target, a move leaves the folder), so a rerun
// finishes the message. The antispam rule that only Junk or Trash targets may
// override Junk is deliberately not applied: the user chose the folder. The
// returned closure keeps per-run state and is not safe for concurrent use,
// which the run guard guarantees.
func (h *RulesHandler) newRuleRunApplier(userID, folder string, rule *bongov1.FilterRule) (ruleRunApply, ruleRunPlan, error) {
	var plan ruleRunPlan
	var steps ruleRunSteps
	for _, act := range rules.Actions(rule) {
		switch strings.ToLower(act.GetType()) {
		case "move", "delete":
			if steps.terminal != "" {
				continue
			}
			steps.terminal = strings.ToLower(act.GetType())
			if steps.terminal == "move" {
				steps.target = runTarget(act.GetTarget())
			}
		case "copy":
			target := runTarget(act.GetTarget())
			if sameRunFolder(target, folder) {
				return nil, plan, errRuleRunCopySelf
			}
			if !slices.Contains(steps.copies, target) {
				steps.copies = append(steps.copies, target)
			}
		case "flag":
			steps.flag = true
		case "mark_read":
			steps.markRead = true
		case "tag":
			for _, t := range act.GetTags() {
				if !slices.Contains(steps.tags, t) {
					steps.tags = append(steps.tags, t)
				}
			}
		case "forward":
			plan.HasForward = true
		}
	}
	// A copy into the folder the terminal action moves to (the move target, or
	// Trash for a delete) would make a second copy of the guid there.
	terminalDest := ""
	switch steps.terminal {
	case "move":
		terminalDest = steps.target
	case "delete":
		terminalDest = trashMailbox
	}
	if terminalDest != "" {
		steps.copies = slices.DeleteFunc(steps.copies, func(c string) bool {
			return sameRunFolder(c, terminalDest)
		})
	}
	targets := slices.Clone(steps.copies)
	if steps.terminal == "move" {
		targets = append(targets, steps.target)
	}
	for _, t := range targets {
		if err := h.checkRunTarget(userID, t); err != nil {
			return nil, plan, err
		}
	}

	run := &ruleRunState{
		h: h, userID: userID, folder: folder, steps: steps,
		copySets: map[string]map[string]bool{},
		created:  map[string]bool{},
	}
	return run.apply, plan, nil
}

// checkRunTarget accepts a target that exists, or one that could be created.
// Rule targets are only shape-checked when the rule is saved, and a run must
// not create a virtual or reserved folder.
func (h *RulesHandler) checkRunTarget(userID, target string) error {
	_, err := h.mailboxes.GetMailbox(userID, target)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("rules run: target: %w", err)
	}
	if err := store.ValidateMailboxName(store.DefaultIMAPNamespaces(), target); err != nil {
		return errRuleRunTarget
	}
	return nil
}

// ruleRunState is the state of one run's apply.
type ruleRunState struct {
	h      *RulesHandler
	userID string
	folder string
	steps  ruleRunSteps

	// copySets holds, per target folder, the guids already there, read with
	// one listing per target per run.
	copySets map[string]map[string]bool
	// created holds targets this run has ensured to exist.
	created map[string]bool

	// tagErr is the per-user tag cap answer, worked out once per run.
	tagChecked bool
	tagErr     error
}

func (r *ruleRunState) apply(_ context.Context, msg *bongov1.MailboxMessage, meta *bongov1.MailMeta, dryRun bool) (bool, error) {
	ms := r.h.mailboxes
	changed := false

	if r.steps.flag && msg.Flags&store.FlagFlagged == 0 {
		if !dryRun {
			if err := ms.AddFlags(r.userID, r.folder, msg.Uid, store.FlagFlagged); err != nil {
				return changed, runFailure(runFailFlag, fmt.Errorf("rules run: flag: %w", err))
			}
		}
		changed = true
	}
	if r.steps.markRead && msg.Flags&store.FlagSeen == 0 {
		if !dryRun {
			if err := ms.AddFlags(r.userID, r.folder, msg.Uid, store.FlagSeen); err != nil {
				return changed, runFailure(runFailFlag, fmt.Errorf("rules run: mark read: %w", err))
			}
		}
		changed = true
	}
	if len(r.steps.tags) > 0 {
		did, err := r.tag(msg, meta, dryRun)
		if err != nil {
			return changed, runFailure(runFailTag, err)
		}
		changed = changed || did
	}
	for _, target := range r.steps.copies {
		set, err := r.guidsIn(target)
		if err != nil {
			return changed, runFailure(runFailCopy, err)
		}
		if set[msg.MailGuid] {
			continue
		}
		if !dryRun {
			if err := r.ensure(target); err != nil {
				return changed, runFailure(runFailCopy, err)
			}
			if err := ms.CopyMessage(r.userID, r.folder, msg.Uid, target); err != nil {
				return changed, runFailure(runFailCopy, fmt.Errorf("rules run: copy: %w", err))
			}
		}
		// Preview and run both record the guid, so two messages sharing a
		// guid count the same in each.
		set[msg.MailGuid] = true
		changed = true
	}

	dest := ""
	moveClass := runFailMove
	switch r.steps.terminal {
	case "move":
		dest = r.steps.target
	case "delete":
		// Deleting inside Trash does nothing: a run never expunges.
		dest = trashMailbox
		moveClass = runFailDelete
	}
	if dest != "" && !sameRunFolder(dest, r.folder) {
		if !dryRun {
			if err := r.ensure(dest); err != nil {
				return changed, runFailure(moveClass, err)
			}
			if err := ms.MoveMessage(r.userID, r.folder, msg.Uid, dest); err != nil {
				return changed, runFailure(moveClass, fmt.Errorf("rules run: move: %w", err))
			}
		}
		changed = true
	}
	return changed, nil
}

// tag adds the rule's tags to one message. It reports whether the message
// gained a tag.
func (r *ruleRunState) tag(msg *bongov1.MailboxMessage, meta *bongov1.MailMeta, dryRun bool) (bool, error) {
	if r.h.tagger == nil {
		return false, errors.New("rules run: no tagger")
	}
	if err := r.userTagCap(); err != nil {
		return false, err
	}
	// A validation error quotes the tag name, and run errors are logged, so an
	// invalid name fails with a fixed message instead.
	for _, t := range r.steps.tags {
		if store.ValidateTagName(t) != nil {
			return false, errRuleRunTagName
		}
	}
	// The per-message cap is checked on a copy so a preview refuses what a run
	// would.
	probe := proto.Clone(meta).(*bongov1.MailMeta)
	before := len(probe.Tags)
	if err := store.AddTags(probe, r.steps.tags); err != nil {
		return false, fmt.Errorf("rules run: tag: %w", err)
	}
	if len(probe.Tags) == before {
		return false, nil
	}
	if !dryRun {
		if err := r.h.tagger.AddMessageTags(r.userID, r.folder, msg.Uid, r.steps.tags); err != nil {
			return false, fmt.Errorf("rules run: tag: %w", err)
		}
	}
	return true, nil
}

// userTagCap checks once per run that the rule's tags fit under
// store.MaxTagsPerUser. Counting distinct tags reads every MailMeta, which is
// too dear per message. The answer is the same for every message: names the
// user already has cost nothing, the rest are new.
func (r *ruleRunState) userTagCap() error {
	if r.tagChecked {
		return r.tagErr
	}
	r.tagChecked = true
	names, err := r.h.mailboxes.UserTagNames(r.userID)
	if err != nil {
		r.tagErr = fmt.Errorf("rules run: counting tags: %w", err)
		return r.tagErr
	}
	fresh := 0
	for _, t := range r.steps.tags {
		if !names[t] {
			fresh++
		}
	}
	// Only new names count against the cap: a user already over it (legacy
	// data) can still apply tags they already have.
	if fresh > 0 && len(names)+fresh > store.MaxTagsPerUser {
		r.tagErr = fmt.Errorf("rules run: tags would exceed the per-user limit of %d", store.MaxTagsPerUser)
	}
	return r.tagErr
}

// guidsIn returns the mail guids held by target, listing it once per run. A
// folder that does not exist yet holds none.
func (r *ruleRunState) guidsIn(target string) (map[string]bool, error) {
	if set, ok := r.copySets[target]; ok {
		return set, nil
	}
	set := map[string]bool{}
	_, err := r.h.mailboxes.GetMailbox(r.userID, target)
	switch {
	case err == nil:
		list, lerr := r.h.mailboxes.ListMessages(r.userID, target)
		if lerr != nil {
			return nil, fmt.Errorf("rules run: listing target: %w", lerr)
		}
		for _, m := range list {
			set[m.MailGuid] = true
		}
	case !errors.Is(err, store.ErrNotFound):
		return nil, fmt.Errorf("rules run: target: %w", err)
	}
	r.copySets[target] = set
	return set, nil
}

// ensure creates target on the first real write to it in the run. The move
// and copy commands do not create their destination.
func (r *ruleRunState) ensure(target string) error {
	if r.created[target] {
		return nil
	}
	if err := ensureMailboxLocked(&r.h.ensureMu, r.h.mailboxes, r.userID, target); err != nil {
		return fmt.Errorf("rules run: creating target: %w", err)
	}
	r.created[target] = true
	return nil
}
