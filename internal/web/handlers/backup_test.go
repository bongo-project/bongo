package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/bongo-project/bongo/internal/backup"
)

func TestBackupFailureLogsErrorClassOnly(t *testing.T) {
	leak := "/system/address/secret@example.com"
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantClass  string
	}{
		{"path error with errno",
			fmt.Errorf("record %s: %w", leak, &fs.PathError{Op: "open", Path: "/bk/users/" + leak, Err: syscall.ENOSPC}),
			http.StatusInternalServerError, "error_class=\"fs_open:" + syscall.ENOSPC.Error() + "\""},
		{"canceled", fmt.Errorf("at %s: %w", leak, context.Canceled), http.StatusInternalServerError, "error_class=canceled"},
		{"plain", fmt.Errorf("decoding %s: %w", leak, errors.New("boom")), http.StatusInternalServerError, "error_class=*errors.errorString"},
		{"low disk", fmt.Errorf("copying blobs: %w", backup.ErrLowDisk), http.StatusInsufficientStorage, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			h := NewBackupHandler(nil, nil, slog.New(slog.NewTextHandler(&buf, nil)))
			rec := httptest.NewRecorder()
			h.backupFailure(rec, "user", tt.err)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if tt.wantStatus == http.StatusInternalServerError && strings.Contains(rec.Body.String(), "secret") {
				t.Errorf("body leaks error text: %q", rec.Body.String())
			}
			out := buf.String()
			if strings.Contains(out, "secret") || strings.Contains(out, "/system/") {
				t.Errorf("log carries key text: %s", out)
			}
			if tt.wantClass != "" && !strings.Contains(out, tt.wantClass) {
				t.Errorf("log %q lacks %s", out, tt.wantClass)
			}
		})
	}
}
