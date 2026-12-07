package app

import (
	"context"
	"strings"
	"time"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// historyFlushTimeout bounds a flush of investigation history run outside a
// collection step: on shutdown.
const historyFlushTimeout = 5 * time.Second

// obaMetricsRecorder records one OBA metrics response in investigation
// history. *history.HistoryService implements it; tests substitute a fake.
type obaMetricsRecorder interface {
	RecordOBAMetrics(ctx context.Context, server models.ObaServer, agencies []models.ObaServer, response *metrics.OBAMetrics, observedAt time.Time)
}

// recordOBAMetricsHistory records a successful metrics.json response for the
// agencies whose checks ran on it. It is a no-op when investigation storage
// is disabled (app.obaMetricsHistory is nil), and its failures never stop
// collection: HistoryService logs and reports them. A server-scoped response
// is recorded even when no agency check ran: OBA listing no agency at all is
// exactly what closes the open episodes of agencies it stopped listing
// (#438). The membership check skips entries removed since the tick began;
// this is best-effort because a refresh may remove an entry after the check.
// refreshHistory serializes its flush via collectMu, which guarantees nothing
// survives that flush.
func (app *Application) recordOBAMetricsHistory(ctx context.Context, server models.ObaServer, agencies []models.ObaServer, response *metrics.OBAMetrics, observedAt time.Time) {
	if app.obaMetricsHistory == nil || response == nil {
		return
	}
	if len(agencies) == 0 && !server.IsServerScoped() {
		return
	}
	config := app.ConfigService.Config
	config.Mu.RLock()
	configured := false
	for _, current := range config.Servers {
		if current.ServerKey() == server.ServerKey() {
			configured = true
			break
		}
	}
	config.Mu.RUnlock()
	if !configured {
		return
	}
	app.obaMetricsHistory.RecordOBAMetrics(ctx, server, agencies, response, observedAt)
}

// retryStaticVersionHistory records the entry's static version whose history
// write failed, before anything this tick cites it (#590). It is a no-op when
// investigation storage is disabled or nothing is waiting, and it runs before
// the API ping because the publication does not depend on OBA.
func (app *Application) retryStaticVersionHistory(ctx context.Context, server models.ObaServer) {
	if app.HistoryService == nil || app.InvestigationDB == nil {
		return
	}
	app.HistoryService.RetryStaticVersion(ctx, server)
}

// vehiclePositionRecorder records the vehicle anomalies of one realtime
// snapshot in investigation history. *history.HistoryService implements it;
// tests substitute a fake.
type vehiclePositionRecorder interface {
	RecordVehiclePositions(ctx context.Context, server models.ObaServer, snapshot *models.RealtimeData, attributor metrics.VehicleAttributor, boxes *geo.BoundingBoxStore, lastSeen *metrics.VehicleLastSeen)
}

// recordVehicleHistory records the vehicle anomalies of the snapshot the
// vehicle passes just read, attributing vehicles with the same resolver. It is
// a no-op when investigation storage is disabled, and its failures never stop
// collection: HistoryService logs and reports them.
func (app *Application) recordVehicleHistory(ctx context.Context, server models.ObaServer, agencies []models.ObaServer, resolver gtfs.VehicleAttributionResolver) {
	if app.vehicleHistory == nil {
		return
	}
	snapshot := app.MetricsService.RealtimeStore.Get(server.ServerKey())
	if snapshot == nil {
		return
	}
	attributor := metrics.NewVehicleAttributor(server, agencies, resolver)
	app.vehicleHistory.RecordVehiclePositions(ctx, server, snapshot, attributor, app.MetricsService.BoundingBoxStore, app.MetricsService.VehicleLastSeen)
}

// refreshHistory waits for ticks using the previous config to finish writing.
// The loader has already published servers, so subsequent ticks use the new
// config. Keep database work outside the static store's refresh lock.
func (app *Application) refreshHistory(ctx context.Context, servers []models.ObaServer) {
	if app.HistoryService == nil || app.InvestigationDB == nil {
		return
	}
	app.collectMu.Lock()
	defer app.collectMu.Unlock()
	// A pass that a database failure cut short stays pending, so the next
	// refresh retries it instead of leaving departed servers open (#475).
	if app.historyStartupPending && app.reconcileUnmatchedEpisodesAtStartup(ctx, servers) {
		app.historyStartupPending = false
	}
	// If flushing/reconciling removed servers fails (including vehicle-anomaly
	// close), mark startup reconciliation pending so the next refresh retries.
	// That also reruns reconcileUnmatchedEpisodesAtStartup on the next refresh,
	// which is an idempotent no-op when unmatched episodes are already reconciled.
	if !app.flushRemovedServerHistory(ctx, servers) {
		app.historyStartupPending = true
	}
}

// flushRemovedServerHistory closes the open unmatched-stop and unmatched-trip
// episodes that no configured entry records any more as agency_removed, and
// drops them from history's memory: a whole server when its base URL is gone,
// the same way the startup pass closes a server removed while Watchdog was
// down (#475), and the removed agencies of a base URL.
//
// When an agency-scoped entry is removed from a base URL that retains a
// server-scoped entry, the server-scoped entry takes over any agency still
// covered by its static bundle, leaving its episodes open. An agency that is
// neither configured nor covered by the server-scoped bundle closes as
// agency_removed (#592). If the server-scoped static data is not yet loaded,
// the agency flush is skipped so episodes are not retired prematurely.
//
// It also closes the open vehicle-anomaly episodes that no configured entry
// keeps any more, so a server that left the configuration, or a feed that did,
// cannot keep an episode open until retention (#456).
func (app *Application) flushRemovedServerHistory(ctx context.Context, servers []models.ObaServer) bool {
	if app.HistoryService == nil {
		return true
	}
	configuredURLs := make(map[string]bool, len(servers))
	serverScopedServers := make(map[string]models.ObaServer)
	configuredAgencies := make(map[string]map[string]bool)
	for _, server := range servers {
		baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
		configuredURLs[baseURL] = true
		if server.IsServerScoped() {
			serverScopedServers[baseURL] = server
			continue
		}
		if configuredAgencies[baseURL] == nil {
			configuredAgencies[baseURL] = make(map[string]bool)
		}
		configuredAgencies[baseURL][server.AgencyID] = true
	}
	for _, baseURL := range app.HistoryService.TrackedServerURLs() {
		if !configuredURLs[baseURL] {
			app.HistoryService.CloseServer(ctx, baseURL)
			continue
		}

		// When a server-scoped entry is present on this base URL, include its
		// static agencies in the keep set so its agencies are not retired.
		// If an agency-scoped entry on the same base URL is removed, it is
		// omitted from keep and closes as agency_removed (#592).
		keep := make(map[string]bool)
		for agencyID := range configuredAgencies[baseURL] {
			keep[agencyID] = true
		}
		if _, hasServerScoped := serverScopedServers[baseURL]; hasServerScoped {
			staticAgencies, hasStatic := app.serverScopedAgencies(baseURL)
			if hasStatic {
				for agencyID := range staticAgencies {
					keep[agencyID] = true
				}
			} else {
				continue
			}
		}

		app.HistoryService.FlushAgencies(ctx, baseURL, keep)
	}

	app.HistoryService.ReconcileRemovedServers(ctx, servers)

	// Vehicle-anomaly episodes close the same way, against a synthetic
	// response of the feed that left, with the explicit reason of a server or
	// feed that left the configuration. Each server is bounded by its own
	// write timeout inside CloseOpenVehicleEpisodes (#466).
	return app.reconcileVehicleEpisodes(ctx, servers)
}

func (app *Application) reconcileVehicleEpisodes(ctx context.Context, servers []models.ObaServer) bool {
	if app.reconcileVehicleEpisodesHook != nil {
		return app.reconcileVehicleEpisodesHook(ctx, servers)
	}
	return app.HistoryService.ReconcileOpenVehicleEpisodes(ctx, servers)
}

// ReconcileHistoryAtStartup closes persisted episodes that left the
// configuration while Watchdog was down. If remote config is unavailable at
// startup, or the pass fails on a database error, the next valid refresh
// reconciles history instead.
func (app *Application) ReconcileHistoryAtStartup(ctx context.Context, servers []models.ObaServer) {
	if app.HistoryService == nil {
		return
	}
	if len(servers) == 0 {
		app.historyStartupPending = true
		return
	}
	if !app.reconcileUnmatchedEpisodesAtStartup(ctx, servers) {
		app.historyStartupPending = true
	}
	if !app.reconcileVehicleEpisodes(ctx, servers) {
		app.historyStartupPending = true
	}
}

// reconcileUnmatchedEpisodesAtStartup reports whether every load and close
// succeeded. For base URLs with a server-scoped entry, it resolves the
// static agencies so the server-scoped entry takes over agencies still
// covered by its bundle, closing any omitted agencies as agency_removed (#592).
// If a server-scoped entry's static bundle has not yet loaded, reconciliation
// for that URL is deferred and marked pending (returning false) so a later
// pass retries once static data publishes.
func (app *Application) reconcileUnmatchedEpisodesAtStartup(ctx context.Context, servers []models.ObaServer) bool {
	configuredAgencies := make(map[string]map[string]bool)
	serverByURL := make(map[string]models.ObaServer)
	serverScopedServers := make(map[string]models.ObaServer)
	allURLs := make(map[string]bool)
	for _, server := range servers {
		baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
		if baseURL == "" {
			continue
		}
		allURLs[baseURL] = true
		if server.IsServerScoped() {
			serverScopedServers[baseURL] = server
		} else {
			if configuredAgencies[baseURL] == nil {
				configuredAgencies[baseURL] = make(map[string]bool)
			}
			configuredAgencies[baseURL][server.AgencyID] = true
		}
		if _, exists := serverByURL[baseURL]; !exists {
			serverByURL[baseURL] = server
		}
	}
	ok := true
	for baseURL := range allURLs {
		keep := configuredAgencies[baseURL]
		if keep == nil {
			keep = make(map[string]bool)
		}
		sServer, hasServerScoped := serverScopedServers[baseURL]
		representative := serverByURL[baseURL]
		if hasServerScoped {
			representative = sServer
			staticAgencies, hasStatic := app.serverScopedAgencies(baseURL)
			if hasStatic {
				for agencyID := range staticAgencies {
					keep[agencyID] = true
				}
			} else if app.hasOpenUnmatchedEpisodes(ctx, baseURL) {
				ok = false
				continue
			} else if len(configuredAgencies[baseURL]) == 0 {
				continue
			}
		}
		if !app.HistoryService.ReconcileConfiguredAgencies(ctx, representative, keep) {
			ok = false
		}
	}

	if !app.HistoryService.ReconcileRemovedServers(ctx, servers) {
		ok = false
	}
	return ok
}

// serverScopedAgencies returns the agencies present in the static store for a
// server-scoped base URL.
func (app *Application) serverScopedAgencies(baseURL string) (map[string]bool, bool) {
	if app.GtfsService == nil || app.GtfsService.StaticStore == nil {
		return nil, false
	}
	prefix := models.ServerKeyPrefix(baseURL)
	agencies := make(map[string]bool)
	app.GtfsService.StaticStore.Range(func(serverKey string, _ *models.StaticData) bool {
		if strings.HasPrefix(serverKey, prefix) {
			agencyID := strings.TrimPrefix(serverKey, prefix)
			if agencyID != "" {
				agencies[agencyID] = true
			}
		}
		return true
	})
	if len(agencies) == 0 {
		return nil, false
	}
	return agencies, true
}

// hasOpenUnmatchedEpisodes reports whether any open unmatched-stop or
// unmatched-trip episodes exist in the database for the given base URL.
func (app *Application) hasOpenUnmatchedEpisodes(ctx context.Context, baseURL string) bool {
	if app.InvestigationDB == nil {
		return false
	}
	q := dbgen.New(app.InvestigationDB)
	stops, err := q.ListOpenUnmatchedStopEpisodesForServer(ctx, baseURL)
	if err != nil {
		return true
	}
	if len(stops) > 0 {
		return true
	}
	trips, err := q.ListOpenUnmatchedTripEpisodesForServer(ctx, baseURL)
	if err != nil {
		return true
	}
	return len(trips) > 0
}

// onStaticPublicationReconcileHistory retries startup reconciliation for a
// server-scoped entry when its static bundle publishes, closing any departed
// agency episodes that were pending static resolution (#592).
func (app *Application) onStaticPublicationReconcileHistory(server models.ObaServer) {
	if app.HistoryService == nil || app.InvestigationDB == nil {
		return
	}
	app.collectMu.Lock()
	defer app.collectMu.Unlock()
	if !app.historyStartupPending {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), historyFlushTimeout)
	defer cancel()

	var servers []models.ObaServer
	if app.ConfigService != nil && app.ConfigService.Config != nil {
		config := app.ConfigService.Config
		config.Mu.RLock()
		servers = config.Servers
		config.Mu.RUnlock()
	} else {
		servers = []models.ObaServer{server}
	}

	if app.reconcileUnmatchedEpisodesAtStartup(ctx, servers) {
		app.historyStartupPending = false
	}
}

// FlushHistory waits for an in-flight collection cycle to finish, then saves
// the last-reported times of every open unmatched-stop and unmatched-trip
// episode. main calls it on clean shutdown, after the collection context is
// canceled. With investigation storage disabled there is nothing to save, so
// it returns without waiting for the cycle.
func (app *Application) FlushHistory() {
	if app.HistoryService == nil || app.InvestigationDB == nil {
		return
	}
	app.collectMu.Lock()
	defer app.collectMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), historyFlushTimeout)
	defer cancel()
	app.HistoryService.Flush(ctx)
}
