package handlers

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"

	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
)

// runFolders is the folder list of the run picker: the user's own folders a
// run can take, INBOX first.
func (h *RulesHandler) runFolders(mailboxes []string) []string {
	out := make([]string, 0, len(mailboxes))
	for _, name := range mailboxes {
		if ruleRunFolderOK(name) {
			out = append(out, name)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int {
		switch {
		case a == "INBOX" && b != "INBOX":
			return -1
		case b == "INBOX" && a != "INBOX":
			return 1
		}
		return 0
	})
	return out
}

// RunRule previews (preview=1) or runs a saved rule over one of the user's own
// folders. The rule runs whether or not it is enabled, and a run never
// forwards. A preview writes nothing: it goes through the same applier with
// dryRun, so its counts are what a run would change. Every refusal that does
// not depend on the guard comes first and costs no budget; an unavailable
// folder always answers the same 404, so the route cannot tell which folders
// exist.
func (h *RulesHandler) RunRule(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())
	ruleID := chi.URLParam(r, "id")

	rule, err := h.rules.Get(userID, ruleID)
	if err != nil {
		http.Error(w, "Rule not found", http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	folder := r.FormValue("folder")
	if folder == "" {
		folder = "INBOX"
	}
	preview := r.FormValue("preview") == "1"
	if !ruleRunFolderOK(folder) {
		fwdError(w, r, "rules.runFolderUnavailable", http.StatusNotFound)
		return
	}

	apply, plan, err := h.newRuleRunApplier(userID, folder, rule)
	if err != nil {
		switch {
		case errors.Is(err, errRuleRunCopySelf):
			fwdError(w, r, "rules.runCopySelf", http.StatusUnprocessableEntity)
		case errors.Is(err, errRuleRunTarget):
			fwdError(w, r, "rules.runTarget", http.StatusUnprocessableEntity)
		default:
			http.Error(w, "Run failed", http.StatusInternalServerError)
		}
		return
	}

	release, retry, err := h.ruleRun.acquire(userID)
	if err != nil {
		if errors.Is(err, errRuleRunBusy) {
			fwdError(w, r, "rules.runBusy", http.StatusConflict)
			return
		}
		secs := max(int((retry+time.Second-1)/time.Second), 1)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		fwdError(w, r, "rules.runLimited", http.StatusTooManyRequests)
		return
	}
	defer release()

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(ruleRunWindow))
	ctx, cancel := ruleRunContext(r.Context())
	defer cancel()

	res, err := h.runRule(ctx, userID, rule, ruleRunOptions{Folder: folder, Preview: preview, Apply: apply})
	if err != nil {
		if errors.Is(err, errRuleRunFolder) {
			fwdError(w, r, "rules.runFolderUnavailable", http.StatusNotFound)
			return
		}
		http.Error(w, "Run failed", http.StatusInternalServerError)
		return
	}

	view := templates.RuleRunView{
		Checked: res.Checked, Matched: res.Matched, Changed: res.Changed,
		Skipped: res.Skipped, Failed: res.Failed, Remaining: res.Remaining,
		Cap: res.Cap, Capped: res.Capped, Stopped: res.Stopped,
	}
	for _, s := range res.Samples {
		view.Samples = append(view.Samples, templates.MailSample{
			Subject: s.Subject, From: s.From, Date: time.Unix(s.ReceivedAt, 0).Format("2006-01-02"),
		})
	}
	templ.Handler(templates.RuleRunResult(ruleID, folder, preview, view, ruleToInfo(rule).Actions, plan.HasForward)).ServeHTTP(w, r)
}
