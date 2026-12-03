package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"

	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/static"
	"github.com/bongo-project/bongo/internal/web/templates"
)

// folderTreeStateJS reads what a person sees: per node its path, whether the
// node's own hidden attribute is set, whether it is hidden through any hidden
// ancestor, and the aria-expanded value of its toggle.
const folderTreeStateJS = `() => JSON.stringify({
  nodes: [...document.querySelectorAll('li[data-folder-node]')].map(li => {
    const b = li.querySelector(':scope > [data-folder-tree-toggle]');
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

const folderTreeReadyJS = `() => { const r = document.querySelector('[x-data=folderTree]'); return !!(r && r._x_dataStack); }`

type folderTreeNodeState struct {
	Path   string `json:"path"`
	Own    bool   `json:"own"`
	Hidden bool   `json:"hidden"`
	Exp    string `json:"exp"`
}

type folderTreeState struct {
	Nodes      []folderTreeNodeState `json:"nodes"`
	EmptyShown bool                  `json:"emptyShown"`
	Empty      string                `json:"empty"`
	Status     string                `json:"status"`
	One        string                `json:"one"`
}

func (s folderTreeState) node(t *testing.T, path string) folderTreeNodeState {
	t.Helper()
	for _, n := range s.Nodes {
		if n.Path == path {
			return n
		}
	}
	t.Fatalf("node %q not on the page", path)
	return folderTreeNodeState{}
}

// visible lists the effectively visible paths, in page order.
func (s folderTreeState) visible() []string {
	var out []string
	for _, n := range s.Nodes {
		if !n.Hidden {
			out = append(out, n.Path)
		}
	}
	return out
}

// expanded maps each toggle's path to its aria-expanded value.
func (s folderTreeState) expanded() map[string]string {
	m := map[string]string{}
	for _, n := range s.Nodes {
		if n.Exp != "" {
			m[n.Path] = n.Exp
		}
	}
	return m
}

func folderTreeFixture() []templates.FolderShareFolder {
	names := []string{
		"INBOX", "Sent", "Projects", "Projects/Alpha", "Projects/Beta",
		"Projects/Beta/Deep", "Archive/2024/Q1", "Notes",
	}
	out := make([]templates.FolderShareFolder, len(names))
	for i, n := range names {
		out[i] = templates.FolderShareFolder{Name: n}
	}
	return out
}

// folderTreeBrowser serves the real page behind the real security headers and
// opens it in a locally installed Chrome. It skips when none is installed and
// never downloads one.
func folderTreeBrowser(t *testing.T) *rod.Page {
	t.Helper()
	folders := folderTreeFixture()
	page := templates.FolderSharePage(templates.FolderSharePageData{
		Folders: folders,
		Tree:    buildFolderTree(folders),
		Email:   "a@example.test",
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		ctx := middleware.WithLocale(r.Context(), "en")
		if err := page.Render(ctx, w); err != nil {
			t.Errorf("render: %v", err)
		}
	})
	return openBrowserPage(t, mux, "/", folderTreeReadyJS)
}

// openBrowserPage serves pages and the static files behind the real security
// headers, opens path in a locally installed headless Chrome and waits until
// readyJS returns true. Any JavaScript exception on the page fails the test.
// It skips in short mode or when no Chrome is installed, and never downloads
// one.
func openBrowserPage(t *testing.T, pages http.Handler, path, readyJS string) *rod.Page {
	t.Helper()
	if testing.Short() {
		t.Skip("browser test skipped in short mode")
	}
	bin, ok := launcher.LookPath()
	if !ok {
		t.Skip("no Chrome/Chromium binary found; this browser test needs one (it never downloads a browser)")
	}

	mux := http.NewServeMux()
	mux.Handle("/", pages)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static.Files)))
	srv := httptest.NewServer(middleware.SecurityHeaders()(mux))
	t.Cleanup(srv.Close)

	l := launcher.New().Bin(bin).Headless(true).Leakless(false).Set("no-sandbox")
	controlURL, err := l.Launch()
	if err != nil {
		t.Skipf("cannot launch %s: %v", bin, err)
	}
	browser := rod.New().ControlURL(controlURL)
	if err := browser.Connect(); err != nil {
		t.Skipf("cannot connect to %s: %v", bin, err)
	}
	t.Cleanup(func() {
		_ = browser.Close()
		l.Kill()
		l.Cleanup() // removes the throwaway profile directory
	})

	p, err := browser.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatalf("open page: %v", err)
	}
	p = p.Timeout(30 * time.Second)

	var mu sync.Mutex
	var jsErrors []string
	go p.EachEvent(func(e *proto.RuntimeExceptionThrown) {
		mu.Lock()
		defer mu.Unlock()
		msg := e.ExceptionDetails.Text
		if e.ExceptionDetails.Exception != nil {
			msg += " " + e.ExceptionDetails.Exception.Description
		}
		jsErrors = append(jsErrors, msg)
	})()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if len(jsErrors) > 0 {
			t.Errorf("javascript errors on the page: %v", jsErrors)
		}
	})

	if err := p.Navigate(srv.URL + path); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if err := p.WaitLoad(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := p.Wait(rod.Eval(readyJS)); err != nil {
		t.Fatalf("alpine did not initialise the page: %v", err)
	}
	return p
}

func readFolderTree(t *testing.T, p *rod.Page) folderTreeState {
	t.Helper()
	res, err := p.Eval(folderTreeStateJS)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var s folderTreeState
	if err := json.Unmarshal([]byte(res.Value.Str()), &s); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	return s
}

// typeQuery replaces the search text by typing, so the real input event fires.
func typeQuery(t *testing.T, p *rod.Page, q string) {
	t.Helper()
	el, err := p.Element("#folder-search")
	if err != nil {
		t.Fatalf("search box: %v", err)
	}
	if err := el.Focus(); err != nil {
		t.Fatalf("focus: %v", err)
	}
	if err := el.SelectAllText(); err != nil {
		t.Fatalf("select: %v", err)
	}
	if err := p.Keyboard.Type(input.Backspace); err != nil {
		t.Fatalf("backspace: %v", err)
	}
	if q != "" {
		if err := el.Input(q); err != nil {
			t.Fatalf("type %q: %v", q, err)
		}
	}
}

func clickToggle(t *testing.T, p *rod.Page, path string) {
	t.Helper()
	el, err := p.Element(fmt.Sprintf(`li[data-folder-path=%q] > [data-folder-tree-toggle]`, path))
	if err != nil {
		t.Fatalf("toggle for %q: %v", path, err)
	}
	if err := el.Click(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatalf("click toggle %q: %v", path, err)
	}
}

func TestFolderTreeBrowser(t *testing.T) {
	p := folderTreeBrowser(t)

	initial := readFolderTree(t, p)

	t.Run("initial state", func(t *testing.T) {
		exp := initial.expanded()
		if exp["Projects"] != "true" || exp["Archive"] != "true" {
			t.Errorf("top level branches should start expanded: %v", exp)
		}
		if exp["Projects/Beta"] != "false" || exp["Archive/2024"] != "false" {
			t.Errorf("level 2 branches should start collapsed: %v", exp)
		}
		if !initial.node(t, "Projects/Beta/Deep").Hidden {
			t.Error("Deep should be hidden under the collapsed Beta")
		}
		if initial.EmptyShown || initial.Status != "" {
			t.Errorf("empty message %v or status %q before any search", initial.EmptyShown, initial.Status)
		}
	})

	one := func(s folderTreeState) string { return strings.Replace(s.One, "%d", "1", 1) }
	cases := []struct {
		name    string
		query   string
		visible []string
		open    map[string]string // expected aria-expanded for these toggles
		empty   bool
		plural  bool
	}{
		{
			name: "case-insensitive match keeps ancestors", query: "ALPHA",
			visible: []string{"Projects", "Projects/Alpha"},
			open:    map[string]string{"Projects": "true"},
		},
		{
			name: "deep match expands a collapsed branch", query: "deep",
			visible: []string{"Projects", "Projects/Beta", "Projects/Beta/Deep"},
			open:    map[string]string{"Projects": "true", "Projects/Beta": "true"},
		},
		{
			name: "placeholder ancestors of a match are shown and expanded", query: "q1",
			visible: []string{"Archive", "Archive/2024", "Archive/2024/Q1"},
			open:    map[string]string{"Archive": "true", "Archive/2024": "true"},
		},
		{
			name: "substring of the full path", query: "projects/b",
			visible: []string{"Projects", "Projects/Beta", "Projects/Beta/Deep"},
			open:    map[string]string{"Projects": "true", "Projects/Beta": "true"},
			plural:  true,
		},
		{
			name: "a placeholder's own name matches through its real descendant", query: "2024",
			visible: []string{"Archive", "Archive/2024", "Archive/2024/Q1"},
			open:    map[string]string{"Archive": "true", "Archive/2024": "true"},
		},
		{
			name: "no match shows the empty message", query: "zzz",
			empty: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			typeQuery(t, p, tc.query)
			s := readFolderTree(t, p)
			if got := s.visible(); fmt.Sprint(got) != fmt.Sprint(tc.visible) {
				t.Errorf("visible after %q = %v, want %v", tc.query, got, tc.visible)
			}
			for path, want := range tc.open {
				if got := s.expanded()[path]; got != want {
					t.Errorf("aria-expanded of %q = %q, want %q", path, got, want)
				}
			}
			if s.EmptyShown != tc.empty {
				t.Errorf("empty message shown = %v, want %v", s.EmptyShown, tc.empty)
			}
			switch {
			case tc.empty:
				if s.Empty == "" || s.Status != s.Empty {
					t.Errorf("status %q should equal the empty message %q", s.Status, s.Empty)
				}
			case tc.plural:
				if s.Status == "" || s.Status == one(s) {
					t.Errorf("two matches should use the plural text, got %q", s.Status)
				}
			default:
				if s.Status != one(s) {
					t.Errorf("status = %q, want %q", s.Status, one(s))
				}
			}
			typeQuery(t, p, "")
		})
	}

	// Clearing the search puts back the state from before it, whichever way
	// the search is left, and the snapshot is taken once per search.
	clears := []struct {
		name  string
		clear func(t *testing.T)
	}{
		{"empty the box", func(t *testing.T) { typeQuery(t, p, "") }},
		{"escape", func(t *testing.T) {
			if err := p.Keyboard.Type(input.Escape); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range clears {
		t.Run("restore after "+tc.name, func(t *testing.T) {
			if err := p.Reload(); err != nil {
				t.Fatal(err)
			}
			if err := p.Wait(rod.Eval(folderTreeReadyJS)); err != nil {
				t.Fatal(err)
			}
			clickToggle(t, p, "Projects/Beta") // open
			clickToggle(t, p, "Projects")      // close
			before := readFolderTree(t, p)
			if be := before.expanded(); be["Projects"] != "false" || be["Projects/Beta"] != "true" || be["Archive"] != "true" {
				t.Fatalf("setup toggles did not take: %v", be)
			}

			typeQuery(t, p, "deep")
			if mid := readFolderTree(t, p); mid.expanded()["Projects"] != "true" {
				t.Fatalf("search did not expand Projects: %v", mid.expanded())
			}
			// A keystroke later the snapshot must still be the pre-search one.
			typeQuery(t, p, "dee")
			tc.clear(t)

			after := readFolderTree(t, p)
			if fmt.Sprint(after.expanded()) != fmt.Sprint(before.expanded()) {
				t.Errorf("expand state after clearing = %v, want %v", after.expanded(), before.expanded())
			}
			for _, n := range after.Nodes {
				if n.Own {
					t.Errorf("%q still hidden after clearing", n.Path)
				}
			}
			if after.EmptyShown || after.Status != "" {
				t.Errorf("empty %v / status %q after clearing", after.EmptyShown, after.Status)
			}
		})
	}
}
