package handlers

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/go-rod/rod"
)

const searchListReadyJS = `() => { const r = document.querySelector('[x-data=messageList]'); return !!(r && r._x_dataStack); }`

// selectAllStateJS clicks the given row checkboxes (by index on the page, or
// -1 for the select-all-results button, -2 for the header checkbox), lets
// Alpine settle, and reports what a person sees.
const selectAllStateJS = `async (clicks) => {
  const rows = [...document.querySelectorAll('.msg-list .msg-row[data-uid] .msg-check')];
  const button = document.querySelector('.select-all-results');
  for (const i of clicks) {
    if (i === -1) button.click();
    else if (i === -2) document.querySelector('.mail-head .tool-check').click();
    else rows[i].click();
  }
  await new Promise(r => setTimeout(r, 0));
  await new Promise(r => requestAnimationFrame(() => r()));
  const bar = document.querySelector('.bulk-toolbar');
  return JSON.stringify({
    rows: rows.length,
    checked: rows.filter(c => c.checked).length,
    offered: !button.hidden,
    label: button.textContent.trim(),
    selected: bar.hidden ? '' : bar.querySelector('span').textContent.trim()
  });
}`

type selectAllState struct {
	Rows     int    `json:"rows"`
	Checked  int    `json:"checked"`
	Offered  bool   `json:"offered"`
	Label    string `json:"label"`
	Selected string `json:"selected"`
}

func clickAndRead(t *testing.T, p *rod.Page, clicks ...int) selectAllState {
	t.Helper()
	if clicks == nil {
		clicks = []int{}
	}
	res, err := p.Eval(selectAllStateJS, clicks)
	if err != nil {
		t.Fatalf("clicks %v: %v", clicks, err)
	}
	var s selectAllState
	if err := json.Unmarshal([]byte(res.Value.Str()), &s); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	return s
}

// TestSearchSelectAllBrowser drives the real search page in a browser: the
// offer to select every result appears only once every row of the page is
// selected, names the result count, and is withdrawn by any change of
// selection.
func TestSearchSelectAllBrowser(t *testing.T) {
	f := newSearchFixture(t)
	const total = searchResultsPerPage + 1
	for i := range total {
		f.seed("user1", "INBOX", fmt.Sprintf("m%02d", i), int64(100+i))
	}
	p := openBrowserPage(t, f.srouter, "/search?q=zebra", searchListReadyJS)

	allButLast := make([]int, searchResultsPerPage-1)
	for i := range allButLast {
		allButLast[i] = i
	}
	wantLabel := fmt.Sprintf("Select all %d results", total)
	steps := []struct {
		name     string
		clicks   []int
		checked  int
		offered  bool
		selected string
	}{
		{"nothing selected", nil, 0, false, ""},
		{"all rows but one", allButLast, searchResultsPerPage - 1, false, fmt.Sprintf("%d selected", searchResultsPerPage-1)},
		{"every row of the page", []int{searchResultsPerPage - 1}, searchResultsPerPage, true, fmt.Sprintf("%d selected", searchResultsPerPage)},
		{"every result chosen", []int{-1}, searchResultsPerPage, false, fmt.Sprintf("All %d results selected", total)},
		{"one row cleared drops every result", []int{0}, searchResultsPerPage - 1, false, fmt.Sprintf("%d selected", searchResultsPerPage-1)},
		{"header checkbox selects the page again", []int{-2}, searchResultsPerPage, true, fmt.Sprintf("%d selected", searchResultsPerPage)},
		{"header checkbox clears it", []int{-2}, 0, false, ""},
	}
	for _, st := range steps {
		s := clickAndRead(t, p, st.clicks...)
		if s.Rows != searchResultsPerPage {
			t.Fatalf("%s: page shows %d rows, want %d", st.name, s.Rows, searchResultsPerPage)
		}
		if s.Checked != st.checked || s.Offered != st.offered || s.Selected != st.selected {
			t.Errorf("%s: checked=%d offered=%v selected=%q, want %d %v %q",
				st.name, s.Checked, s.Offered, s.Selected, st.checked, st.offered, st.selected)
		}
		if s.Label != wantLabel {
			t.Errorf("%s: button label %q, want %q", st.name, s.Label, wantLabel)
		}
	}
}
