package handlers

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/backup"
)

func TestBackupRestoreErrorMapping(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{backup.ErrNotLeader, http.StatusConflict},
		{backup.ErrAmbiguousSource, http.StatusConflict},
		{backup.ErrOverQuota, http.StatusUnprocessableEntity},
		{backup.ErrAccountNotFound, http.StatusNotFound},
		{backup.ErrMailboxNotFound, http.StatusNotFound},
		{fmt.Errorf("%w: a message id is malformed", backup.ErrInvalidRequest), http.StatusBadRequest},
		{backup.ErrBusy, http.StatusConflict},
		{backup.ErrRunTooLarge, http.StatusUnprocessableEntity},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			h := NewBackupHandler(nil, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
			rec := httptest.NewRecorder()
			h.backupFailure(rec, "restore", tt.err)
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			// Every mapped refusal answers with its own fixed text.
			if got := strings.TrimSpace(rec.Body.String()); got != tt.err.Error() {
				t.Errorf("body = %q, want %q", got, tt.err.Error())
			}
		})
	}
}

func TestBackupRestoreRoutesValidateInput(t *testing.T) {
	h := NewBackupHandler(nil, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	post := func(fn http.HandlerFunc, body string) int {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return rec.Code
	}
	if got := post(h.Restore, `{"address":"a@example.com","dir":"/x"}`); got != http.StatusServiceUnavailable {
		t.Errorf("restore without a restorer = %d, want 503", got)
	}
	h.SetRestorer(&backup.Restorer{})
	if got := post(h.Restore, `{"address":""}`); got != http.StatusBadRequest {
		t.Errorf("restore without dir = %d, want 400", got)
	}
	if got := post(h.Restore, `not json`); got != http.StatusBadRequest {
		t.Errorf("restore with bad body = %d, want 400", got)
	}
	// A node with no leader func refuses before touching anything.
	if got := post(h.Restore, `{"address":"a@example.com","dir":"/x"}`); got != http.StatusConflict {
		t.Errorf("restore on a non-leader = %d, want 409", got)
	}
	if got := post(h.Runs, `{"address":"a@example.com"}`); got != http.StatusBadRequest {
		t.Errorf("runs without dir = %d, want 400", got)
	}
	if got := post(h.Runs, `{"address":"a@example.com","dir":"relative"}`); got != http.StatusBadRequest {
		t.Errorf("runs with a relative dir = %d, want 400", got)
	}
}
