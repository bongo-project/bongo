package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"syscall"
	"time"

	"github.com/bongo-project/bongo/internal/backup"
)

// backupWriteWindow extends the control server's write deadline: a backup
// copies every blob of an account and can run for hours.
const backupWriteWindow = 6 * time.Hour

// BackupHandler serves the per-user backup commands of the CLI. Mounted on
// the control listener only, behind RequireInternalAuth. It writes files
// under an operator-chosen directory on this node and never writes to Pebble
// or the blob store.
type BackupHandler struct {
	runner    *backup.Runner
	forbidden []string
	logger    *slog.Logger
}

// NewBackupHandler returns a handler. forbidden are the server's data
// directories, which a backup directory may not be inside.
func NewBackupHandler(runner *backup.Runner, forbidden []string, logger *slog.Logger) *BackupHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &BackupHandler{runner: runner, forbidden: forbidden, logger: logger}
}

// backupFailure maps an error to a status and a message safe to show the
// operator (fixed text for the unexpected ones; details go to the log).
func (h *BackupHandler) backupFailure(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, backup.ErrBusy):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, backup.ErrLocked):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, backup.ErrInvalidDir):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, backup.ErrUserNotFound), errors.Is(err, backup.ErrNoBackup):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, backup.ErrCorrupt):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, backup.ErrLowDisk):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	default:
		// The error text can hold paths under the backup directory (user
		// ids, blob names) and, from libraries, key text: log its class only.
		h.logger.Error("backup: request failed", "op", what, "error_class", backupErrorClass(err))
		http.Error(w, "backup failed; see the server log", http.StatusInternalServerError)
	}
}

// backupErrorClass names the kind of an unexpected error without its text:
// a context end, a filesystem error by operation and errno, or the Go type of
// the innermost error.
func backupErrorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	}
	var errno syscall.Errno
	hasErrno := errors.As(err, &errno)
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		if hasErrno {
			return "fs_" + pe.Op + ":" + errnoName(errno)
		}
		return "fs_" + pe.Op
	}
	if hasErrno {
		return "errno:" + errnoName(errno)
	}
	inner := err
	for {
		next := errors.Unwrap(inner)
		if next == nil {
			break
		}
		inner = next
	}
	return fmt.Sprintf("%T", inner)
}

// errnoName is the fixed text of an errno ("no space left on device"); it
// never carries input.
func errnoName(e syscall.Errno) string { return e.Error() }

// User runs a backup of one account: POST {"address": ..., "dir": ...}.
func (h *BackupHandler) User(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Address string `json:"address"`
		Dir     string `json:"dir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Address == "" || req.Dir == "" {
		http.Error(w, "address and dir are required", http.StatusBadRequest)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(backupWriteWindow))
	m, err := h.runner.Run(r.Context(), req.Dir, req.Address)
	if err != nil {
		h.backupFailure(w, "user", err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// Search lists messages in a backup: POST {"dir", "user", "subject",
// "sender", "since", "until", "limit"}. The filters travel in the body so
// they are covered by the request signature.
func (h *BackupHandler) Search(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Dir     string `json:"dir"`
		User    string `json:"user"`
		Subject string `json:"subject"`
		Sender  string `json:"sender"`
		Since   string `json:"since"`
		Until   string `json:"until"`
		Limit   int    `json:"limit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Dir == "" || req.User == "" {
		http.Error(w, "dir and user are required", http.StatusBadRequest)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(backupWriteWindow))
	res, err := backup.Search(req.Dir, backup.Query{
		User: req.User, Subject: req.Subject, Sender: req.Sender,
		Since: req.Since, Until: req.Until, Limit: req.Limit, Logger: h.logger,
	}, h.forbidden...)
	if err != nil {
		h.backupFailure(w, "search", err)
		return
	}
	h.logger.Info("backup: search", "user_id", res.UserID, "matched", res.Matched, "truncated", res.Truncated,
		"skipped_manifests", res.SkippedManifests)
	writeJSON(w, http.StatusOK, res)
}
