package handlers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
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
	restorer  *backup.Restorer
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

// SetRestorer enables the restore routes. Without it they answer 503.
func (h *BackupHandler) SetRestorer(rs *backup.Restorer) { h.restorer = rs }

// backupFailure maps an error to a status and a message safe to show the
// operator (fixed text for the unexpected ones; details go to the log).
func (h *BackupHandler) backupFailure(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, backup.ErrBusy), errors.Is(err, backup.ErrLocked),
		errors.Is(err, backup.ErrNotLeader), errors.Is(err, backup.ErrAmbiguousSource):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, backup.ErrInvalidDir), errors.Is(err, backup.ErrInvalidRequest):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, backup.ErrUserNotFound), errors.Is(err, backup.ErrNoBackup),
		errors.Is(err, backup.ErrAccountNotFound), errors.Is(err, backup.ErrMailboxNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, backup.ErrCorrupt), errors.Is(err, backup.ErrOverQuota), errors.Is(err, backup.ErrRunTooLarge):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, backup.ErrLowDisk):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	default:
		// The error text can hold paths under the backup directory (user
		// ids, blob names) and, from libraries, key text: log its class only.
		h.logger.Error("backup: request failed", "op", what, "error_class", backup.ErrorClass(err))
		http.Error(w, "backup failed; see the server log", http.StatusInternalServerError)
	}
}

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

// Restore restores from a backup run into an existing account: POST
// {"dir", "address", "source_user", "at", "mailbox", "messages", "mode",
// "ignore_quota"}. Everything travels in the body so it is covered by the
// request signature. A restore that stopped part way answers 500 (507 for low
// disk) with the progress report and complete=false; the body carries counts
// and an error class, never error text.
func (h *BackupHandler) Restore(w http.ResponseWriter, r *http.Request) {
	if h.restorer == nil {
		http.Error(w, "restore is not available on this node", http.StatusServiceUnavailable)
		return
	}
	var req backup.RestoreRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || req.Address == "" || req.Dir == "" {
		http.Error(w, "address and dir are required", http.StatusBadRequest)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(backupWriteWindow))
	res, err := h.restorer.Restore(r.Context(), req)
	if err != nil {
		if res == nil {
			h.backupFailure(w, "restore", err)
			return
		}
		res.Complete = false
		res.ErrorClass = backup.ErrorClass(err)
		status := http.StatusInternalServerError
		if errors.Is(err, backup.ErrLowDisk) {
			status = http.StatusInsufficientStorage
		}
		h.logger.Error("backup: restore request failed", "error_class", res.ErrorClass)
		writeJSON(w, status, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Runs lists the backup runs of an account without writing anything:
// POST {"dir", "address", "source_user"}.
func (h *BackupHandler) Runs(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Dir        string `json:"dir"`
		Address    string `json:"address"`
		SourceUser string `json:"source_user"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || req.Address == "" || req.Dir == "" {
		http.Error(w, "address and dir are required", http.StatusBadRequest)
		return
	}
	runs, err := backup.ListRuns(req.Dir, req.Address, req.SourceUser, h.forbidden...)
	if err != nil {
		h.backupFailure(w, "runs", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}
