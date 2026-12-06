package main

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sources returns the text of every non-test Go file of the package.
func sources(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		// #nosec G304 -- file names come from a glob of this package.
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		out[f] = string(b)
	}
	if len(out) == 0 {
		t.Fatal("no sources found")
	}
	return out
}

// TestSourceReadsNothingAboutTheClient pins the privacy contract: the
// service never reads the client's address or any header, and uses no
// request-logging helper.
func TestSourceReadsNothingAboutTheClient(t *testing.T) {
	banned := []*regexp.Regexp{
		regexp.MustCompile(`RemoteAddr`),
		regexp.MustCompile(`(?i)X-Forwarded`),
		regexp.MustCompile(`(?i)X-Real-IP`),
		regexp.MustCompile(`(?i)\bForwarded\b`),
		regexp.MustCompile(`(?i)True-Client-IP`),
		regexp.MustCompile(`(?i)User-?Agent`),
		regexp.MustCompile(`(?i)Referer`),
		regexp.MustCompile(`\b(r|req|request)\.(Header|Host|RequestURI|TLS|Cookie|Cookies|Form|PostForm|Trailer)\b`),
		regexp.MustCompile(`\.Header\.(Get|Values|Clone)\(`),
		regexp.MustCompile(`httputil`),
		regexp.MustCompile(`middleware\.`),
		regexp.MustCompile(`go-chi`),
		regexp.MustCompile(`\bchi\.`),
		regexp.MustCompile(`net/http/pprof`),
		regexp.MustCompile(`expvar`),
	}
	for name, src := range sources(t) {
		for _, re := range banned {
			if loc := re.FindStringIndex(src); loc != nil {
				t.Errorf("%s matches %s at byte %d", name, re, loc[0])
			}
		}
	}
}

func TestServerErrorLogDiscards(t *testing.T) {
	srv := newServer(":0", nil)
	if srv.ErrorLog == nil {
		t.Fatal("ErrorLog is nil: net/http would write client addresses to stderr")
	}
	if srv.ErrorLog.Writer() != io.Discard {
		t.Error("ErrorLog does not write to io.Discard")
	}
}

func TestServerTimeouts(t *testing.T) {
	srv := newServer(":0", nil)
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 ||
		srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 {
		t.Errorf("a limit is unset: %+v", srv)
	}
}

// allowedColumns is every column the service may store, as table.column.
// instance_id, the random ID a Bongo server sends, is the only value that
// comes from a client besides the version; it lives in seen (the day's set)
// and instances (first and last day seen and latest version, deleted 30 days
// after the last check). Adding a column here is a change to docs/privacy.md.
var allowedColumns = map[string]bool{
	"seen.day": true, "seen.version": true, "seen.instance_id": true,
	"daily_counts.day": true, "daily_counts.version": true,
	"daily_counts.instances": true, "daily_counts.new_instances": true,
	"instances.instance_id": true, "instances.first_day": true,
	"instances.last_day": true, "instances.version": true,
}

var (
	createTableRe = regexp.MustCompile("CREATE TABLE IF NOT EXISTS (\\w+) \\(\n((?:.*\n)*?)\\)`")
	addColumnRe   = regexp.MustCompile(`ALTER TABLE (\w+) ADD COLUMN IF NOT EXISTS (\w+) `)
	anyDDLRe      = regexp.MustCompile(`(?i)\b(CREATE|ALTER|DROP)\s+(TABLE|INDEX|VIEW)`)
)

// schemaColumns parses the tables and columns that schema.go creates.
func schemaColumns(t *testing.T, src string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	creates := createTableRe.FindAllStringSubmatch(src, -1)
	for _, m := range creates {
		for line := range strings.SplitSeq(m[2], "\n") {
			f := strings.Fields(strings.TrimSuffix(strings.TrimSpace(line), ","))
			if len(f) == 0 || f[0] == "PRIMARY" {
				continue
			}
			got[m[1]+"."+f[0]] = true
		}
	}
	adds := addColumnRe.FindAllStringSubmatch(src, -1)
	for _, m := range adds {
		got[m[1]+"."+m[2]] = true
	}
	// Every DDL statement must be one the parser understood.
	if n := len(anyDDLRe.FindAllString(src, -1)); n != len(creates)+len(adds) {
		t.Errorf("schema.go has %d DDL statements, parsed %d", n, len(creates)+len(adds))
	}
	return got
}

// TestSchemaColumnsAreExactlyAllowed pins what is stored: exactly the
// columns in allowedColumns, and no DDL outside schema.go.
func TestSchemaColumnsAreExactlyAllowed(t *testing.T) {
	src := sources(t)
	got := schemaColumns(t, src["schema.go"])
	for c := range got {
		if !allowedColumns[c] {
			t.Errorf("schema stores %s, which is not allowed", c)
		}
	}
	for c := range allowedColumns {
		if !got[c] {
			t.Errorf("schema lacks %s", c)
		}
	}
	for name, s := range src {
		if name != "schema.go" && anyDDLRe.MatchString(s) {
			t.Errorf("%s holds DDL; keep the schema in schema.go", name)
		}
	}
}

// TestSchemaHasNoIdentifyingColumns is the port of the Worker's migration
// check: nothing about the client is stored besides the random ID.
func TestSchemaHasNoIdentifyingColumns(t *testing.T) {
	src := sources(t)["schema.go"]
	bad := regexp.MustCompile(`(?i)\b(ip\w*|addr\w*|agent\w*|user_agent|timestamp\w*|created_at|updated_at|host\w*)\b`)
	// Strip comments, which describe the tables in prose.
	var code []string
	for _, line := range strings.Split(src, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		code = append(code, line)
	}
	if m := bad.FindString(strings.Join(code, "\n")); m != "" {
		t.Errorf("schema mentions %q", m)
	}
}

// TestNoHostingNames keeps the deployment out of the repository.
func TestNoHostingNames(t *testing.T) {
	re := regexp.MustCompile(`(?i)cloudflare|nomad|hetzner|traefik|wrangler`)
	files, _ := filepath.Glob("*")
	for _, f := range files {
		if f == "privacy_test.go" {
			continue
		}
		// #nosec G304 -- file names come from a glob of this package.
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			continue
		}
		if m := re.Find(b); m != nil {
			t.Errorf("%s names %q", f, m)
		}
	}
}
