package js_test

import (
	"strings"
	"testing"
)

// In the To me, From my contacts and Mailing lists views a row names its real
// mailbox, and UIDs are only unique within one mailbox. Every per-row action
// must target that mailbox, and the bulk selection must be keyed by it, or two
// messages with the same UID in different folders are acted on together.
func TestHeaderViewActionsTargetTheRowsRealMailbox(t *testing.T) {
	js := readJS(t, "bongo.js")

	// Only rows of a header view carry data-sel-key, so other views are unchanged.
	if am := funcBody(t, js, "actionMailbox"); !strings.Contains(am, "row.dataset.selKey") || !strings.Contains(am, "row.dataset.realMailbox") {
		t.Error("actionMailbox must use the real mailbox only for rows that carry data-sel-key")
	}
	if k := funcBody(t, js, "selectionKey"); !strings.Contains(k, "row.dataset.selKey") {
		t.Error("selectionKey must prefer data-sel-key over the bare UID")
	}
	if a := funcBody(t, js, "addSelectionToParams"); !strings.Contains(a, "'targets'") || !strings.Contains(a, "'uids'") {
		t.Error("a selection key with a mailbox must go to 'targets', a bare UID to 'uids'")
	}
	if m := funcBody(t, js, "selectionMessageId"); !strings.Contains(m, "mailbox:") {
		t.Error("selectionMessageId must build {mailbox, uid} pairs for the tag endpoint")
	}

	for name, body := range map[string]string{
		"deleteRow":       funcBody(t, js, "deleteRow"),
		"context menu":    js[strings.Index(js, "openContextMenu(event"):],
		"keyboard reply":  js[strings.Index(js, "case 'reply':"):],
		"drag and drop":   js[strings.Index(js, "moveDragged(row, destination) {"):],
		"swipe to delete": js[strings.Index(js, "var row2 = this.swipeTarget;"):],
	} {
		if !strings.Contains(body, "actionMailbox(") {
			t.Errorf("%s does not resolve the row's real mailbox", name)
		}
	}

	// The context menu sends the action to the real mailbox but reloads the
	// view that is on screen.
	action := js[strings.Index(js, "    action(act) {"):]
	action = action[:strings.Index(action, "  // Contact editor rows")]
	if !strings.Contains(action, "const mailbox = this.real || view;") {
		t.Error("context menu actions must target the real mailbox")
	}
	if strings.Contains(action, "htmx.ajax('GET', '/mail/' + encodeURIComponent(mailbox)") {
		t.Error("context menu must reload the view, not the real mailbox")
	}

	// The message list keys its selection by data-sel-key.
	list := js[strings.Index(js, "Alpine.data('messageList'"):]
	list = list[:strings.Index(list, "toggleBulkTag(event) {")]
	for _, want := range []string{"selectionKey(row)", "selectionKey(r)", "isSelected(uid, el)", "addSelectionToParams(params, key)"} {
		if !strings.Contains(list, want) {
			t.Errorf("messageList selection lacks %s", want)
		}
	}
}

// A header view posts its bulk actions to the URL it names in data-bulk-url,
// never to /mail/<view name>/bulk, which is a folder's route.
func TestBulkActionUsesTheViewsBulkURL(t *testing.T) {
	js := readJS(t, "bongo.js")
	if b := funcBody(t, js, "bulkURL"); !strings.Contains(b, "bulkUrl") {
		t.Error("bulkURL must read data-bulk-url")
	}
	if n := strings.Count(js, "await fetch(bulkURL(mailbox), {"); n != 3 {
		t.Errorf("both bulkAction copies and _move must post to bulkURL(mailbox); found %d", n)
	}
	if strings.Contains(js, "await fetch('/mail/' + encodeURIComponent(mailbox) + '/bulk'") {
		t.Error("a bulkAction still builds the folder bulk URL by hand")
	}
}

// A list reload must go through listReloadURL, or an action in the unread
// To me view drops the filter.
func TestListReloadsKeepTheListURL(t *testing.T) {
	js := readJS(t, "bongo.js")
	if strings.Contains(js, "htmx.ajax('GET', '/mail/' + encodeURIComponent(") {
		t.Error("a list reload builds its URL by hand; use listReloadURL")
	}
	if b := funcBody(t, js, "listReloadURL"); !strings.Contains(b, "listUrl") {
		t.Error("listReloadURL must read data-list-url")
	}
}

// The search page's Move select posts the chosen folder and the selection to
// the list's bulk URL, then reloads the same list.
func TestBulkMoveSendsDestinationToBulkURL(t *testing.T) {
	js := readJS(t, "bongo.js")
	start := strings.Index(js, "    bulkMove(mailbox) {")
	if start < 0 {
		t.Fatal("messageList has no bulkMove")
	}
	body := js[start:]
	body = body[:strings.Index(body, "toggleBulkTag(event) {")]
	for _, want := range []string{"'destination'", "'action', 'move'", "this.bulkMoveTo", "bulkURL(mailbox)", "_addBulkTargets(", "_bulkDone(", "this.count === 0"} {
		if !strings.Contains(body, want) {
			t.Errorf("bulkMove is missing %s", want)
		}
	}
	// The selection and the reload are shared with bulkAction.
	for helper, wants := range map[string][]string{
		"_addBulkTargets(params) {":        {"addSelectionToParams("},
		"async _bulkDone(resp, mailbox) {": {"listReloadURL(mailbox)"},
	} {
		i := strings.Index(js, helper)
		if i < 0 {
			t.Fatalf("messageList has no %s", helper)
		}
		hb := js[i:]
		hb = hb[:strings.Index(hb, "\n    },")]
		for _, want := range wants {
			if !strings.Contains(hb, want) {
				t.Errorf("%s is missing %s", helper, want)
			}
		}
	}
}
