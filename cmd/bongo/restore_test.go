package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/bongo-project/bongo/internal/backup"
	"github.com/bongo-project/bongo/internal/web/middleware"
)

func runRestoreCLI(t *testing.T, srv *httptest.Server, args ...string) (string, error) {
	t.Helper()
	restoreUserCmd.Flags().VisitAll(func(f *pflag.Flag) { _ = f.Value.Set(f.DefValue); f.Changed = false })
	userHTTPAddr, userSessionSecret = srv.URL, directoryTestSecret
	var out, errOut bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&errOut)
	rootCmd.SetArgs(append([]string{"restore", "user"}, args...))
	t.Cleanup(func() { rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
	err := rootCmd.Execute()
	return out.String() + errOut.String(), err
}

// restoreFake answers the restore routes behind the same signature check as
// the control listener and records the last request body.
func restoreFake(t *testing.T, status int, result backup.RestoreResult) (*httptest.Server, *backup.RestoreRequest) {
	t.Helper()
	var got backup.RestoreRequest
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/backup/restore", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(result)
	})
	mux.HandleFunc("POST /internal/backup/runs", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"runs": []backup.RunInfo{{Run: "20261101T100001.000000000Z", Address: "amy@example.com", UserID: "u1", KeyCount: 5, BlobCount: 2, BlobsMissing: 1, Partial: true}}})
	})
	srv := httptest.NewServer(middleware.RequireInternalAuth([]byte(directoryTestSecret))(mux))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestRestoreCLIExitStatus(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bk")
	ok := backup.RestoreResult{Run: "r1", Mode: "restored", Complete: true,
		Mailboxes: []backup.MailboxResult{{Source: "INBOX\x1b[2J", Target: "Restored x/INBOX", Restored: 3}}}
	tests := []struct {
		name    string
		status  int
		result  backup.RestoreResult
		wantErr string
	}{
		{"complete", 200, ok, ""},
		{"skipped messages", 200, func() backup.RestoreResult {
			r := ok
			r.Mailboxes = []backup.MailboxResult{{Source: "INBOX", Restored: 2, SkippedNoBody: 1}}
			return r
		}(), "1 messages were skipped"},
		{"incomplete", 500, func() backup.RestoreResult {
			r := ok
			r.Complete, r.ErrorClass = false, "fs_open"
			return r
		}(), "restore is incomplete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := restoreFake(t, tt.status, tt.result)
			out, err := runRestoreCLI(t, srv, "amy@example.com", "--from", dir)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v\n%s", err, out)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
			if !strings.Contains(out, "INBOX") || strings.ContainsRune(out, 0x1b) {
				t.Errorf("progress missing or a control character reached the terminal: %q", out)
			}
		})
	}
}

func TestRestoreCLISendsFlagsAndList(t *testing.T) {
	srv, got := restoreFake(t, 200, backup.RestoreResult{Run: "r1", Complete: true})
	dir := filepath.Join(t.TempDir(), "bk")
	guid := "00000000-0000-0000-0000-000000000001"
	if out, err := runRestoreCLI(t, srv, "amy@example.com", "--from", dir, "--at", "r0", "--mailbox", "INBOX",
		"--messages", guid+","+guid, "--mode", "replace", "--ignore-quota", "--source-user", "u1"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got.Dir != dir || got.Address != "amy@example.com" || got.At != "r0" || got.Mailbox != "INBOX" || got.Mode != "replace" ||
		!got.IgnoreQuota || got.SourceUser != "u1" || len(got.Messages) != 1 || got.Messages[0] != guid {
		t.Errorf("request = %+v", *got)
	}

	if _, err := runRestoreCLI(t, srv, "amy@example.com", "--from", dir, "--messages", "a/b"); err == nil {
		t.Error("a malformed message id was sent")
	}

	out, err := runRestoreCLI(t, srv, "amy@example.com", "--from", dir, "--list")
	if err != nil || !strings.Contains(out, "20261101T100001.000000000Z") || !strings.Contains(out, "yes") {
		t.Errorf("list: %v\n%s", err, out)
	}
}

func TestRestoreCLIRefusals(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/backup/restore", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, backup.ErrAccountNotFound.Error(), http.StatusNotFound)
	})
	srv := httptest.NewServer(middleware.RequireInternalAuth([]byte(directoryTestSecret))(mux))
	t.Cleanup(srv.Close)
	_, err := runRestoreCLI(t, srv, "ghost@example.com", "--from", filepath.Join(t.TempDir(), "bk"))
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "create it") {
		t.Errorf("missing account: %v", err)
	}

	// An unsigned request never reaches the handler.
	srv2, _ := restoreFake(t, 200, backup.RestoreResult{})
	resp, err := http.Post(srv2.URL+"/internal/backup/restore", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unsigned restore = %d, want 401", resp.StatusCode)
	}
}
