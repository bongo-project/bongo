package js_test

import (
	"strings"
	"testing"
)

// Select-all across pages sends all=1 and no targets, and the choice must not
// outlive the selection it was made on, or a later action would silently reach
// every result.
func TestSelectAllResultsIsClearedWithTheSelection(t *testing.T) {
	js := readJS(t, "bongo-components.js")
	list := js[strings.Index(js, "Alpine.data('messageList'"):]

	for _, want := range []string{"selectAllResults()", "canSelectAllResults()", "selectAllLabel()", "params.set('all', '1')", "allResults: false"} {
		if !strings.Contains(list, want) {
			t.Errorf("messageList lacks %s", want)
		}
	}
	between := func(from, to string) string {
		i := strings.Index(list, from)
		if i < 0 {
			t.Fatalf("messageList has no %s", from)
		}
		rest := list[i:]
		if j := strings.Index(rest[len(from):], to); j >= 0 {
			return rest[:len(from)+j]
		}
		return rest
	}
	if body := between("_updateCount()", "_resultTotal()"); !strings.Contains(body, "this.allResults = false") {
		t.Error("a change of selection must clear allResults")
	}
	if body := between("deselectAll()", "isSelected("); !strings.Contains(body, "this.allResults = false") {
		t.Error("deselectAll must clear allResults")
	}
	if body := between("_addBulkTargets(params)", "_bulkDone("); !strings.Contains(body, "return") || strings.Index(body, "params.set('all', '1')") > strings.Index(body, "return") {
		t.Error("all=1 must be sent without any target")
	}
	for _, name := range []string{"async bulkAction(", "async bulkMove("} {
		if body := between(name, "bulkMove("); name == "async bulkAction(" && !strings.Contains(body, "_addBulkTargets") {
			t.Error("bulkAction must name its targets through _addBulkTargets")
		}
	}
	if !strings.Contains(between("async bulkMove(", "toggleBulkTag("), "_addBulkTargets") {
		t.Error("bulkMove must name its targets through _addBulkTargets")
	}
	// The page-1 reload after an all-results action is the search's own list
	// key, never a rewrite of the page URL.
	if body := between("_bulkDone(", "_confirmAllDelete("); !strings.Contains(body, "url = mailbox") || strings.Contains(body, "page=") {
		t.Error("after an all-results action the list must reload from its search key")
	}
}

// A delete of every search result asks first, with the count and the Trash
// warning from data-confirm-delete-all-format, and only for that case.
func TestSelectAllResultsDeleteAsksFirst(t *testing.T) {
	js := readJS(t, "bongo-components.js")
	list := js[strings.Index(js, "Alpine.data('messageList'"):]
	i := strings.Index(list, "_confirmAllDelete(action) {")
	if i < 0 {
		t.Fatal("messageList has no _confirmAllDelete")
	}
	body := list[i : i+strings.Index(list[i:], "async bulkAction(")]
	for _, want := range []string{"!this.allResults || action !== 'delete'", "dataset.confirmDeleteAllFormat", "window.confirm(", "this._resultTotal()"} {
		if !strings.Contains(body, want) {
			t.Errorf("_confirmAllDelete lacks %s", want)
		}
	}
	j := strings.Index(list, "async bulkAction(")
	action := list[j : j+strings.Index(list[j:], "fetch(")]
	if !strings.Contains(action, "if (!this._confirmAllDelete(action)) return;") {
		t.Error("bulkAction must ask before it posts an all-results delete")
	}
}
