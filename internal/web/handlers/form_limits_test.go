package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/rules"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func postAs(h http.HandlerFunc, contentType, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	h(w, r.WithContext(middleware.WithUserContext(r.Context(), "u1", "u1@example.com")))
	return w
}

// slowApplier leaves time between a check and the write that depends on it.
type slowApplier struct{ rules.RaftApplier }

func (a slowApplier) ApplyCommand(cmd *bongov1.RaftCommand, d time.Duration) error {
	time.Sleep(5 * time.Millisecond)
	return a.RaftApplier.ApplyCommand(cmd, d)
}

func TestRuleFormLimits(t *testing.T) {
	const form = "application/x-www-form-urlencoded"
	env := newMailTagsTestEnv(t)
	rs := rules.NewRuleStore(env.ps, env.applier)
	h := NewRulesHandler(rs, env.mailboxes, env.ps, nil)
	with := func(set func(url.Values)) string {
		f := matchForm(nil)
		set(f)
		return f.Encode()
	}
	var names []string
	for i := range 21 {
		names = append(names, fmt.Sprintf("tag-%d", i))
	}
	tagged := func(list string) string {
		return with(func(f url.Values) { f.Set("action_type", "tag"); f.Set("action_tags", list) })
	}
	for what, body := range map[string]string{
		"bad pattern": with(func(f url.Values) { f.Set("cond_operator", "matches"); f.Set("cond_value", "(") }),
		"large pattern": with(func(f url.Values) {
			f.Set("cond_operator", "matches")
			f.Set("cond_value", strings.Repeat(".{0,1000}", 9))
		}),
		"long name":   with(func(f url.Values) { f.Set("name", strings.Repeat("n", 256)) }),
		"many tags":   tagged(strings.Join(names, ",")),
		"many commas": tagged(strings.Repeat(",", 5000)),
		"large body":  with(func(f url.Values) { f.Set("other", strings.Repeat("n", 300<<10)) }),
	} {
		if w := postAs(h.CreateRule, form, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", what, w.Code)
		}
	}
	if list, _ := rs.List("u1"); len(list) != 0 {
		t.Fatalf("%d rules were stored", len(list))
	}

	for i := range rules.MaxRulesPerUser - 1 {
		if err := rs.Save("u1", &bongov1.FilterRule{Id: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	h = NewRulesHandler(rules.NewRuleStore(env.ps, slowApplier{env.applier}), env.mailboxes, env.ps, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { postAs(h.CreateRule, form, tagged(strings.Join(names[:20], ","))) })
	}
	wg.Wait()
	if list, _ := rs.List("u1"); len(list) != rules.MaxRulesPerUser {
		t.Errorf("%d rules after requests in parallel, want %d", len(list), rules.MaxRulesPerUser)
	}
}

func TestJSONBodiesAreBounded(t *testing.T) {
	env := newMailTagsTestEnv(t)
	rh := NewRulesHandler(rules.NewRuleStore(env.ps, env.applier), env.mailboxes, env.ps, nil)
	th := &TagsHandler{}
	pad := `"` + strings.Repeat("a", bulkFormMaxBytes) + `"`
	for what, tc := range map[string]struct {
		h    http.HandlerFunc
		body string
		want int
	}{
		"reorder":            {rh.ReorderRules, "[" + pad + "]", http.StatusRequestEntityTooLarge},
		"reorder, unknown":   {rh.ReorderRules, `["x"]`, http.StatusConflict},
		"create tag":         {th.CreateTag, `{"name":` + pad + `}`, http.StatusRequestEntityTooLarge},
		"rename tag":         {th.UpdateTag, `{"name":` + pad + `}`, http.StatusRequestEntityTooLarge},
		"bulk tag":           {env.handler.BulkTagAction, `{"action":` + pad + `}`, http.StatusRequestEntityTooLarge},
		"bulk tag, messages": {env.handler.BulkTagAction, `{"action":"add","tags":["a"],"message_ids":[` + strings.Repeat(`{},`, maxBulkTargets) + `{}]}`, http.StatusBadRequest},
		"bulk tag, tags":     {env.handler.BulkTagAction, `{"action":"add","tags":[` + strings.Repeat(`"a",`, 20) + `"a"],"message_ids":[{}]}`, http.StatusBadRequest},
	} {
		if w := postAs(tc.h, "application/json", tc.body); w.Code != tc.want {
			t.Errorf("%s: status %d, want %d: %.80s", what, w.Code, tc.want, w.Body)
		}
	}
}

func TestUserLocksAreReleased(t *testing.T) {
	var inside atomic.Int32
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			lockUser(fmt.Sprintf("made-up-%d", i))()
			defer lockUser("same")()
			if inside.Add(1) != 1 {
				t.Error("two holders at once")
			}
			time.Sleep(50 * time.Microsecond)
			inside.Add(-1)
		})
	}
	wg.Wait()
	userLocks.Lock()
	defer userLocks.Unlock()
	for id := range userLocks.held {
		if id == "same" || strings.HasPrefix(id, "made-up-") {
			t.Errorf("the lock of %s is kept", id)
		}
	}
}

func TestSendAsAddressHasALimit(t *testing.T) {
	env := newVerifyTestEnvFull(t)
	for _, address := range []string{strings.Repeat("a", 250) + "@x.test", "a b@x.test", "x/../y"} {
		form := url.Values{"address": {address}}.Encode()
		postAs(env.handler.AddSendAsAddress, "application/x-www-form-urlencoded", form)
		for _, h := range []http.HandlerFunc{env.handler.RequestVerification, env.handler.SubmitCode} {
			r := withChiParam(httptest.NewRequest(http.MethodPost, "/", nil), "address", address)
			w := httptest.NewRecorder()
			h(w, r.WithContext(middleware.WithUserContext(r.Context(), "u1", "u1@example.com")))
			if w.Code != http.StatusBadRequest {
				t.Errorf("%.20s: status %d", address, w.Code)
			}
		}
	}
	if claims, err := env.handler.verifyStore.ListByUser("u1"); err != nil || len(claims) != 0 {
		t.Errorf("claims stored: %.60v %v", claims, err)
	}
}
