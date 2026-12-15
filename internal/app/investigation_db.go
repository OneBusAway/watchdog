package app

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// investigationDBReadyTimeout bounds the startup steps run when the
// investigation database connects, which hold up the next collection tick.
const investigationDBReadyTimeout = 30 * time.Second

// db returns the investigation pool, or nil while there is none.
func (app *Application) db() *pgxpool.Pool {
	if app.InvestigationDB != nil {
		return app.InvestigationDB
	}
	return app.lateDB.Load()
}

// AwaitInvestigationDB prepares for a configured database that has not
// connected yet. Static bundles keep their trip index and history keeps the
// newest static publications, so nothing has to be downloaded again when it
// connects. Call it before static refreshes and collection start.
func (app *Application) AwaitInvestigationDB() {
	app.GtfsService.StaticStore.SetTripIndexEnabled(true)
	app.HistoryService.AwaitDatabase()
	// HistoryService ignores observations until it has a pool.
	app.obaMetricsHistory = app.HistoryService
	app.vehicleHistory = app.HistoryService
}

// ConnectInvestigationDB turns investigation storage on with a pool that
// connected after startup, and runs the steps that need it. The kept static
// publications are recorded by the next collection tick, before anything that
// cites them. It waits for an in-flight tick, so no tick sees the database
// half set up.
func (app *Application) ConnectInvestigationDB(ctx context.Context, pool *pgxpool.Pool) {
	app.collectMu.Lock()
	defer app.collectMu.Unlock()

	app.HistoryService.ConnectDatabase(pool)
	app.InvestigationService.SetPool(pool)
	app.lateDB.Store(pool)

	ctx, cancel := context.WithTimeout(ctx, investigationDBReadyTimeout)
	defer cancel()
	app.HistoryService.EnsureClusterScheme(ctx)
	// The configuration may have changed since startup.
	app.historyStartupPending = false
	app.ReconcileHistoryAtStartup(ctx, app.ConfigService.Config.GetServers())
}

// AbandonInvestigationDB turns off what AwaitInvestigationDB prepared, once
// the database will not be connected in this run.
func (app *Application) AbandonInvestigationDB() {
	app.HistoryService.AbandonDatabase()
	app.GtfsService.StaticStore.SetTripIndexEnabled(false)
}

// CloseInvestigationDB closes a pool passed to ConnectInvestigationDB.
func (app *Application) CloseInvestigationDB() {
	if pool := app.lateDB.Load(); pool != nil {
		pool.Close()
	}
}
