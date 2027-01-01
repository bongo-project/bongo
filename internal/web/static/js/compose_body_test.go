package js_test

import (
	"strings"
	"testing"
)

// component returns the source of one Alpine.data component.
func component(t *testing.T, js, name string) string {
	t.Helper()
	_, rest, ok := strings.Cut(js, "Alpine.data('"+name+"'")
	if !ok {
		t.Fatalf("component %s is missing", name)
	}
	body, _, _ := strings.Cut(rest, "\n  Alpine.data(")
	return body
}

// The browser checks in scripts/ui-test/phase_compose.go cover the behaviour;
// they do not run in CI.
func TestComposeEditorsKeepTheText(t *testing.T) {
	js := readJS(t, "bongo-components.js")
	// In a click handler $el is the button, which holds no editor.
	if strings.Contains(component(t, js, "richEditor"), "this.$el") {
		t.Error("richEditor looks up its elements from $el; use $root")
	}
	body := component(t, js, "composeBody")
	carry := strings.Index(body, ".dataset.initialHtml = this.lastHTML")
	change := strings.Index(body, "this.bodyMode = mode")
	if carry < 0 || change < 0 || carry > change {
		t.Error("composeBody must carry the text over before it changes bodyMode")
	}
}
