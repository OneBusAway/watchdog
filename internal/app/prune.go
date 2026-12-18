package app

import (
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// PruneStaleServers drops every trace of servers that are no longer in the
// configuration: their entries in the in-memory stores, and the Prometheus
// series they published.
//
// It is called after a successful --config-url refresh. Without it a server
// removed from the config keeps its parsed bundle, bounding box, realtime
// feed, route index, last-seen vehicles, tracked unmatched stops and backoff
// state resident for the life of the process, and /metrics keeps advertising
// it — frozen at whatever value it last reported, which reads to an alert as
// a healthy server rather than an absent one.
//
// Backoff state is worth dropping for a second reason: it has no TTL of its
// own, so a server that is later re-added would otherwise inherit a stale
// NextRetryAt and be skipped for its first collection ticks before it has
// failed at anything.
//
// The keep rule follows the two scoping modes:
//
//   - An agency-scoped entry (agency_id set) owns exactly one serverKey.
//   - A server-scoped entry owns every key under its oba_base_url, because
//     its agencies are discovered from agency.txt and never appear in the
//     config at all.
//
// Both kinds can share an oba_base_url, so a base URL claimed by any
// server-scoped entry keeps all of its keys.
func (app *Application) PruneStaleServers(servers []models.ObaServer) {
	configuredURLs := make(map[string]bool, len(servers))
	for _, server := range servers {
		configuredURLs[utils.SanitizeServerURL(server.ObaBaseURL)] = true
	}

	// models.ObaServer.OwnsServerKey is the single definition of the ownership
	// rule described above; keeping it there means this predicate, the scope
	// resolver, and anything added later cannot drift apart on it.
	keep := func(serverKey string) bool {
		for _, server := range servers {
			if server.OwnsServerKey(serverKey) {
				return true
			}
		}
		return false
	}

	// Removed keys drive the per-agency series retirement at the bottom: an
	// agency that left a server which is itself still configured has no other
	// signal that it is gone.
	removed := make(map[string]bool)
	for _, keys := range [][]string{
		app.GtfsService.StaticStore.Prune(keep),
		app.GtfsService.RealtimeStore.Prune(keep),
		app.GtfsService.BoundingBoxStore.Prune(keep),
		app.MetricsService.VehicleLastSeen.Prune(keep),
		app.MetricsService.FeedFreshness.Prune(keep),
		app.MetricsService.StaticFeedMappings.Prune(keep),
		app.MetricsService.UnmatchedStopTracker.Prune(keep),
		app.ConfigService.BackoffStore.Prune(keep),
	} {
		for _, key := range keys {
			removed[key] = true
		}
	}

	// The route index follows the same composite-key ownership rules as the
	// other stores. In particular, server-mode owns only its empty-agency key;
	// discovered agency static keys do not own the attribution entry.
	app.GtfsService.RouteAgencyIndex.PruneServers(func(serverKey string) bool {
		for _, server := range servers {
			if server.OwnsServerKey(serverKey) {
				return true
			}
		}
		return false
	})

	// Rotation counters are per-server state like the rest: a departed
	// server's counter goes with it, so a re-added server restarts its
	// agency rotation instead of resuming a stale offset.
	app.pruneAgencyOffsets(keep)

	// Metadata backoff and fallback timing are per deployment.
	app.StaticBundleWatch.Prune(servers)
	app.BundleExpiry.Prune(keep)
	if app.HistoryService != nil {
		app.HistoryService.PruneStaticVersions(servers)
	}

	// Retire the metric series. A server that left entirely loses everything
	// under its server_url; an agency that left a server which is still
	// configured loses only its own agency-labelled series, so the server's
	// own gauges (oba_api_status and friends) keep reporting.
	//
	// Server-level retirement asks KnownServers rather than reading the keys
	// removed just above, because a collection tick snapshots the server list
	// at its top: a refresh can land mid-tick and the in-flight tick can
	// re-create a departed server's gauges after this function retired them.
	// When that write is a failed ping it touches no store, so a
	// store-key-driven prune would never notice the server again and the
	// resurrected series would sit on /metrics frozen at 0 forever — which
	// reads to an alert as a hard outage rather than an absent server. See
	// KnownServerSet.DepartedURLs.
	departedURLs := make(map[string]bool)
	for _, serverURL := range app.KnownServers.DepartedURLs(servers) {
		departedURLs[serverURL] = true
	}
	// A removed key whose URL is not configured now is also a departure. For a
	// process that has recorded every config it loaded this adds nothing —
	// DepartedURLs already covers it — but it keeps this function correct on
	// its own terms rather than only in combination with how KnownServers is
	// seeded and recorded elsewhere.
	for key := range removed {
		if serverURL, _, ok := models.ParseServerKey(key); ok && !configuredURLs[serverURL] {
			departedURLs[serverURL] = true
		}
	}
	for serverURL := range departedURLs {
		// Every departed URL is revisited on every refresh, so log only when
		// there was something to retire: otherwise a server removed months ago
		// writes a line a minute for the life of the process.
		if deleted := metrics.DeleteSeriesForServer(serverURL); deleted > 0 {
			app.Logger.Info("Pruned departed server", "server_url", serverURL, "series_deleted", deleted)
		}
	}
	for key := range removed {
		serverURL, agencyID, ok := models.ParseServerKey(key)
		if !ok || departedURLs[serverURL] {
			continue
		}
		if agencyID == "" {
			// The server-scoped key stopped being owned while its URL stayed
			// configured: a server-scoped entry was replaced by agency-scoped
			// ones. Its agency-less series have no writer any more.
			if deleted := metrics.DeleteSeriesForServerScope(serverURL); deleted > 0 {
				app.Logger.Info("Retired server-scoped series after a scope change",
					"server_url", serverURL, "series_deleted", deleted)
			}
			continue
		}
		app.Logger.Info("Pruned departed agency", "server_url", serverURL, "agency_id", agencyID,
			"series_deleted", metrics.DeleteSeriesForAgency(serverURL, agencyID))
	}

	app.retireRenamedSeries(servers)
}

// retireRenamedSeries deletes the series left under the old server_name or
// agency_name of an entry that was renamed. The entry's ServerKey is unchanged,
// so nothing above sees it as gone, and its stores and history stay as they
// are: only the labels moved. Without this an oba_api_status that was 0 at the
// rename would keep its alert firing after the server recovered.
//
// Counters restart from zero under the new name. Prometheus keeps the samples
// it already scraped, so a rate summed without the name label covers both.
func (app *Application) retireRenamedSeries(servers []models.ObaServer) {
	retired := app.KnownServers.RetiredNames(servers)
	// Like departed URLs, old names are revisited on every refresh, so log only
	// when there was something to retire.
	for _, old := range retired.servers {
		if deleted := metrics.DeleteSeriesForServerName(old.serverName, old.serverURL); deleted > 0 {
			app.Logger.Info("Retired series of a renamed server", "server_url", old.serverURL,
				"old_server_name", old.serverName, "series_deleted", deleted)
		}
	}
	for _, old := range retired.entries {
		if deleted := app.retireRenamedEntry(old.server, old.serverName); deleted > 0 {
			app.Logger.Info("Retired series of a renamed entry", "server_url", utils.SanitizeServerURL(old.server.ObaBaseURL),
				"agency_id", old.server.AgencyID, "old_server_name", old.serverName, "series_deleted", deleted)
		}
	}
	for _, old := range retired.agencies {
		if deleted := metrics.DeleteSeriesForAgencyName(old.serverURL, old.agencyID, old.agencyName); deleted > 0 {
			app.Logger.Info("Retired series of a renamed agency", "server_url", old.serverURL,
				"agency_id", old.agencyID, "old_agency_name", old.agencyName, "series_deleted", deleted)
		}
	}
}

// retireRenamedEntry deletes one entry's own series under a server_name that
// another entry on the same base URL still uses. Series with no agency_id, such
// as oba_api_status, are shared by every entry with that name and stay.
func (app *Application) retireRenamedEntry(server models.ObaServer, oldName string) int {
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	if !server.IsServerScoped() {
		return metrics.DeleteSeriesForServerAgency(oldName, serverURL, server.AgencyID)
	}
	deleted := metrics.DeleteServerScopeSeriesForName(oldName, serverURL)
	// The scope leaves out agencies that have their own entry, so a sibling
	// using the old name keeps its series.
	if scope, ok := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex).(config.ServerScope); ok {
		for _, agency := range scope.StaticAgencies {
			deleted += metrics.DeleteSeriesForServerAgency(oldName, serverURL, agency.AgencyID)
		}
	}
	return deleted
}
