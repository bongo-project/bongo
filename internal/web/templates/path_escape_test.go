package templates

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// hostile is a name that another account can choose. Unescaped in a link, a
// browser reads it as another path of this site with parameters.
const (
	hostile        = `..\..\admin/x?is_admin=on&a=%41#z`
	hostileEscaped = `..%5C..%5Cadmin%2Fx%3Fis_admin=on&amp;a=%2541%23z`
)

func TestNamesStayOnePathSegment(t *testing.T) {
	for what, out := range map[string]string{
		"contact row":  renderToString(t, ContactRow(&bongov1.Contact{Guid: hostile, DisplayName: "A"})),
		"alias delete": renderAdmin(t, AdminAliasList([]AliasInfo{{Address: hostile, TargetUser: "u"}}, nil, "a@x.test", "")),
	} {
		// The text of a page may show the name; no attribute that is an address may.
		for _, m := range regexp.MustCompile(`(?:href|action|hx-\w+)="([^"]*)"`).FindAllStringSubmatch(out, -1) {
			if strings.Contains(m[1], `\`) || strings.Contains(m[1], "admin/x") {
				t.Errorf("%s: unescaped name in %s", what, m[0])
			}
		}
		if !strings.Contains(out, hostileEscaped) {
			t.Errorf("%s: the escaped name is missing", what)
		}
	}
	if got := mailboxURL(hostile); strings.ContainsAny(got, `\?#`) || strings.Count(got, "/") != 2 {
		t.Errorf("mailboxURL = %s", got)
	}
}

// Names and ids that a client can choose are escaped wherever a template builds
// an address by hand.
func TestTemplatesEscapeChosenNames(t *testing.T) {
	files, err := filepath.Glob("*.templ")
	if err != nil || len(files) == 0 {
		t.Fatal("no templates", err)
	}
	concat := regexp.MustCompile(`"/[^"]*" ?\+ ?\w+\.(Guid|Address|Name|Email|Mailbox)\b`)
	sprintf := regexp.MustCompile(`Sprintf\("/[^"]*%s[^"]*",[^)]*[ ,]\w+\.(Guid|Address|Email|Mailbox)\b`)
	escaped := regexp.MustCompile(`(PathEscape|QueryEscape|encMailbox)\([^()]*\)`)
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			line = escaped.ReplaceAllString(line, "ok")
			// Domain names are checked against a strict pattern when created.
			if strings.Contains(line, `"/admin/domains/`) {
				continue
			}
			if concat.MatchString(line) || sprintf.MatchString(line) {
				t.Errorf("%s:%d builds an address from an unescaped name", f, i+1)
			}
		}
	}
}
