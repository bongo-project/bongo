package i18n

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// TestI18nCoverage ensures every t(ctx, "key") call in .templ files has a
// corresponding entry in en.json, and every en.json key is used in at least
// one template. This prevents stale or missing translations.
func TestI18nCoverage(t *testing.T) {
	templDir := filepath.Join("..", "web", "templates")
	messagesDir := "messages"

	// 1. Extract all message IDs from .templ files.
	templIDs := extractTemplMessageIDs(t, templDir)
	if len(templIDs) == 0 {
		t.Fatal("no t(ctx, ...) calls found in .templ files")
	}

	// 2. Load en.json keys.
	enKeys := loadJSONKeys(t, filepath.Join(messagesDir, "en.json"))
	if len(enKeys) == 0 {
		t.Fatal("en.json has no keys")
	}

	// 3. Check every template ID exists in en.json.
	enSet := toSet(enKeys)
	var missing []string
	for _, id := range templIDs {
		if !enSet[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("message IDs used in templates but missing from en.json (%d):\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}

	// 4. Every offered locale has exactly the keys of en.json, and each
	// translation keeps the placeholders of the English text. The list comes
	// from AvailableLocales, so a new locale is covered by adding it there.
	en := loadCatalogue(t, "en")
	for _, l := range AvailableLocales() {
		if l.Code == "en" {
			continue
		}
		msgs := loadCatalogue(t, l.Code)
		var locMissing, extra, mismatched []string
		for key, enText := range en {
			text, ok := msgs[key]
			if !ok {
				locMissing = append(locMissing, key)
				continue
			}
			if want, got := placeholders(enText), placeholders(text); !slices.Equal(want, got) {
				mismatched = append(mismatched, fmt.Sprintf("%s: en %v, %s %v", key, want, l.Code, got))
			}
		}
		for key := range msgs {
			if _, ok := en[key]; !ok {
				extra = append(extra, key)
			}
		}
		for _, list := range []struct {
			what string
			keys []string
		}{
			{"missing keys present in en.json", locMissing},
			{"keys absent from en.json", extra},
			{"placeholders that differ from en.json", mismatched},
		} {
			if len(list.keys) > 0 {
				sort.Strings(list.keys)
				t.Errorf("%s (%s): %s (%d):\n  %s", l.Code, fileName(l.Code), list.what, len(list.keys), strings.Join(list.keys, "\n  "))
			}
		}
	}

	// 5. Every catalogue in messages/ is an offered locale, so a file added
	// without its AvailableLocales entry is not silently never loaded.
	files, err := filepath.Glob(filepath.Join(messagesDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, l := range AvailableLocales() {
		offered[filepath.FromSlash(fileName(l.Code))] = true
	}
	for _, f := range files {
		if !offered[f] {
			t.Errorf("%s has no AvailableLocales entry", f)
		}
	}
}

// placeholderRegex matches the Sprintf verbs and go-i18n template fields the
// catalogues use.
var placeholderRegex = regexp.MustCompile(`%(?:\[\d+\])?[-+# 0-9.]*[sdvqfx%]|\{\{\s*\.[A-Za-z_][A-Za-z0-9_]*\s*\}\}`)

// placeholders returns the sorted placeholders in text, with spacing inside
// template fields removed.
func placeholders(text string) []string {
	found := placeholderRegex.FindAllString(text, -1)
	for i, p := range found {
		found[i] = strings.ReplaceAll(p, " ", "")
	}
	sort.Strings(found)
	return found
}

// loadCatalogue reads the catalogue of an offered locale code.
func loadCatalogue(t *testing.T, code string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(fileName(code)))
	if err != nil {
		t.Fatalf("reading catalogue of %s: %v", code, err)
	}
	var msgs map[string]string
	if err := json.Unmarshal(raw, &msgs); err != nil {
		t.Fatalf("parsing catalogue of %s: %v", code, err)
	}
	return msgs
}

func TestKnownUserFacingStringsAreLocalized(t *testing.T) {
	checks := []struct {
		path string
		text string
	}{
		{filepath.Join("..", "web", "templates", "mailbox.templ"), "Scan for spam"},
		{filepath.Join("..", "web", "templates", "mailbox.templ"), "Tag name"},
		{filepath.Join("..", "web", "templates", "components.templ"), "Tag..."},
		{filepath.Join("..", "web", "templates", "components.templ"), "Add</button>"},
		{filepath.Join("..", "web", "templates", "components.templ"), "Remove</button>"},
		{filepath.Join("..", "web", "templates", "rules.templ"), "Press Enter or comma to add each tag."},
	}
	for _, script := range []string{"bongo.js", "bongo-components.js", "bongo-mail.js", "bongo-pages.js"} {
		path := filepath.Join("..", "web", "static", "js", script)
		checks = append(checks,
			struct{ path, text string }{path, "Keyboard Shortcuts"},
			struct{ path, text string }{path, "Failed to create tag."},
		)
	}

	var hardcoded []string
	for _, check := range checks {
		data, err := os.ReadFile(check.path)
		if err != nil {
			t.Fatalf("reading %s: %v", check.path, err)
		}
		if strings.Contains(string(data), check.text) {
			hardcoded = append(hardcoded, check.path+": "+check.text)
		}
	}

	if len(hardcoded) > 0 {
		t.Fatalf("known user-facing strings are still hard-coded instead of translated:\n  %s", strings.Join(hardcoded, "\n  "))
	}
}

var tCallRegex = regexp.MustCompile(`t\(ctx,\s*"([^"]+)"\)`)

func extractTemplMessageIDs(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading templates dir: %v", err)
	}

	seen := make(map[string]bool)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".templ") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("reading %s: %v", entry.Name(), err)
		}

		matches := tCallRegex.FindAllSubmatch(data, -1)
		for _, match := range matches {
			seen[string(match[1])] = true
		}
	}

	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func loadJSONKeys(t *testing.T, path string) []string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}

	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestLocaleKeyParity requires every catalogue to carry exactly the keys of
// en.json: a key missing from de, fr or es falls back to English at run time,
// and a key present only in a translation is dead text.
func TestLocaleKeyParity(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("messages", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no catalogues found: %v", err)
	}
	enKeys := loadJSONKeys(t, filepath.Join("messages", "en.json"))
	enSet := toSet(enKeys)
	for _, f := range files {
		name := filepath.Base(f)
		if name == "en.json" {
			continue
		}
		keys := loadJSONKeys(t, f)
		set := toSet(keys)
		for _, k := range enKeys {
			if !set[k] {
				t.Errorf("%s lacks key %q present in en.json", name, k)
			}
		}
		for _, k := range keys {
			if !enSet[k] {
				t.Errorf("%s has key %q absent from en.json", name, k)
			}
		}
	}
}

func toSet(items []string) map[string]bool {
	s := make(map[string]bool, len(items))
	for _, item := range items {
		s[item] = true
	}
	return s
}

// TestEditorI18nKeysResolveInAllLocales asserts that the new editor.* and
// compose.bodyMode* keys are present and non-empty in every supported locale.
// A key is considered "unresolved" when T() returns the key ID itself (the
// fallback for missing translations).
func TestEditorI18nKeysResolveInAllLocales(t *testing.T) {
	inst := NewI18n("en")

	keys := []string{
		"editor.bold",
		"editor.italic",
		"editor.insertLink",
		"editor.textColour",
		"editor.insertImage",
		"editor.toggleSource",
		"editor.toggleVisual",
		"editor.editorLabel",
		"editor.sourceLabel",
		"compose.bodyModePlain",
		"compose.bodyModeRich",
		"compose.attach",
		"compose.editRecipients",
		"compose.filesSummary",
	}
	for _, l := range AvailableLocales() {
		locale := l.Code
		for _, key := range keys {
			got := inst.T(locale, key)
			if got == "" || got == key {
				t.Errorf("locale %s: T(%q) = %q (unresolved or empty — add this key to %s.json)", locale, key, got, locale)
			}
		}
	}
}
