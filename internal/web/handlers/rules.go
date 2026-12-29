package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/tagname"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// RulesHandler handles filter rule endpoints.
type RulesHandler struct {
	rules     *rules.RuleStore
	mailboxes *store.MailboxStore
	pebble    *store.PebbleStore
	blobs     *store.BlobStore
	engine    *rules.Engine
	forwarder *ForwardVerifier
	ruleRun   *ruleRunGuard
	// tagger adds tags to stored messages for a run; nil fails tag actions.
	tagger ruleRunTagger
}

// SetForwardVerifier injects the forwarding-target verifier. Without it a
// forward rule is saved but never fires until its target is verified.
func (h *RulesHandler) SetForwardVerifier(v *ForwardVerifier) { h.forwarder = v }

// ensureForwardTarget records each forward action's external target as pending
// and starts its verification. It reports the flash notes to show and whether
// the request was handled (false means an error response was already written).
// Every forward in the rule is checked, not just the first action. Addresses
// were validated by parseRuleForm, so the invalid-address branch is a backstop.
func (h *RulesHandler) ensureForwardTarget(w http.ResponseWriter, r *http.Request, userID, email string, rule *bongov1.FilterRule) ([]flashKey, bool) {
	var notes []flashKey
	seen := map[string]bool{}
	for _, act := range rules.Actions(rule) {
		if !strings.EqualFold(act.Type, "forward") || act.Target == "" {
			continue
		}
		key := strings.ToLower(act.Target)
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := parseForwardTarget(act.Target); !ok {
			fwdError(w, r, "settings.fwdInvalidAddress", http.StatusBadRequest)
			return nil, false
		}
		// With forwarding off for the user the rule is still saved, but never
		// fires (deliver checks the switch), so no verification mail goes out.
		if h.forwarder == nil || middleware.FeatureDisabled(r.Context(), store.FeatureForwarding) || middleware.SessionStateUnavailable(r.Context()) {
			continue
		}
		if err := h.forwarder.Ensure(userID, email, act.Target); err != nil {
			if note, soft := forwardOutcomeFlash(err); soft {
				notes = append(notes, note)
				continue
			}
			fwdError(w, r, "settings.fwdErrStart", http.StatusInternalServerError)
			return nil, false
		}
		if h.forwarder.Pending(userID, act.Target) {
			notes = append(notes, flashFwdRuleVerify)
		}
	}
	// One note is enough when several forwards need the same follow-up. The
	// banner carries the result and at most maxFlashKeys-1 notes.
	notes = slices.Compact(notes)
	return notes[:min(len(notes), maxFlashKeys-1)], true
}

// NewRulesHandler creates a RulesHandler.
func NewRulesHandler(rs *rules.RuleStore, mb *store.MailboxStore, pebble *store.PebbleStore, blobs *store.BlobStore) *RulesHandler {
	return &RulesHandler{
		rules:     rs,
		mailboxes: mb,
		pebble:    pebble,
		blobs:     blobs,
		engine:    rules.NewEngine(),
		ruleRun:   newRuleRunGuard(),
	}
}

// ListRules renders the rules list page.
func (h *RulesHandler) ListRules(w http.ResponseWriter, r *http.Request) {
	userID, email := middleware.UserFromContext(r.Context())
	ruleList, err := h.rules.List(userID)
	if err != nil {
		http.Error(w, "Failed to load rules", http.StatusInternalServerError)
		return
	}
	flash := flashText(r)

	infos := make([]templates.RuleInfo, len(ruleList))
	for i, rule := range ruleList {
		infos[i] = ruleToInfo(rule)
	}

	templ.Handler(templates.RulesListPage(infos, email, flash)).ServeHTTP(w, r)
}

// NewRule renders the new rule form.
func (h *RulesHandler) NewRule(w http.ResponseWriter, r *http.Request) {
	userID, email := middleware.UserFromContext(r.Context())
	mailboxes := h.listMailboxNames(userID)

	info := templates.RuleInfo{
		Enabled: true,
		Conditions: []templates.ConditionInfo{
			{Field: "from", Operator: "contains"},
		},
		Actions: []templates.ActionInfo{{Type: "move"}},
	}

	// "Create filter" on a message links here with ?mailbox=&uid=. The sender
	// is read from the user's own stored message, never taken from the URL,
	// so the prefill is always an address the user actually received from.
	if addr := h.messageSender(userID, r.URL.Query().Get("mailbox"), r.URL.Query().Get("uid")); addr != "" {
		info.Conditions = []templates.ConditionInfo{{Field: "from", Operator: "contains", Value: addr}}
		info.Name = fmt.Sprintf(i18n.T(middleware.LocaleFromContext(r.Context()), "rules.filterFromName"), addr)
	}

	templ.Handler(templates.RuleFormPage(info, mailboxes, nil, true, email, "")).ServeHTTP(w, r)
}

// maxFilterAddress caps a prefilled sender address (RFC 5321 path limit).
const maxFilterAddress = 320

// messageSender returns the bare sender address of the user's message at
// mailbox/uid, or "" when the message is missing or its From does not parse.
// A virtual mailbox (unread, starred, all-mail) gives "".
func (h *RulesHandler) messageSender(userID, mailbox, uidStr string) string {
	if mailbox == "" || uidStr == "" || h.mailboxes == nil || h.pebble == nil {
		return ""
	}
	uid, err := strconv.ParseUint(uidStr, 10, 32)
	if err != nil {
		return ""
	}
	// A virtual mailbox names no message: UIDs are only unique within one
	// folder, so a UID there could mean several. Prefill nothing rather than
	// guess; the list and message views link here with the real mailbox.
	if store.VirtualMailboxes[mailbox] {
		return ""
	}
	msg, err := h.mailboxes.GetMessage(userID, mailbox, uint32(uid))
	if err != nil || msg == nil {
		return ""
	}
	data, err := h.pebble.Get([]byte(fmt.Sprintf("/user/%s/mail/%s", userID, msg.MailGuid)))
	if err != nil {
		return ""
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(data, &meta); err != nil {
		return ""
	}
	a, err := mail.ParseAddress(meta.From)
	if err != nil || a.Address == "" || len(a.Address) > maxFilterAddress || strings.ContainsAny(a.Address, "\r\n") {
		return ""
	}
	return a.Address
}

// CreateRule processes the new rule form.
func (h *RulesHandler) CreateRule(w http.ResponseWriter, r *http.Request) {
	userID, email := middleware.UserFromContext(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, maxRuleForm)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}

	rule, errKey := h.parseRuleForm(r)
	if errKey != "" {
		fwdError(w, r, errKey, http.StatusBadRequest)
		return
	}
	rule.Id = uuid.New().String()
	rule.CreatedAt = time.Now().Unix()
	rule.UpdatedAt = rule.CreatedAt

	// Set priority to max+1.
	defer lockUser(userID)() // so that two requests cannot both take the last place
	existing, err := h.rules.List(userID)
	if err != nil {
		http.Error(w, "Failed to save rule", http.StatusInternalServerError)
		return
	}
	if len(existing) >= rules.MaxRulesPerUser {
		fwdError(w, r, "rules.errRuleLimit", http.StatusBadRequest)
		return
	}
	var maxPriority int32
	for _, ex := range existing {
		if ex.Priority > maxPriority {
			maxPriority = ex.Priority
		}
	}
	rule.Priority = maxPriority + 1

	notes, ok := h.ensureForwardTarget(w, r, userID, email, rule)
	if !ok {
		return
	}
	if err := h.rules.Save(userID, rule); err != nil {
		http.Error(w, "Failed to save rule", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, withFlash("/settings/rules", append([]flashKey{flashRuleCreated}, notes...)...), http.StatusSeeOther)
}

// EditRule renders the edit rule form.
func (h *RulesHandler) EditRule(w http.ResponseWriter, r *http.Request) {
	userID, email := middleware.UserFromContext(r.Context())
	ruleID := chi.URLParam(r, "id")

	rule, err := h.rules.Get(userID, ruleID)
	if err != nil {
		http.Error(w, "Rule not found", http.StatusNotFound)
		return
	}

	mailboxes := h.listMailboxNames(userID)
	info := ruleToInfo(rule)

	templ.Handler(templates.RuleFormPage(info, mailboxes, h.runFolders(mailboxes), false, email, "")).ServeHTTP(w, r)
}

// UpdateRule processes the edit rule form.
func (h *RulesHandler) UpdateRule(w http.ResponseWriter, r *http.Request) {
	userID, email := middleware.UserFromContext(r.Context())
	ruleID := chi.URLParam(r, "id")

	existing, err := h.rules.Get(userID, ruleID)
	if err != nil {
		http.Error(w, "Rule not found", http.StatusNotFound)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRuleForm)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}

	rule, errKey := h.parseRuleForm(r)
	if errKey != "" {
		fwdError(w, r, errKey, http.StatusBadRequest)
		return
	}
	rule.Id = ruleID
	rule.Priority = existing.Priority
	rule.CreatedAt = existing.CreatedAt
	rule.UpdatedAt = time.Now().Unix()

	notes, ok := h.ensureForwardTarget(w, r, userID, email, rule)
	if !ok {
		return
	}
	if err := h.rules.Save(userID, rule); err != nil {
		http.Error(w, "Failed to save rule", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, withFlash("/settings/rules", append([]flashKey{flashRuleUpdated}, notes...)...), http.StatusSeeOther)
}

// DeleteRule removes a rule.
func (h *RulesHandler) DeleteRule(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())
	ruleID := chi.URLParam(r, "id")

	if err := h.rules.Delete(userID, ruleID); err != nil {
		http.Error(w, "Failed to delete rule", http.StatusInternalServerError)
		return
	}

	// For HTMX delete, return empty to remove the row.
	if r.Header.Get("HX-Request") == "true" {
		w.WriteHeader(http.StatusOK)
		return
	}

	http.Redirect(w, r, withFlash("/settings/rules", flashRuleDeleted), http.StatusSeeOther)
}

// ReorderRules updates rule priorities.
func (h *RulesHandler) ReorderRules(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())

	var ruleIDs []string
	if !decodeJSON(w, r, maxSmallJSON, &ruleIDs) {
		return
	}

	err := h.rules.Reorder(r.Context(), userID, ruleIDs)
	if errors.Is(err, rules.ErrRuleOrder) {
		http.Error(w, "The list of rules has changed", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "Failed to reorder", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (h *RulesHandler) parseRuleForm(r *http.Request) (*bongov1.FilterRule, string) {
	rule := &bongov1.FilterRule{
		Name:           r.FormValue("name"),
		Enabled:        r.FormValue("enabled") == "on" || r.FormValue("enabled") == "true",
		StopProcessing: r.FormValue("stop_processing") == "on",
	}

	if len(rule.Name) > maxRuleName {
		return nil, "rules.errNameLong"
	}

	// "" reads as all; the stored value is always explicit. Anything else is
	// refused here, before any write or forward verification starts.
	switch r.FormValue("match") {
	case "", "all":
		rule.Match = "all"
	case rules.MatchAny:
		rule.Match = rules.MatchAny
	default:
		return nil, "rules.errMatch"
	}

	conds, errKey := parseRuleConditions(r.Form)
	if errKey != "" {
		return nil, errKey
	}
	rule.Conditions = conds

	actions, errKey := parseRuleActions(r.Form)
	if errKey != "" {
		return nil, errKey
	}
	rules.SetActions(rule, actions)

	return rule, ""
}

// ruleActionTypes are the action types the editor offers.
var ruleActionTypes = []string{"move", "copy", "forward", "flag", "mark_read", "delete", "tag"}

const (
	// maxRuleForm bounds the body of the rule form: 20 conditions of 1024 bytes
	// and 10 actions, URL-encoded, fit easily.
	maxRuleForm = 256 << 10
	// maxRuleName bounds the name of a rule in bytes.
	maxRuleName = 255
	// maxTypedTags bounds the names in one tag field before they are folded;
	// what remains is held to store.MaxTagsPerMessage.
	maxTypedTags = 100
)

// maxMailboxName bounds a folder name taken from the form.
const maxMailboxName = store.MaxMailboxNameLen

// parseRuleActions reads the editor's positional action fields. Each row posts
// action_type, action_target, action_target_forward and action_tags exactly
// once, so the four lists must be the same length; anything else is a
// malformed request. It returns the i18n key of the error to show, or "".
// The count is checked before anything is allocated per row, and every row is
// validated before the first write.
//
// Only move, copy and forward have a target: the editor posts the folder and
// forward fields for every row, so other actions must not keep a stray value.
// Folder names for move and copy go through one check, so copy cannot name a
// folder that move would refuse.
func parseRuleActions(form url.Values) ([]*bongov1.FilterAction, string) {
	types := form["action_type"]
	if len(types) < 1 || len(types) > store.MaxRuleActions {
		return nil, "rules.errActionCount"
	}
	folders, forwards, tagLists := form["action_target"], form["action_target_forward"], form["action_tags"]
	if len(folders) != len(types) || len(forwards) != len(types) || len(tagLists) != len(types) {
		return nil, "rules.errActionCount"
	}

	actions := make([]*bongov1.FilterAction, 0, len(types))
	for i, typ := range types {
		if !slices.Contains(ruleActionTypes, typ) {
			return nil, "rules.errActionType"
		}
		act := &bongov1.FilterAction{Type: typ}
		switch typ {
		case "move", "copy":
			if !validRuleFolder(folders[i]) {
				return nil, "rules.errActionFolder"
			}
			act.Target = folders[i]
		case "forward":
			addr, ok := parseForwardTarget(forwards[i])
			if !ok {
				return nil, "settings.fwdInvalidAddress"
			}
			act.Target = addr
		case "tag":
			if strings.Count(tagLists[i], ",") >= maxTypedTags {
				return nil, "rules.errTagLimit"
			}
			act.Tags = ruleActionTags(strings.Split(tagLists[i], ","))
			if len(act.Tags) > store.MaxTagsPerMessage {
				return nil, "rules.errTagLimit"
			}
		}
		actions = append(actions, act)
	}
	return actions, ""
}

// validRuleFolder accepts a non-empty folder name of reasonable length with no
// control characters. The name becomes part of a Raft key, as a move target
// always has.
func validRuleFolder(name string) bool {
	if name == "" || len(name) > maxMailboxName {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func (h *RulesHandler) listMailboxNames(userID string) []string {
	mailboxes, err := h.mailboxes.ListMailboxes(userID)
	if err != nil {
		return []string{"INBOX", "Drafts", "Sent", "Junk", "Trash"}
	}
	names := make([]string, len(mailboxes))
	for i, mb := range mailboxes {
		names[i] = mb.Name
	}
	return names
}

func ruleToInfo(rule *bongov1.FilterRule) templates.RuleInfo {
	info := templates.RuleInfo{
		ID:             rule.Id,
		Name:           rule.Name,
		Priority:       int(rule.Priority),
		Enabled:        rule.Enabled,
		StopProcessing: rule.StopProcessing,
		Match:          rule.Match,
	}

	for _, cond := range rule.Conditions {
		info.Conditions = append(info.Conditions, templates.ConditionInfo{
			Field:    cond.Field,
			Operator: cond.Operator,
			Value:    cond.Value,
		})
	}

	for _, act := range rules.Actions(rule) {
		info.Actions = append(info.Actions, templates.ActionInfo{
			Type:   act.Type,
			Target: act.Target,
			Tags:   act.Tags,
		})
	}

	return info
}

// ruleActionTags folds typed tag names into stored form so the tag action
// applies at delivery; names that fold to nothing are dropped.
func ruleActionTags(names []string) []string {
	var out []string
	for _, name := range names {
		if folded := tagname.Normalise(name); folded != "" && !slices.Contains(out, folded) {
			out = append(out, folded)
		}
	}
	return out
}
