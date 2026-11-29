package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"

	"github.com/bongo-project/bongo/internal/export"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
)

// ExportService is what the export routes need from the export manager. The
// archives are node-local, so every answer is about this node only.
type ExportService interface {
	Start(target, requester string) (string, error)
	List(target, requester string) []export.Record
	Open(target, id, requester string) (*os.File, *export.Record, error)
	DeleteUser(userID string) error
}

const (
	// exportNotFoundBody is the one body of every refused download, so an
	// absent export, another account's, another requester's and an expired
	// one cannot be told apart.
	exportNotFoundBody = "export not found"
	// exportWriteWindow extends the write deadline for the download of a
	// large archive; the server's own deadline would cut it off.
	exportWriteWindow = time.Hour
)

// ExportHandler serves /settings/export: the user's own whole-account export.
// It only ever acts on the session user, and lists and serves only the exports
// the session user started for their own account.
type ExportHandler struct {
	svc    ExportService
	logger *slog.Logger
}

// NewExportHandler creates an ExportHandler.
func NewExportHandler(svc ExportService, logger *slog.Logger) *ExportHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &ExportHandler{svc: svc, logger: logger}
}

// Register adds the routes.
func (h *ExportHandler) Register(r chi.Router) {
	r.Get("/settings/export", h.Show)
	r.Post("/settings/export", h.Start)
	r.Get("/settings/export/{id}/download", h.Download)
}

// exportRefusal maps an error of Start to a status, a message ID and a wait.
func exportRefusal(err error) (status int, msgID string, wait time.Duration) {
	var limit *export.LimitError
	if errors.As(err, &limit) {
		wait = limit.RetryAfter
	}
	switch {
	case errors.Is(err, export.ErrBusy):
		return http.StatusTooManyRequests, "export.errBusy", wait
	case errors.Is(err, export.ErrDaily):
		return http.StatusTooManyRequests, "export.errDaily", wait
	case errors.Is(err, export.ErrNodeBusy):
		return http.StatusServiceUnavailable, "export.errNodeBusy", wait
	case errors.Is(err, export.ErrLowDisk):
		return http.StatusServiceUnavailable, "export.errLowDisk", time.Minute
	case errors.Is(err, export.ErrNoUser):
		return http.StatusNotFound, "export.errNoUser", 0
	}
	return http.StatusInternalServerError, "export.errInternal", 0
}

// setRetryAfter writes Retry-After, in whole seconds and at least 1.
func setRetryAfter(w http.ResponseWriter, wait time.Duration) {
	if wait <= 0 {
		return
	}
	secs := int((wait + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
}

func exportSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

// exportViews turns records into list rows. download maps an export id to the
// URL that serves it.
func exportViews(recs []export.Record, download func(id string) string) []templates.ExportView {
	out := make([]templates.ExportView, 0, len(recs))
	const layout = "2006-01-02 15:04 UTC"
	for _, rec := range recs {
		v := templates.ExportView{
			ID: rec.ID, Status: rec.Status, Created: rec.CreatedAt.UTC().Format(layout),
		}
		if rec.Status == export.StatusReady {
			v.Expires = rec.ExpiresAt.UTC().Format(layout)
			v.Size = exportSize(rec.Size)
			v.Download = download(rec.ID)
		}
		out = append(out, v)
	}
	return out
}

// serveExport sends an opened archive as an attachment with a fixed name. The
// caller has authorised the request and closes f.
func serveExport(w http.ResponseWriter, r *http.Request, f *os.File, rec *export.Record) {
	// A large archive outlasts the server's write deadline.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(exportWriteWindow))
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="bongo-export.zip"`)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "bongo-export.zip", rec.FinishedAt, f)
}

func exportNotFound(w http.ResponseWriter) {
	http.Error(w, exportNotFoundBody, http.StatusNotFound)
}

func (h *ExportHandler) page(w http.ResponseWriter, r *http.Request, status int, notice, level string) {
	userID, email := middleware.UserFromContext(r.Context())
	data := templates.ExportPageData{
		Email: email, Notice: notice, NoticeLevel: level, Unavailable: h.svc == nil,
	}
	if h.svc != nil {
		data.Exports = exportViews(h.svc.List(userID, userID), func(id string) string {
			return "/settings/export/" + id + "/download"
		})
	}
	w.WriteHeader(status)
	templ.Handler(templates.ExportPage(data)).ServeHTTP(w, r)
}

// Show renders the page.
func (h *ExportHandler) Show(w http.ResponseWriter, r *http.Request) {
	h.page(w, r, http.StatusOK, flashText(r), flashLevel(r))
}

// Start begins an export of the session user's own account.
func (h *ExportHandler) Start(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())
	if h.svc == nil {
		fwdError(w, r, "export.unavailable", http.StatusServiceUnavailable)
		return
	}
	if _, err := h.svc.Start(userID, userID); err != nil {
		status, msgID, wait := exportRefusal(err)
		if status == http.StatusInternalServerError {
			h.logger.Error("export: start failed", "user_id", userID, "error", err)
		}
		setRetryAfter(w, wait)
		h.page(w, r, status, fwdText(r, msgID), "error")
		return
	}
	http.Redirect(w, r, withFlash("/settings/export", flashExportStarted), http.StatusSeeOther)
}

// Download serves one of the session user's own exports. Every failure is the
// same 404.
func (h *ExportHandler) Download(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())
	if h.svc == nil {
		exportNotFound(w)
		return
	}
	f, rec, err := h.svc.Open(userID, chi.URLParam(r, "id"), userID)
	if err != nil {
		exportNotFound(w)
		return
	}
	defer f.Close()
	serveExport(w, r, f, rec)
}
