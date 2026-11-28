package agent

import (
	"context"
	"time"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/greylist"
)

// greylistSweepInterval is how often expired greylist entries are removed.
const greylistSweepInterval = time.Hour

// initGreylist builds the greylisting table and starts its hourly sweep on a
// node that takes MX mail (server and dev roles with smtp enabled). The table
// is always built there, because greylisting can be switched on from the web
// settings at any time; while it is off Check passes every message and records
// nothing, so an idle table costs one atomic load per recipient. The table
// lives in memory only: it is never written to Raft or Pebble. It returns nil
// on a node that takes no MX mail.
func (a *Agent) initGreylist(ctx context.Context) *greylist.Table {
	if a.Greylist != nil {
		return a.Greylist
	}
	role := a.Config.Server.Role
	if !a.Config.SMTP.Enabled || (role != "server" && role != "dev") {
		return nil
	}
	applier := a.settingsApplierOnce()
	enabled, delay, window, life := applier.resolve().GreylistTimings()
	if delay <= 0 || window <= 0 || life <= 0 {
		// Config.Validate and the settings validation reject this; start
		// with the documented defaults rather than a zero timing.
		a.logger.Error("greylist: invalid settings, using the defaults")
		g := config.SMTPConfig{}.GreylistSettings()
		delay, window, life, _ = g.Durations()
	}
	table := greylist.New(greylist.Settings{Enabled: enabled, Delay: delay, RetryWindow: window, PassLifetime: life},
		greylist.DefaultMaxEntries, nil)
	sweepCtx, cancel := context.WithCancel(ctx)
	a.greylistCancel = cancel
	a.goWorker("greylist-sweep", func() { table.RunSweep(sweepCtx, greylistSweepInterval, a.logger) })
	a.Greylist = table
	applier.attachGreylist(table)
	a.logger.Info("greylist: ready", "enabled", enabled, "delay", delay.String(), "retry_window", window.String(), "pass_lifetime", life.String())
	return table
}
