package agent

import (
	"context"

	"github.com/bongo-project/bongo/internal/export"
	"github.com/bongo-project/bongo/internal/web/handlers"
)

// initExport creates the account export manager and starts its sweep. Exports
// are node-local files under {data_dir}/exports: nothing is written through
// Raft, so every node runs its own manager and sweep, and a node that did not
// build an export neither knows nor serves it. It must run before the router
// is built, which captures a.Exports.
func (a *Agent) initExport(ctx context.Context) {
	if a.Store == nil || a.Mailboxes == nil || a.Blobs == nil || a.dataDir == "" {
		return
	}
	a.Exports = export.New(export.Config{
		DataDir:     a.dataDir,
		Pebble:      a.Store,
		Mailboxes:   a.Mailboxes,
		Contacts:    a.Contacts,
		Calendars:   a.Calendars,
		Events:      a.Events,
		Tasks:       a.Tasks,
		Blobs:       a.Blobs,
		WriteVCards: handlers.WriteContactsVCard,
		CalendarICS: handlers.ExportCalendarICS,
		LowDisk:     a.Storage.Low,
		Logger:      a.logger,
		// Run's context: cancelling it stops running builds. Shutdown still
		// calls Exports.Close (closeListenersAndStopWorkers), which waits for
		// them before Pebble and the blob store are closed.
		Context: ctx,
	})
	sweepCtx, cancel := context.WithCancel(ctx)
	a.exportCancel = cancel
	a.goWorker("export-sweep", func() { a.Exports.Run(sweepCtx) })
}
