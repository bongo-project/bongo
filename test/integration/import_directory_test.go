//go:build integration

package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
)

// bongo-import directory uploads contacts and calendars through the web
// interface. The server role is used because only it checks the CSRF token.
func TestImportDirectoryUploadsContactsAndCalendars(t *testing.T) {
	const user, pass = "carol@example.org", "carol-pass-123"
	cfg := config.Defaults()
	cfg.Web.SessionSecret = internalRoutesSecret
	cfg.Server.Role = "server"
	cfg.Server.Name = "import-node"
	cfg.Server.BindAddr = "127.0.0.1"
	cfg.Server.AdvertiseAddr = "127.0.0.1"
	cfg.Web.PlainHTTP = true
	cfg.Storage.DataDir = t.TempDir()
	cfg.Cluster.Raft.DataDir = t.TempDir()
	sharedAssignFreePorts(t, cfg)
	a, _, _ := sharedStartAgent(t, cfg)
	userID, err := auth.CreateUser(a, a.Metadata, user, "Carol", pass, false)
	if err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(t.TempDir(), "bongo-import")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/bongo-import")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building bongo-import: %v\n%s", err, out)
	}
	run := func(password string, files map[string]string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.ReplaceAll(body, "\n", "\r\n")), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "directory", dir, "--yes", "--dst-user", user,
			"--web-url", "http://127.0.0.1:"+strconv.Itoa(cfg.Web.Port))
		cmd.Env = append(os.Environ(), "BONGO_IMPORT_DST_PASS="+password)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	count := func(kind string) int {
		t.Helper()
		it, err := a.Store.PrefixScan([]byte("/user/" + userID + "/" + kind + "/"))
		if err != nil {
			t.Fatal(err)
		}
		defer it.Close()
		n := 0
		for it.Next() {
			n++
		}
		return n
	}
	const (
		card  = "BEGIN:VCARD\nVERSION:3.0\nUID:c1\nFN:Dan Example\nEMAIL:dan@example.org\nEND:VCARD\n"
		event = "BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:-//x//x//EN\nBEGIN:VEVENT\nUID:e1\nDTSTAMP:20270101T000000Z\nDTSTART:20270102T100000Z\nDTEND:20270102T110000Z\nSUMMARY:Lunch\nEND:VEVENT\n" +
			"BEGIN:VEVENT\nUID:e2\nDTSTART:20270103T100000Z\nSUMMARY:No DTSTAMP\nEND:VEVENT\nEND:VCALENDAR\n"
	)

	if out, err := run("wrong", map[string]string{"a.vcf": card}); err == nil || !strings.Contains(out, "wrong user name or password") {
		t.Errorf("wrong password: %v\n%s", err, out)
	}
	before := count("contact")
	if out, err := run(pass, map[string]string{"a.vcf": card, "b.ics": event}); err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if got := count("contact") - before; got != 1 {
		t.Errorf("%d contacts added, want 1", got)
	}
	if got := count("event"); got != 2 {
		t.Errorf("%d events stored, want 2", got)
	}
	if out, err := run(pass, map[string]string{"b.ics": "not a calendar\n"}); err == nil || strings.Contains(out, "imported calendar") {
		t.Errorf("a file without events was reported as imported: %v\n%s", err, out)
	}
}
