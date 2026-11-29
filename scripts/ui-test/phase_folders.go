package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// folderTreeJS reads what a person sees on Settings > Folders: per node its
// path, whether it or any ancestor is hidden, its own hidden attribute and the
// aria-expanded value of its toggle.
const folderTreeJS = `JSON.stringify({
  nodes: Array.from(document.querySelectorAll('li[data-folder-node]')).map(function(li) {
    var b = li.querySelector(':scope > [data-folder-tree-toggle]');
    return {
      path: li.getAttribute('data-folder-path'),
      own: li.hidden,
      hidden: li.closest('[hidden]') !== null,
      exp: b ? b.getAttribute('aria-expanded') : ''
    };
  }),
  emptyShown: !document.querySelector('[data-folder-empty]').hidden,
  empty: document.querySelector('[data-folder-empty]').textContent.trim(),
  status: document.querySelector('[role=status]').textContent.trim(),
  one: document.querySelector('[x-data=folderTree]').getAttribute('data-count-one')
})`

type uiFolderNode struct {
	Path   string `json:"path"`
	Own    bool   `json:"own"`
	Hidden bool   `json:"hidden"`
	Exp    string `json:"exp"`
}

type uiFolderState struct {
	Nodes      []uiFolderNode `json:"nodes"`
	EmptyShown bool           `json:"emptyShown"`
	Empty      string         `json:"empty"`
	Status     string         `json:"status"`
	One        string         `json:"one"`
}

func readFolderState(page *rod.Page) (uiFolderState, error) {
	var s uiFolderState
	raw := evalPage(page, folderTreeJS)
	if raw == "" {
		return s, fmt.Errorf("folder tree state unreadable")
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return s, err
	}
	return s, nil
}

// under keeps the nodes at or below prefix (the seeded run folders).
func (s uiFolderState) under(prefix string) []uiFolderNode {
	var out []uiFolderNode
	for _, n := range s.Nodes {
		if n.Path == prefix || strings.HasPrefix(n.Path, prefix+"/") {
			out = append(out, n)
		}
	}
	return out
}

// visibleUnder lists the effectively visible seeded paths.
func (s uiFolderState) visibleUnder(prefix string) string {
	var out []string
	for _, n := range s.under(prefix) {
		if !n.Hidden {
			out = append(out, n.Path)
		}
	}
	return strings.Join(out, ",")
}

// anyVisible reports whether any folder on the page is visible.
func (s uiFolderState) anyVisible() bool {
	for _, n := range s.Nodes {
		if !n.Hidden {
			return true
		}
	}
	return false
}

func (s uiFolderState) expandedUnder(prefix string) string {
	var out []string
	for _, n := range s.under(prefix) {
		if n.Exp != "" {
			out = append(out, n.Path+"="+n.Exp)
		}
	}
	return strings.Join(out, ",")
}

func (s uiFolderState) exp(path string) string {
	for _, n := range s.Nodes {
		if n.Path == path {
			return n.Exp
		}
	}
	return ""
}

func folderSearch(page *rod.Page, q string) error {
	if err := fillInput(page, "#folder-search", q); err != nil {
		return err
	}
	// The filter is synchronous; give the status text binding a tick.
	time.Sleep(100 * time.Millisecond)
	return nil
}

func folderToggle(page *rod.Page, path string) error {
	return click(page, fmt.Sprintf(`li[data-folder-path=%q] > [data-folder-tree-toggle]`, path))
}

func phase14Folders(c *checker, page *rod.Page) {
	fmt.Println("\n--- Phase 14: Settings > Folders search ---")

	// Collect JavaScript exceptions for the whole phase.
	scoped, cancel := page.WithCancel()
	defer cancel()
	var mu sync.Mutex
	var jsErrors []string
	go scoped.EachEvent(func(e *proto.RuntimeExceptionThrown) {
		mu.Lock()
		defer mu.Unlock()
		msg := e.ExceptionDetails.Text
		if e.ExceptionDetails.Exception != nil {
			msg += " " + e.ExceptionDetails.Exception.Description
		}
		jsErrors = append(jsErrors, msg)
	})()

	p := fmt.Sprintf("UITree%d", time.Now().Unix())
	seeded := []string{p, p + "/Alpha", p + "/Beta/Deep", p + "/beta2"}
	defer cleanupFolders(page, seeded)

	for _, name := range seeded {
		if err := nav(page, "/settings/folders"); err != nil {
			c.check("Folders", "Navigate to folders", err)
			return
		}
		if err := fillInput(page, "#new-folder input[name=name]", name); err != nil {
			c.check("Folders", "Create "+name, err)
			return
		}
		if err := click(page, "#new-folder button[type=submit]"); err != nil {
			c.check("Folders", "Create "+name, err)
			return
		}
		waitStable(page)
	}

	// A reload renders the tree fresh, as after any navigation.
	if err := nav(page, "/settings/folders"); err != nil {
		c.check("Folders", "Reload folders page", err)
		return
	}
	waitStable(page)
	c.check("Folders", "Folder tree component initialised", boolErr(
		evalPage(page, `String(!!document.querySelector('[x-data=folderTree]')._x_dataStack)`) == "true"))

	s, err := readFolderState(page)
	if err != nil {
		c.check("Folders", "Read folder tree", err)
		return
	}
	c.check("Folders", "Seeded top level starts expanded, level 2 collapsed", boolErr(
		s.exp(p) == "true" && s.exp(p+"/Beta") == "false"))
	c.check("Folders", "Placeholder parent is rendered", boolErr(
		len(s.under(p)) == 5)) // p, Alpha, Beta (placeholder), Deep, beta2

	// Case-insensitive match keeps and expands ancestors.
	if err := folderSearch(page, "ALPHA"); err != nil {
		c.check("Folders", "Type query", err)
		return
	}
	s, _ = readFolderState(page)
	c.check("Folders", "Search is case-insensitive and keeps the ancestor",
		boolErr(s.visibleUnder(p) == p+","+p+"/Alpha" && s.exp(p) == "true" && !s.EmptyShown &&
			s.Status == strings.Replace(s.One, "%d", "1", 1)))

	// A match below a collapsed branch expands the branch.
	_ = folderSearch(page, "deep")
	s, _ = readFolderState(page)
	c.check("Folders", "Deep match shows and expands every ancestor",
		boolErr(s.visibleUnder(p) == p+","+p+"/Beta,"+p+"/Beta/Deep" && s.exp(p) == "true" && s.exp(p+"/Beta") == "true"))

	// A path substring spanning a placeholder still matches the real child.
	_ = folderSearch(page, "beta/de")
	s, _ = readFolderState(page)
	c.check("Folders", "Search matches the full path",
		boolErr(s.visibleUnder(p) == p+","+p+"/Beta,"+p+"/Beta/Deep"))

	// Zero matches.
	_ = folderSearch(page, "zzzqqq")
	s, _ = readFolderState(page)
	c.check("Folders", "No match hides every folder and shows the empty message",
		boolErr(!s.anyVisible() && s.EmptyShown && s.Status == s.Empty && s.Empty != ""))

	// Clearing restores the state from before the search.
	_ = folderSearch(page, "")
	for _, clearWith := range []string{"empty", "escape"} {
		if err := nav(page, "/settings/folders"); err != nil {
			c.check("Folders", "Reload before restore", err)
			return
		}
		waitStable(page)
		if err := folderToggle(page, p+"/Beta"); err != nil {
			c.check("Folders", "Open Beta", err)
			return
		}
		if err := folderToggle(page, p); err != nil {
			c.check("Folders", "Close top level", err)
			return
		}
		before, _ := readFolderState(page)
		_ = folderSearch(page, "deep")
		_ = folderSearch(page, "dee")
		switch clearWith {
		case "empty":
			_ = folderSearch(page, "")
		default:
			if err := click(page, "#folder-search"); err == nil {
				_ = page.Keyboard.Type(input.Escape)
			}
		}
		time.Sleep(100 * time.Millisecond)
		after, _ := readFolderState(page)
		allShown := true
		for _, n := range after.Nodes {
			if n.Own {
				allShown = false
			}
		}
		c.check("Folders", fmt.Sprintf("Clearing the search (%s) restores the pre-search expand state", clearWith),
			boolErr(before.exp(p) == "false" && before.exp(p+"/Beta") == "true" &&
				after.expandedUnder(p) == before.expandedUnder(p) && allShown && !after.EmptyShown && after.Status == ""))
	}

	mu.Lock()
	errs := append([]string(nil), jsErrors...)
	mu.Unlock()
	var err2 error
	if len(errs) > 0 {
		err2 = fmt.Errorf("javascript exceptions: %v", errs)
	}
	c.check("Folders", "No JavaScript exceptions on the folders page", err2)
}

// cleanupFolders deletes the folders the phase created. A failure is not a
// test failure: the dev server is ephemeral.
func cleanupFolders(page *rod.Page, names []string) {
	for _, name := range names {
		if err := nav(page, "/settings/folders/delete?folder="+url.QueryEscape(name)); err != nil {
			continue
		}
		if err := click(page, "form[action='/settings/folders/delete'] button[type=submit]"); err != nil {
			continue
		}
		waitStable(page)
	}
}
