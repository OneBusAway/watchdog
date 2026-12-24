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
	return app.InvestigationDB.Load()
}

// ConnectInvestigationDB turns investigation storage on with a pool that
// connected after startup, and runs the steps that need it. The kept static
// publications are recorded by the next collection tick, before anything that
// cites them. It waits for an in-flight tick, so no tick sees the database
// half set up.
func (app *Application) ConnectInvestigationDB(ctx context.Context, pool *pgxpool.Pool) {
	app.collectMu.Lock()
	defer app.collectMu.Unlock()

	// History, the Investigation API and the app all read this reference.
	app.InvestigationDB.Store(pool)

	ctx, cancel := context.WithTimeout(ctx, investigationDBReadyTimeout)
	defer cancel()
	app.HistoryService.EnsureClusterScheme(ctx)
	// The configuration may have changed since startup.
	app.historyStartupPending = false
	app.ReconcileHistoryAtStartup(ctx, app.ConfigService.Config.GetServers())
}

// AbandonInvestigationDB turns off what New prepared for a database that will
// not be connected in this run.
func (app *Application) AbandonInvestigationDB() {
	app.HistoryService.AbandonDatabase()
	app.GtfsService.StaticStore.SetTripIndexEnabled(false)
}
