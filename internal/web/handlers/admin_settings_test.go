package handlers

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/settings"
)

const storedSecretMarker = "stored-secret-marker-zz9"

// fakeEditor is a SettingsEditor that records what the handler sends.
type fakeEditor struct {
	fields    []settings.Field
	saveErr   error
	calls     int
	gotArea   string
	gotAdmin  string
	gotValues map[string]string
	gotClear  []string
}

func (f *fakeEditor) Effective(area string) ([]settings.Field, error) {
	f.calls++
	return f.fields, nil
}

func (f *fakeEditor) Save(area, adminID string, values map[string]string, clear []string) error {
	f.calls++
	f.gotArea, f.gotAdmin, f.gotValues, f.gotClear = area, adminID, values, clear
	return f.saveErr
}

func rspamdFields() []settings.Field {
	return []settings.Field{
		{Key: "enabled", Kind: "bool", Value: "false"},
		{Key: "url", Kind: "text", Value: "http://localhost:11334"},
		{Key: "timeout", Kind: "text", Value: "5s"},
		{Key: "password", Kind: "text", Secret: true, SecretSet: true},
	}
}

func settingsHandler(f *fakeEditor) *AdminSettingsHandler {
	return NewAdminSettingsHandler(func() SettingsEditor { return f }, discardLogger())
}

func settingsGet(h *AdminSettingsHandler, path string, mut func(*http.Request, string) *http.Request) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r = mut(r, "g1")
	w := httptest.NewRecorder()
	if path == "/admin/settings" {
		h.Index(w, r)
	} else {
		h.Show("rspamd")(w, r)
	}
	return w
}

func settingsPost(h *AdminSettingsHandler, form url.Values, mut func(*http.Request, string) *http.Request) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/admin/settings/rspamd", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r = mut(r, "g1")
	w := httptest.NewRecorder()
	h.Save("rspamd")(w, r)
	return w
}

func TestAdminSettings_DomainAdminRefusedEverywhere(t *testing.T) {
	f := &fakeEditor{fields: rspamdFields()}
	h := settingsHandler(f)
	for _, tc := range []struct {
		name string
		do   func() *httptest.ResponseRecorder
	}{
		{"index", func() *httptest.ResponseRecorder { return settingsGet(h, "/admin/settings", withDomainAdmin1) }},
		{"area", func() *httptest.ResponseRecorder { return settingsGet(h, "/admin/settings/rspamd", withDomainAdmin1) }},
		{"post", func() *httptest.ResponseRecorder {
			return settingsPost(h, url.Values{"enabled": {"true"}}, withDomainAdmin1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w := tc.do(); w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", w.Code)
			}
		})
	}
	if f.calls != 0 {
		t.Errorf("the service was called %d times for a domain admin", f.calls)
	}
}

func TestAdminSettings_IndexListsEveryArea(t *testing.T) {
	h := settingsHandler(&fakeEditor{})
	w := settingsGet(h, "/admin/settings", withGlobalAdmin)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	for _, a := range []string{"antispam_builtin", "rspamd", "spamassassin", "clamav", "dnsbl", "greylisting"} {
		if !strings.Contains(w.Body.String(), `href="/admin/settings/`+a+`"`) {
			t.Errorf("no link to %s", a)
		}
	}
}

func TestAdminSettings_FileSetFieldIsReadOnly(t *testing.T) {
	fields := rspamdFields()
	fields[1].FromFile = true
	h := settingsHandler(&fakeEditor{fields: fields})
	w := settingsGet(h, "/admin/settings/rspamd", withGlobalAdmin)
	body := w.Body.String()
	if !strings.Contains(body, "set in the configuration file") {
		t.Error("the set-in-file note is missing")
	}
	if !strings.Contains(body, `disabled`) || !strings.Contains(body, "http://localhost:11334") {
		t.Errorf("file-set value not rendered disabled:\n%s", body)
	}
}

func TestAdminSettings_SecretNeverRendered(t *testing.T) {
	fields := rspamdFields()
	fields[3].Value = storedSecretMarker // a faulty editor must still not reach the page
	f := &fakeEditor{fields: fields}
	h := settingsHandler(f)

	w := settingsGet(h, "/admin/settings/rspamd", withGlobalAdmin)
	if strings.Contains(w.Body.String(), storedSecretMarker) {
		t.Error("the stored credential reached the page")
	}
	if !strings.Contains(w.Body.String(), `type="password"`) || !strings.Contains(w.Body.String(), `autocomplete="new-password"`) {
		t.Error("password input missing")
	}

	f.saveErr = &settings.FieldError{Area: "rspamd", Field: "url", Code: settings.CodeInvalidURL}
	w = settingsPost(h, url.Values{"url": {"nope"}, "password": {"hunter2-secret"}}, withGlobalAdmin)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "hunter2-secret") {
		t.Error("the submitted password was echoed on the error path")
	}
}

func TestAdminSettings_BuildsValuesAndClear(t *testing.T) {
	tests := []struct {
		name       string
		form       url.Values
		wantValues map[string]string
		wantClear  []string
	}{
		{"unchanged sends nothing", url.Values{"enabled": {"false"}, "url": {"http://localhost:11334"}, "timeout": {"5s"}, "password": {""}}, map[string]string{}, nil},
		{"bool off is sent", url.Values{"enabled": {"true"}}, map[string]string{"enabled": "true"}, nil},
		{"empty password keeps the stored one", url.Values{"timeout": {"9s"}, "password": {""}}, map[string]string{"timeout": "9s"}, nil},
		{"typed password is sent", url.Values{"password": {"pw-1"}}, map[string]string{"password": "pw-1"}, nil},
		{"clear wins over a typed password", url.Values{"password": {"pw-1"}, "clear_password": {"1"}}, map[string]string{}, []string{"password"}},
		{"use the default", url.Values{"clear_url": {"1"}}, map[string]string{}, []string{"url"}},
		{"a key the form does not know is ignored", url.Values{"bogus": {"x"}}, map[string]string{}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeEditor{fields: rspamdFields()}
			w := settingsPost(settingsHandler(f), tc.form, withGlobalAdmin)
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin/settings/rspamd?saved=1" {
				t.Fatalf("status %d location %q", w.Code, w.Header().Get("Location"))
			}
			if f.gotArea != "rspamd" || f.gotAdmin != "g1" {
				t.Errorf("area %q admin %q", f.gotArea, f.gotAdmin)
			}
			if !reflect.DeepEqual(f.gotValues, tc.wantValues) {
				t.Errorf("values = %v, want %v", f.gotValues, tc.wantValues)
			}
			if !reflect.DeepEqual(f.gotClear, tc.wantClear) {
				t.Errorf("clear = %v, want %v", f.gotClear, tc.wantClear)
			}
		})
	}
}

func TestAdminSettings_FileKeyPostReachesTheStore(t *testing.T) {
	fields := rspamdFields()
	fields[1].FromFile = true
	f := &fakeEditor{fields: fields, saveErr: &settings.FieldError{Area: "rspamd", Field: "url", Code: settings.CodeSetInFile}}
	w := settingsPost(settingsHandler(f), url.Values{"url": {"http://evil.example"}}, withGlobalAdmin)
	if f.gotValues["url"] != "http://evil.example" {
		t.Errorf("the crafted value was filtered in the handler: %v", f.gotValues)
	}
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "set in the configuration file") {
		t.Errorf("status %d body %s", w.Code, w.Body.String())
	}
}

func TestAdminSettings_FieldErrorRendersLabelAndKeepsValues(t *testing.T) {
	f := &fakeEditor{fields: rspamdFields(), saveErr: &settings.FieldError{Area: "rspamd", Field: "timeout", Code: settings.CodeInvalidDuration}}
	w := settingsPost(settingsHandler(f), url.Values{"timeout": {"soon"}, "enabled": {"true"}}, withGlobalAdmin)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()
	want := i18n.T("en", "adminSettings.field.rspamd.timeout") + ": " + i18n.T("en", "adminSettings.err."+settings.CodeInvalidDuration)
	if !strings.Contains(body, want) {
		t.Errorf("error %q missing from:\n%s", want, body)
	}
	if !strings.Contains(body, `value="soon"`) {
		t.Error("submitted value not kept")
	}
	if !regexp.MustCompile(`<option value="true"[^>]*selected`).MatchString(body) {
		t.Error("submitted bool not kept")
	}
}

func TestAdminSettings_UnknownCodeIsGeneric(t *testing.T) {
	f := &fakeEditor{fields: rspamdFields(), saveErr: &settings.FieldError{Area: "rspamd", Field: "timeout", Code: "brand_new_code"}}
	w := settingsPost(settingsHandler(f), url.Values{"timeout": {"1s"}}, withGlobalAdmin)
	if strings.Contains(w.Body.String(), "brand_new_code") || !strings.Contains(w.Body.String(), i18n.T("en", "adminSettings.err.generic")) {
		t.Errorf("unknown code leaked or not generic: %s", w.Body.String())
	}
}

func TestAdminSettings_StoreFailureIs500WithSubmittedValues(t *testing.T) {
	f := &fakeEditor{fields: rspamdFields(), saveErr: errors.New("raft: leadership lost " + storedSecretMarker)}
	var logs bytes.Buffer
	h := NewAdminSettingsHandler(func() SettingsEditor { return f }, slog.New(slog.NewTextHandler(&logs, nil)))
	w := settingsPost(h, url.Values{"timeout": {"9s"}, "password": {"hunter2-secret"}}, withGlobalAdmin)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `value="9s"`) {
		t.Error("submitted value not kept")
	}
	if strings.Contains(body, "raft") || strings.Contains(body, storedSecretMarker) || strings.Contains(body, "hunter2-secret") {
		t.Error("error text or password leaked into the page")
	}
	if !strings.Contains(body, i18n.T("en", "adminSettings.saveFailed")) {
		t.Error("generic failure message missing")
	}
	// The failure is logged, and the log never carries what was submitted.
	if !strings.Contains(logs.String(), "save failed") {
		t.Fatalf("save failure not logged: %q", logs.String())
	}
	if strings.Contains(logs.String(), "hunter2-secret") {
		t.Errorf("submitted values reached the log: %q", logs.String())
	}
}

func TestAdminSettings_ZonesLineEndingsAreNormalised(t *testing.T) {
	f := &fakeEditor{fields: []settings.Field{{Key: "zones", Kind: "zones", Value: "a.example 0.5\nb.example 1"}}}
	h := settingsHandler(f)
	r := httptest.NewRequest(http.MethodPost, "/admin/settings/dnsbl", strings.NewReader(url.Values{"zones": {"a.example 0.5\r\nb.example 1"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.Save("dnsbl")(w, withGlobalAdmin(r, "g1"))
	if len(f.gotValues) != 0 {
		t.Errorf("CRLF made an unchanged list look changed: %v", f.gotValues)
	}
}

// Every validation code the store can return has a message, so a new code
// cannot ship untranslated.
func TestAdminSettings_EveryCodeHasAMessage(t *testing.T) {
	src, err := os.ReadFile("../../settings/spec.go")
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, m := range regexp.MustCompile(`(?m)^\s+Code\w+\s*=\s*"([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		codes = append(codes, m[1])
	}
	if len(codes) < 19 {
		t.Fatalf("found only %d codes in spec.go: %v", len(codes), codes)
	}
	for _, code := range codes {
		for _, loc := range []string{"en", "de", "es", "fr"} {
			key := "adminSettings.err." + code
			if got := i18n.T(loc, key); got == key || got == "" {
				t.Errorf("%s: no message for code %q", loc, code)
			}
		}
	}
}
