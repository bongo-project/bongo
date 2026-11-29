package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/backup"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/handlers"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func backupTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	ps, err := store.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	data := t.TempDir()
	bs, err := store.NewBlobStore(data)
	if err != nil {
		t.Fatal(err)
	}
	put := func(k string, m proto.Message) {
		v, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := ps.Set([]byte(k), v); err != nil {
			t.Fatal(err)
		}
	}
	put("/user/u1/profile", &bongov1.UserProfile{Email: "amy@example.com"})
	put("/system/address/amy@example.com", &bongov1.AddressRecord{UserId: "u1", Kind: "primary"})
	hash, err := bs.Put([]byte("raw"))
	if err != nil {
		t.Fatal(err)
	}
	for i, subj := range []string{"first\x1b[31m red", "second", "third"} {
		g := string(rune('a' + i))
		if i == 1 {
			g += "\x1b[2J" // a control sequence in a guid must not reach the terminal either
		}
		put("/user/u1/mail/"+g, &bongov1.MailMeta{Guid: g, Subject: subj, From: "x@y.example", ReceivedAt: int64(1000 + i),
			RawMessage: &bongov1.BlobRef{Hash: hash}})
		put("/user/u1/mailbox/INBOX/msg/000000000"+string(rune('1'+i)), &bongov1.MailboxMessage{MailGuid: g})
	}

	runner := backup.NewRunner(func() (backup.Snapshot, func() error) {
		s := ps.NewSnapshot()
		return s, s.Close
	}, bs, []string{data}, nil)
	h := handlers.NewBackupHandler(runner, []string{data}, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/backup/user", h.User)
	mux.HandleFunc("POST /internal/backup/search", h.Search)
	srv := httptest.NewServer(middleware.RequireInternalAuth([]byte(directoryTestSecret))(mux))
	t.Cleanup(srv.Close)
	return srv, data
}

func runBackupCLI(t *testing.T, srv *httptest.Server, args ...string) (string, error) {
	t.Helper()
	out, errOut, err := runBackupCLISplit(t, srv, args...)
	return out + errOut, err
}

func runBackupCLISplit(t *testing.T, srv *httptest.Server, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	// Reset flag state between runs, then point the commands at the server.
	for _, c := range backupCmd.Commands() {
		c.Flags().VisitAll(func(f *pflag.Flag) { _ = f.Value.Set(f.DefValue); f.Changed = false })
	}
	userHTTPAddr, userSessionSecret = srv.URL, directoryTestSecret
	var out, errOut bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&errOut)
	rootCmd.SetArgs(append([]string{"backup"}, args...))
	t.Cleanup(func() { rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
	err = rootCmd.Execute()
	return out.String(), errOut.String(), err
}

func TestBackupCLIUserAndSearch(t *testing.T) {
	srv, _ := backupTestServer(t)
	dir := filepath.Join(t.TempDir(), "bk")

	out, err := runBackupCLI(t, srv, "user", "amy@example.com", "--to", dir)
	if err != nil {
		t.Fatalf("backup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "backed up amy@example.com") || !strings.Contains(out, "1 blobs") {
		t.Errorf("output: %s", out)
	}

	out, err = runBackupCLI(t, srv, "search", "--from", dir, "--user", "amy@example.com", "--subject", "FIRST")
	if err != nil {
		t.Fatalf("search: %v\n%s", err, out)
	}
	if !strings.Contains(out, "first") || strings.Contains(out, "second") {
		t.Errorf("filter: %s", out)
	}
	if strings.ContainsRune(out, 0x1b) {
		t.Error("a control character from message text reached the terminal")
	}

	// A cut list exits 0, prints rows only on stdout and the notice on stderr.
	stdout, stderr, err := runBackupCLISplit(t, srv, "search", "--from", dir, "--user", "amy@example.com", "--limit", "2")
	if err != nil {
		t.Errorf("truncated search must succeed: %v", err)
	}
	if !strings.Contains(stderr, "2 of 3") || strings.Contains(stdout, "2 of 3") {
		t.Errorf("truncation notice: stdout=%q stderr=%q", stdout, stderr)
	}
	if !strings.Contains(stdout, "second") || strings.ContainsRune(stdout, 0x1b) {
		t.Errorf("guid column not cleaned or row missing: %q", stdout)
	}

	_, err = runBackupCLI(t, srv, "user", "nobody@example.com", "--to", dir)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("unknown account: %v", err)
	}
	_, err = runBackupCLI(t, srv, "search", "--from", dir, "--user", "nobody@example.com")
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("unknown backup user: %v", err)
	}
}
