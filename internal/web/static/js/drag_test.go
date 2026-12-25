package js_test

import (
	"strings"
	"testing"
)

// The sidebar outlives the lists, and initDragDrop runs after every htmx swap:
// listeners it added to the folder links piled up, and one drop sent the same
// move once per swap.
func TestDragListenersAreRegisteredOnce(t *testing.T) {
	js := readJS(t, "bongo-mail.js")
	init := funcBody(t, js, "initDragDrop")
	if strings.Contains(init, "addEventListener") {
		t.Error("initDragDrop runs after every swap and must not add listeners")
	}
	if !strings.Contains(init, "msgList._dragInit") {
		t.Error("initDragDrop must leave a list that is set up alone")
	}
	for _, ev := range []string{"dragover", "dragleave", "drop"} {
		if n := strings.Count(js, "\ndocument.addEventListener('"+ev+"'"); n != 1 {
			t.Errorf("%s is handled %d times on the document, want once", ev, n)
		}
	}
}

func TestDraggedMessagesMoveWithTheSelection(t *testing.T) {
	js := readJS(t, "bongo-components.js")
	i := strings.Index(js, "    moveDragged(row, destination) {")
	j := strings.Index(js, "    async _move(")
	if i < 0 || j < i {
		t.Fatal("messageList lacks moveDragged or _move")
	}
	if body := js[i:j]; !strings.Contains(body, "this.selected[key]") || !strings.Contains(body, "_addBulkTargets(params)") || !strings.Contains(body, "addSelectionToParams(params, key)") {
		t.Error("moveDragged must move the selection when the row is part of it, else the row alone")
	}
	move := js[j:]
	move = move[:strings.Index(move, "toggleBulkTag(event) {")]
	if !strings.Contains(move, "if (this.moving) return;") || !strings.Contains(move, "this.moving = false;") {
		t.Error("_move must send one request at a time")
	}
}
