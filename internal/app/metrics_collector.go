package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getsentry/sentry-go"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// Bounded concurrency for collection. These caps keep goroutine and
// connection growth under control as the number of monitored agencies grows.
// They fit within the pooled HTTP transport limits
// (MaxIdleConnsPerHost 10) so concurrency does not exhaust keep-alive slots.
// Declared as vars so tests can lower them without changing production code.
var (
	maxConcurrentCollections  = 8
	maxConcurrentAgencyChecks = 8
)

// cycleTimeout derives the per-cycle deadline: twice the fetch interval.
//
// The deadline bounds a cycle so stalled work cannot accumulate into later
// cycles; it is not a guarantee that every degraded entry finishes inside
// it. SDK calls (server ping, vehicles-for-agency) are configured with
// option.WithMaxRetries(0) so a hanging step fails within a single request
// timeout rather than consuming roughly three timeouts in retries. Even so,
// multi-feed or many-agency chains can still exceed the deadline. When that
// happens the cycle cancels, the
// completion gauge holds, and round-robin admission spreads the skipped work
// fairly across subsequent cycles while the per-entry gauges keep reporting
// whatever each entry last managed to collect.
//
// Overrun never overlaps: the ticker loop calls collectOnce synchronously,
// so after a long cycle the single pending tick simply starts the next one.
// The TryLock in collectOnce remains as a backstop against concurrent
// callers. The stalled alert (3x-interval window) therefore fires only when
// the loop truly cannot complete a pass, not when a single upstream is slow.
func (app *Application) cycleTimeout() time.Duration {
	interval := app.ConfigService.Config.FetchInterval
	if interval <= 0 {
		interval = 30
	}
	return 2 * time.Duration(interval) * time.Second
}

// agencyMismatchRefreshRetries bounds the retries of a refresh campaign started
// because backend static agency coverage differs from Watchdog's snapshot.
const agencyMismatchRefreshRetries = 3

// StartMetricsCollection begins a background goroutine that continuously
// collects metrics from all configured OBA servers at a regular interval.
//
// It uses a time.Ticker based on the FetchInterval from the configuration. The
// ticker triggers every FetchInterval seconds, allowing the application to
// periodically collect and update metrics related to OBA servers listed in
// the config.
//
// Server-scope behavior (added with the redesign):
//   - For each configured entry, ResolveScope returns either an AgencyScope
//     (one agency) or a ServerScope (potentially many agencies). The collector
//     fans out into the per-agency pipeline once per agency reported by OBA.
//   - In server-mode, /api/where/metrics.json is probed every tick to discover
//     which configured agencies are present in OBA's loaded static coverage. Static feed-to-agency
//     mappings are emitted separately when each source feed is parsed.
//
// The collection routine gracefully shuts down when the provided context is
// canceled, allowing the application to cleanly exit or restart.
//
// Purpose:
//   - Ensure consistent collection of operational, transit, and health-related
//     metrics.
//   - Drive metrics exposed on Prometheus endpoints, used in dashboards and
//     alerts.
//   - Monitor reliability and correctness of OBA and GTFS-RT server
//     integrations.
func (app *Application) StartMetricsCollection(ctx context.Context) {
	ticker := time.NewTicker(time.Duration(app.ConfigService.Config.FetchInterval) * time.Second)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				app.Logger.Info("Stopping metrics collection routine")
				return
			case <-ticker.C:
				app.collectOnce(ctx)
			}
		}
	}()
}

// collectOnce runs one collection tick over the currently configured servers.
//
// A tick over zero servers (possible with --config-url when the remote config
// was empty or invalid at boot) collects nothing and deliberately does not
// advance watchdog_collection_last_completed_timestamp_seconds: a fresh
// timestamp with up==1 is read as "Watchdog current", and an idle process
// must not claim that. watchdog_configured_servers reports the zero.
func (app *Application) collectOnce(ctx context.Context) {
	// Never overlap cycles: the ticker goroutine is sequential, and this
	// TryLock also protects against concurrent manual callers. A skipped
	// tick simply waits for the next interval.
	if !app.collectMu.TryLock() {
		app.Logger.Warn("Skipping collection tick: previous cycle still running")
		return
	}
	defer app.collectMu.Unlock()

	// Resolve scopes against a consistent static/config view, but
	// collect outside the refresh lock: collection makes upstream
	// network calls and must not stall static publication or config
	// refreshes. A server pruned mid-tick is retired on the next
	// refresh through KnownServerSet.DepartedURLs.
	type collectionTarget struct {
		server models.ObaServer
		scope  config.Scope
	}
	var targets []collectionTarget
	app.GtfsService.StaticStore.WithRefreshLock(func() {
		for _, server := range app.ConfigService.Config.GetServers() {
			scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
			targets = append(targets, collectionTarget{server: server, scope: scope})
		}
	})
	if len(targets) == 0 {
		return
	}
	// Bound the whole cycle so stalled endpoints cannot accumulate into
	// later ticks. Shutdown (ctx) cancels through the derived context.
	cycleCtx, cancel := context.WithTimeout(ctx, app.cycleTimeout())
	defer cancel()

	// Bounded fan-out: acquire the slot before spawning the goroutine so
	// the number of live workers never exceeds the cap.
	//
	// Admission starts from a round-robin offset that advances every cycle,
	// so entries that sort late in configuration order cannot be starved
	// indefinitely when the shared cycle deadline cuts a cycle short: each
	// entry reaches the front of the admission order within len(targets)
	// cycles.
	limit := maxConcurrentCollections
	if limit <= 0 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	// Entries sharing a backend share one static bundle check per tick.
	metadataChecks := make(map[string]*sync.Once)
	metadataAllowed := make(map[string]bool)
	metadataNow := time.Now().UTC()
	backendEntries := make(map[string][]models.ObaServer)
	for _, target := range targets {
		key := utils.SanitizeServerURL(target.server.ObaBaseURL)
		if _, exists := metadataChecks[key]; !exists {
			metadataChecks[key] = &sync.Once{}
		}
		// A deployment is skipped only when every configured entry is backing
		// off. Snapshot this before collection workers can change backoff.
		retryAt, backingOff := app.ConfigService.BackoffStore.NextRetryAt(target.server.ServerKey())
		if !backingOff || !metadataNow.Before(retryAt) {
			metadataAllowed[key] = true
		}
		backendEntries[key] = append(backendEntries[key], target.server)
	}
	start := int(app.collectStart % uint64(len(targets)))
	app.collectStart++
launch:
	for i := range targets {
		target := targets[(start+i)%len(targets)]
		select {
		case sem <- struct{}{}:
		case <-cycleCtx.Done():
			break launch
		}
		if cycleCtx.Err() != nil {
			// Lost the race between a freed slot and the deadline: do not
			// start a worker that is already canceled.
			<-sem
			break launch
		}
		wg.Add(1)
		go func(t collectionTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			metadataDone := make(chan struct{})
			go func() {
				defer close(metadataDone)
				key := utils.SanitizeServerURL(t.server.ObaBaseURL)
				metadataChecks[key].Do(func() {
					app.checkDeploymentStaticBundle(cycleCtx, ctx, backendEntries[key], metadataAllowed[key])
				})
			}()
			app.collectForScope(cycleCtx, ctx, t.server, t.scope)
			<-metadataDone
		}(target)
	}
	wg.Wait()
	// Only advance the completion gauge when the cycle ran to completion.
	// A deadline-exceeded or canceled cycle leaves some agencies stale, so
	// it must not claim freshness.
	if cycleCtx.Err() == nil {
		app.MetricsService.ReportCollectionCompleted(time.Now())
	}
}

// collectForScope dispatches a single configured ObaServer entry through the
// per-scope collection pipeline.
//
//   - AgencyScope: delegates to CollectMetricsForServer, which fetches and
//     filters this entry's own GTFS-RT feed as part of the pipeline.
//   - ServerScope: probes /metrics.json, runs the agency-scoped checks once
//     for every agency that has a static bundle AND is reported by OBA, then
//     runs the GTFS-RT vehicle pass once for the whole server. Static-only
//     agencies (present locally but not reported by OBA) get
//     gtfs_static_agency_reported_by_oba = 0 and are left out of both.
//
// ctx bounds this cycle's collection work. campaignCtx outlives the cycle and
// parents background static refresh campaigns started from it, so they are
// not canceled when collectOnce returns.
func (app *Application) collectForScope(ctx, campaignCtx context.Context, server models.ObaServer, scope config.Scope) {
	app.retryStaticVersionHistory(ctx, server)
	switch s := scope.(type) {
	case config.AgencyScope:
		app.CollectMetricsForServer(ctx, server)
	case config.ServerScope:
		app.collectForServerScope(ctx, campaignCtx, server, s)
	default:
		app.Logger.Error("Unknown scope type", "server_name", server.ServerName)
	}
}

// agencyOffsetFor returns the round-robin start offset into this server's
// reported agencies for the per-agency fan-out, advancing the server's own
// counter. Rotation is per server (keyed by the server-scoped ServerKey) so
// one server's cadence never shifts another's, and a re-added server starts
// from zero because PruneStaleServers drops its counter with its other
// per-server state.
func (app *Application) agencyOffsetFor(server models.ObaServer, n int) int {
	if n <= 0 {
		return 0
	}
	key := server.ServerKey()
	app.agencyStartsMu.Lock()
	ctr, ok := app.agencyStarts[key]
	if !ok {
		ctr = &atomic.Uint64{}
		if app.agencyStarts == nil {
			app.agencyStarts = make(map[string]*atomic.Uint64)
		}
		app.agencyStarts[key] = ctr
	}
	app.agencyStartsMu.Unlock()
	return int((ctr.Add(1) - 1) % uint64(n))
}

// pruneAgencyOffsets drops rotation state for servers that left the
// configuration, using the same keep predicate as the other per-server
// stores. Rotation counters carry no signal worth keeping: a re-added
// server simply restarts its rotation.
func (app *Application) pruneAgencyOffsets(keep func(serverKey string) bool) {
	app.agencyStartsMu.Lock()
	defer app.agencyStartsMu.Unlock()
	for key := range app.agencyStarts {
		if !keep(key) {
			delete(app.agencyStarts, key)
		}
	}
}

// collectForServerScope runs the per-agency pipeline for every agency declared
// in the static store under this server's oba_base_url, gated on whether OBA
// reports the agency in its loaded static coverage.
//
// Three things happen exactly once per tick, regardless of how many agencies
// the server serves: the server is pinged, the RT feed is fetched (and stored
// under the server-scoped key), and the vehicle pass walks it. The per-agency
// loop covers only the checks that are genuinely per-agency. Walking the feed
// once per agency would multiply transition observations and file every
// vehicle under every agency's last-seen slot; attribution is the pass's job.
func (app *Application) collectForServerScope(ctx, campaignCtx context.Context, server models.ObaServer, scope config.ServerScope) {
	// The configuration alone decides this, so it runs before every early
	// return below: an empty scope or an unreachable server must not keep the
	// series of an agency that another entry now collects.
	retireSeparateAgencySeries(server, scope.SeparateAgencies)

	if len(scope.StaticAgencies) == 0 {
		app.Logger.Info("Server-scope entry has no static agencies yet; skipping tick", "server_name", server.ServerName)
		return
	}

	// Observe all static agencies before the API availability gate, and use
	// the same decisions throughout the tick even if metadata changes.
	now := app.BundleExpiry.now().UTC()
	withheldByAgency := make(map[string]bool, len(scope.StaticAgencies))
	for _, agency := range scope.StaticAgencies {
		entry := serverForAgency(server, agency.AgencyID, agency.AgencyName)
		withheld := app.observeStaticBundle(entry, now)
		app.MetricsService.ReportScheduledService(now, entry, withheld)
		withheldByAgency[agency.AgencyID] = withheld
	}

	// Honour the backoff written below on ping failure. Without this check the
	// server-scope path would re-ping a dead server on every tick and the
	// backoff state stored under the agency-less serverKey would never be read.
	if nextRetryAt, exists := app.ConfigService.BackoffStore.NextRetryAt(server.ServerKey()); exists && time.Now().UTC().Before(nextRetryAt) {
		app.Logger.Info("Skipping server-scope collection due to backoff",
			"server_name", server.ServerName, "next_retry_at", nextRetryAt)
		return
	}

	// Ping once per server: /current-time.json takes no agency parameter and
	// the ObaApiStatus gauge is server-scoped. This result and the backoff
	// under the agency-less key gate every per-agency check below.
	ok := app.MetricsService.ServerPing(ctx, server)
	if !ok {
		sanitizedURL := utils.SanitizeServerURL(server.ObaBaseURL)
		if ctx.Err() != nil {
			// The ping was canceled by the cycle deadline or shutdown:
			// incomplete collection, not a server outage. Preserve the
			// availability gauge written by earlier successful ticks and
			// the backoff state.
			app.Logger.Info("Skipping server-scope collection due to canceled ping",
				"server_name", server.ServerName, "oba_base_url", sanitizedURL)
			return
		}
		app.ConfigService.BackoffStore.UpdateBackoff(server.ServerKey())
		// serverPing reports the failure to Sentry, so this only logs.
		app.Logger.Info("Skipping server-scope collection due to ping failure",
			"server_name", server.ServerName, "oba_base_url", sanitizedURL)
		return
	}
	app.ConfigService.BackoffStore.ResetBackoff(server.ServerKey())

	// Probe /metrics.json for OBA's loaded static agency set.
	reportedAgencies, prefetchedMetrics, prefetchedAt, err := app.probeReportedAgencies(ctx, server)
	if err != nil {
		if ctx.Err() != nil {
			// Canceled by the cycle deadline or shutdown: incomplete
			// collection, not a coverage outage.
			app.Logger.Info("Skipping server-scope collection due to canceled coverage probe",
				"server_name", server.ServerName)
			return
		}
		// Coverage is unknown, not empty. Preserve the last successful vehicle
		// state rather than destructively retiring agencies on a probe failure.
		app.Logger.Warn("Failed to probe /metrics.json; preserving prior agency state for this tick",
			"server_name", server.ServerName, "error", err)
		report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
			Tags:  map[string]string{"server_name": server.ServerName},
			Level: sentry.LevelWarning,
		})
		return
	}
	// Backend coverage and Watchdog's published snapshot disagree: the backend
	// may have loaded newer static data. Refresh in the background; this does
	// not delay the rest of the tick, and the retirement below still runs now.
	// The campaign runs under campaignCtx so it survives the end of this cycle.
	localAgencyIDs := make([]string, 0, len(scope.StaticAgencies))
	for _, agency := range scope.StaticAgencies {
		localAgencyIDs = append(localAgencyIDs, agency.AgencyID)
	}
	backendOnly, localOnly := gtfs.DiffAgencySets(withoutSeparateAgencies(reportedAgencies, scope.SeparateAgencies), localAgencyIDs)
	app.GtfsService.RefreshOnAgencyMismatch(campaignCtx, server, backendOnly, localOnly, agencyMismatchRefreshRetries)

	// Resolve the agencies reported by OBA. These entries carry the
	// labels the vehicle pass emits, and the pass consults the route/trip index
	// to decide which of them owns each vehicle in the merged feed.
	reportedAgencyEntries := make([]models.ObaServer, 0, len(scope.StaticAgencies))
	allReportedAgenciesWithheld := true
	// Every other metric labels server_url with the sanitized base URL, and the
	// dashboard's $server_url variable is sourced from those series. Use the
	// same form here so these gauges join with the rest (and so credentials
	// embedded in the configured URL never reach a label).
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	for _, agency := range scope.StaticAgencies {
		reportedByOBA := reportedAgencies[agency.AgencyID]
		metrics.GtfsStaticAgencyReportedByOBA.WithLabelValues(
			agency.AgencyID,
			agency.AgencyName,
			server.ServerName,
			serverURL,
		).Set(boolToFloat(reportedByOBA))

		if reportedByOBA {
			reportedAgencyEntries = append(reportedAgencyEntries, serverForAgency(server, agency.AgencyID, agency.AgencyName))
			allReportedAgenciesWithheld = allReportedAgenciesWithheld && withheldByAgency[agency.AgencyID]
		} else {
			app.MetricsService.RetireInactiveVehicleAgency(serverForAgency(server, agency.AgencyID, agency.AgencyName))
		}
	}

	// No reported agency means there is nothing agency-scoped to check, nothing to
	// attribute a vehicle to, and no reason to spend an RT fetch. Returning
	// here rather than falling through also matters for correctness:
	// collectVehicleMetrics reads an empty agency slice as agency-mode, which
	// over a server-scoped entry would treat the consolidated feed as already
	// filtered to one configured agency.
	if len(reportedAgencyEntries) == 0 {
		app.MetricsService.RetireVehicleAttributionDiagnostics(server)
		app.MetricsService.RetireServerDataQualityCatchAll(server)
		// No agency is reported, but the response is authoritative: record
		// it so history closes the open episodes of agencies OBA stopped
		// listing instead of leaving them open for good (#438).
		app.recordOBAMetricsHistory(ctx, server, nil, prefetchedMetrics, prefetchedAt)
		return
	}

	// Fetch the RT feed ONCE for the whole server, stored under the
	// server-scoped key (oba_base_url + empty agency). The vehicle pass reads
	// that one key and attributes each vehicle to its owning agency, so there
	// is no need to register the same feed under every agency's key. A failed
	// fetch must not turn the cached snapshot into a new observation.
	// Per-agency OBA checks still run, but the vehicle pass is gated below.
	rtFetchSucceeded := true
	if err := app.GtfsService.FetchAndStoreGTFSRTFeed(ctx, server); err != nil {
		rtFetchSucceeded = false
		if ctx.Err() != nil {
			// Canceled by the cycle deadline or shutdown: incomplete
			// collection, not a feed outage. The pass below stays gated
			// and no failure is reported.
			app.Logger.Info("Skipping GTFS-RT vehicle pass due to canceled fetch",
				"server_name", server.ServerName)
		} else {
			app.Logger.Error("Failed to fetch and store GTFS-RT feed",
				"server_name", server.ServerName, "error", err)
			report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
				Tags: map[string]string{
					"server_name": server.ServerName,
				},
				Level: sentry.LevelError,
			})
		}
	} else if len(server.GtfsRTFeeds) > 0 {
		metrics.GtfsRtLastSuccessfulFetch.WithLabelValues(
			"",
			"",
			server.ServerName,
			utils.SanitizeServerURL(server.ObaBaseURL),
		).Set(float64(time.Now().UTC().Unix()))
	} else {
		metrics.GtfsRtLastSuccessfulFetch.DeleteLabelValues(
			"",
			"",
			server.ServerName,
			utils.SanitizeServerURL(server.ObaBaseURL),
		)
	}

	// Per-agency metric loop, run concurrently. Each worker runs only the
	// agency-scoped checks (CheckBundleExpiration, FetchObaAPIMetrics,
	// CountActiveVehiclesForAgency) — the shared ping above already gated
	// them, and the GTFS-RT vehicle pass runs once for the whole server after
	// this loop.
	// prefetchedMetrics is read-only after probeReportedAgencies returns, so
	// sharing it across workers is safe. reportedAgencyEntries is fixed
	// before fan-out and each worker receives its own struct copy.
	// Admission rotates across calls for the same anti-starvation reason as
	// the top-level targets, tracked per server so servers cannot shift
	// each other's rotation.
	agencyLimit := maxConcurrentAgencyChecks
	if agencyLimit <= 0 {
		agencyLimit = 1
	}
	agencySem := make(chan struct{}, agencyLimit)
	var agencyWg sync.WaitGroup
	// checkedAgencies collects the agencies whose metrics check ran on the
	// shared response; history records the response once, for all of them.
	var checkedMu sync.Mutex
	var checkedAgencies []models.ObaServer
	agencyStart := app.agencyOffsetFor(server, len(reportedAgencyEntries))
agencyLaunch:
	for i := range reportedAgencyEntries {
		agencyServer := reportedAgencyEntries[(agencyStart+i)%len(reportedAgencyEntries)]
		select {
		case agencySem <- struct{}{}:
		case <-ctx.Done():
			break agencyLaunch
		}
		if ctx.Err() != nil {
			// Lost the race between a freed slot and cancellation: do not
			// start a worker that is already canceled.
			<-agencySem
			break agencyLaunch
		}
		agencyWg.Add(1)
		go func(s models.ObaServer) {
			defer agencyWg.Done()
			defer func() { <-agencySem }()
			if response, _ := app.collectAgencyChecks(ctx, s, prefetchedMetrics, prefetchedAt, withheldByAgency[s.AgencyID]); response != nil {
				checkedMu.Lock()
				checkedAgencies = append(checkedAgencies, s)
				checkedMu.Unlock()
			}
		}(agencyServer)
	}
	agencyWg.Wait()
	app.recordOBAMetricsHistory(ctx, server, checkedAgencies, prefetchedMetrics, prefetchedAt)

	// One GTFS-RT vehicle pass for the whole server. Running it inside the
	// loop above would re-walk the same merged feed once per agency, which
	// inflates transition counters and files every vehicle under every agency's
	// last-seen slot. Never process the cached store after a failed fetch.
	if !rtFetchSucceeded {
		return
	}
	// The pass is shared by every agency of the merged bundle, so it is
	// withheld only when every one of them is (expired or backend behind).
	if allReportedAgenciesWithheld {
		for _, entry := range reportedAgencyEntries {
			app.MetricsService.RetireStaticDerivedVehicleSeries(entry)
		}
		app.MetricsService.RetireVehicleAttributionDiagnostics(server)
		app.MetricsService.RetireServerDataQualityCatchAll(server)
		return
	}
	resolver := separateAgencyResolver{
		VehicleAttributionResolver: app.MetricsService.RouteAgencyIndex.Snapshot(server.ServerKey()),
		separate:                   scope.SeparateAgencies,
	}
	app.collectVehicleMetrics(ctx, server, reportedAgencyEntries, resolver)
}

// CollectMetricsForServer performs all metric collection and validation logic
// for a single OBA server / agency, including fetching that entry's GTFS-RT
// feed. This is the agency-mode entry point.
//
// Ordering constraints:
//   - Backoff is non-blocking and lives in BackoffStore — not a time.Sleep.
//     Before each cycle agencyEntryAvailable tests NextRetryAt; if an entry is
//     still backing off, its entire collection is skipped this tick.
//   - The GTFS-RT feed must be in the realtime store before the vehicle pass
//     runs, so a failed fetch is a hard gate: we return rather than emit
//     metrics derived from a stale (or absent) feed.
func (app *Application) CollectMetricsForServer(ctx context.Context, server models.ObaServer) {
	now := app.BundleExpiry.now().UTC()
	withheld := app.observeStaticBundle(server, now)
	app.MetricsService.ReportScheduledService(now, server, withheld)

	if !app.agencyEntryAvailable(ctx, server) {
		return
	}
	// nil: agency-mode fetches its own response.
	if response, receivedAt := app.collectAgencyChecks(ctx, server, nil, time.Time{}, withheld); response != nil {
		app.recordOBAMetricsHistory(ctx, server, []models.ObaServer{server}, response, receivedAt)
	}

	if err := app.GtfsService.FetchAndStoreGTFSRTFeed(ctx, server); err != nil {
		if ctx.Err() != nil {
			// Canceled by the cycle deadline or shutdown: incomplete
			// collection, not a feed outage. The vehicle pass stays gated
			// and no failure is reported.
			app.Logger.Info("Skipping GTFS-RT vehicle pass due to canceled fetch",
				"agency_id", server.AgencyID, "server_name", server.ServerName)
			return
		}
		app.Logger.Error("Failed to fetch and store GTFS-RT feed", "error", err)
		report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
			Tags: map[string]string{
				"agency_id":   server.AgencyID,
				"agency_name": server.AgencyName,
				"server_name": server.ServerName,
			},
			Level: sentry.LevelError,
		})
		return
	}
	if len(server.GtfsRTFeeds) > 0 {
		metrics.GtfsRtLastSuccessfulFetch.WithLabelValues(
			server.AgencyID,
			server.AgencyName,
			server.ServerName,
			utils.SanitizeServerURL(server.ObaBaseURL),
		).Set(float64(time.Now().UTC().Unix()))
	} else {
		metrics.GtfsRtLastSuccessfulFetch.DeleteLabelValues(
			server.AgencyID,
			server.AgencyName,
			server.ServerName,
			utils.SanitizeServerURL(server.ObaBaseURL),
		)
	}

	// Vehicles are attributed and bounds-checked with the static bundle, so
	// an expired bundle, or one the backend does not serve yet, withholds the
	// pass rather than report results from the wrong bundle.
	if withheld {
		app.MetricsService.RetireStaticDerivedVehicleSeries(server)
		return
	}
	// nil agencies: the fetch has already filtered the store to vehicles
	// resolved to this configured agency.
	app.collectVehicleMetrics(ctx, server, nil, app.MetricsService.RouteAgencyIndex)
}

// agencyEntryAvailable applies the backoff and ping gate for one agency-scoped
// entry. It returns false when collection for this entry should stop for the
// tick: the entry is still backing off, or its ping failed (which grows the
// backoff). Server mode does not use it; collectForServerScope gates all of a
// server's agencies on one ping under the agency-less key.
func (app *Application) agencyEntryAvailable(ctx context.Context, server models.ObaServer) bool {
	// Check if server has an active backoff period
	nextRetryAt, exists := app.ConfigService.BackoffStore.NextRetryAt(server.ServerKey())
	if exists && time.Now().UTC().Before(nextRetryAt) {
		app.Logger.Info("Skipping metrics collection due to backoff",
			"agency_id", server.AgencyID, "server_name", server.ServerName, "next_retry_at", nextRetryAt)
		err := fmt.Errorf("skipping metrics collection for server %s due to backoff", server.ObaBaseURL)
		report.ReportErrorWithSentryOptions(utils.SanitizeErrorURL(err, server.ObaBaseURL, server.ObaApiKey), report.SentryReportOptions{
			Tags: map[string]string{
				"agency_id":   server.AgencyID,
				"agency_name": server.AgencyName,
				"server_name": server.ServerName,
			},
			ExtraContext: map[string]interface{}{
				"oba_base_url": utils.SanitizeServerURL(server.ObaBaseURL),
			},
			Level: sentry.LevelInfo,
		})
		return false
	}

	ok := app.MetricsService.ServerPing(ctx, server)
	if !ok {
		if ctx.Err() != nil {
			// The ping was canceled by the cycle deadline or shutdown:
			// incomplete collection, not a server outage. Preserve the
			// availability gauge and backoff state.
			app.Logger.Info("Skipping metrics collection due to canceled ping",
				"agency_id", server.AgencyID, "server_name", server.ServerName)
			return false
		}
		// serverPing reports the failure to Sentry, so this only logs.
		app.Logger.Error("Server ping failed",
			"agency_id", server.AgencyID, "agency_name", server.AgencyName, "server_name", server.ServerName)
		app.ConfigService.BackoffStore.UpdateBackoff(server.ServerKey())
		app.Logger.Info("Skipping further metrics collection for server due to ping failure")
		return false
	}

	app.Logger.Info("Server ping successful",
		"agency_id", server.AgencyID, "agency_name", server.AgencyName, "server_name", server.ServerName)
	app.ConfigService.BackoffStore.ResetBackoff(server.ServerKey())
	return true
}

// collectAgencyChecks runs the probes and validations that are scoped to a
// single agency and do NOT read the realtime store: bundle expiration, the OBA
// REST API metrics, and the vehicles-for-agency count. Each step
// logs-and-continues, because one failing probe should not suppress the
// others.
//
// Callers must pass the availability gate first: agencyEntryAvailable in
// agency mode, the shared server ping in server mode. Server-mode calls this
// once per OBA-reported agency; agency-mode calls it once for the configured
// entry. The GTFS-RT vehicle pass is deliberately NOT part of it — that pass
// runs once per server, in the caller.
//
// It returns the metrics.json response the OBA API check used and the time
// Watchdog received it, or nil when that check failed, so the caller can
// record the response in history.
func (app *Application) collectAgencyChecks(ctx context.Context, server models.ObaServer, prefetchedMetrics *metrics.OBAMetrics, prefetchedAt time.Time, withheld bool) (*metrics.OBAMetrics, time.Time) {
	_, _, err := app.MetricsService.CheckBundleExpiration(time.Now().UTC(), server)
	if err != nil {
		// checkBundleExpiration reports each of its failures to Sentry.
		// Reporting here as well would send every failure twice per tick, so
		// this only logs.
		app.Logger.Error("Failed to check GTFS bundle expiration", "error", err)
	}

	response, receivedAt, err := app.MetricsService.FetchObaAPIMetrics(ctx, server.AgencyID, server.AgencyName, server.ServerName, server.ObaBaseURL, server.ObaApiKey, prefetchedMetrics, prefetchedAt, withheld)
	if err != nil {
		if ctx.Err() != nil {
			// Canceled by the cycle deadline or shutdown: incomplete
			// collection, not an upstream failure.
			app.Logger.Info("Skipping OBA API metrics due to canceled context",
				"agency_id", server.AgencyID, "server_name", server.ServerName)
		} else {
			// fetchObaAPIMetrics reports each of its failures to Sentry with
			// the status code and sanitized URL. Reporting here as well would
			// send every failure twice per tick, so this only logs.
			app.Logger.Error("Failed to fetch OBA API metrics", "error", err)
		}
	}

	err = app.MetricsService.CountActiveVehiclesForAgency(ctx, server)
	if err != nil {
		if ctx.Err() != nil {
			// Canceled by the cycle deadline or shutdown: incomplete
			// collection, not an upstream failure.
			app.Logger.Info("Skipping vehicles-for-agency count due to canceled context",
				"agency_id", server.AgencyID, "server_name", server.ServerName)
		} else {
			// countActiveVehiclesForAgency reports each of its failures to
			// Sentry, so this only logs.
			app.Logger.Error("Failed to count vehicles from VehiclesForAgency API", "error", err)
		}
	}
	return response, receivedAt
}

// collectVehicleMetrics runs the three metric functions that read from the
// GTFS-RT realtime store, then records the snapshot's vehicle anomalies in
// investigation history. It walks the feed once and must therefore be called
// exactly once per server per tick.
//
// agencies is nil for an agency-scoped entry (the store is pre-filtered) and
// holds the OBA-reported agency entries for a server-scoped one (each vehicle is
// attributed through resolver, the route/trip index). See the
// scope-dispatch comment at the top of internal/metrics/vehicle_metrics.go.
func (app *Application) collectVehicleMetrics(ctx context.Context, server models.ObaServer, agencies []models.ObaServer, resolver gtfs.VehicleAttributionResolver) {
	// Each of the three passes reports its own failures to Sentry, so the
	// errors they return are only logged here.
	if err := app.MetricsService.CountVehiclePositions(server, agencies, resolver); err != nil {
		app.Logger.Error("Failed to count vehicle positions from GTFS-RT", "error", err)
	}

	if err := app.MetricsService.TrackVehicleTelemetry(server, agencies, resolver); err != nil {
		app.Logger.Error("Failed to track vehicle reporting frequency", "error", err)
	}

	if err := app.MetricsService.TrackInvalidVehiclesAndStoppedOutOfBounds(server, agencies, resolver); err != nil {
		app.Logger.Error("Failed to count invalid vehicle coordinates", "error", err)
	}

	app.recordVehicleHistory(ctx, server, agencies, resolver)
}

// serverForAgency returns a copy of `server` with the given agency_id /
// agency_name populated. Used by collectForServerScope to materialize the
// per-agency entry the existing pipeline expects.
func serverForAgency(server models.ObaServer, agencyID, agencyName string) models.ObaServer {
	return models.ObaServer{
		ServerName:      server.ServerName,
		AgencyID:        agencyID,
		AgencyName:      agencyName,
		ObaBaseURL:      server.ObaBaseURL,
		ObaApiKey:       server.ObaApiKey,
		GtfsStaticFeeds: server.GtfsStaticFeeds,
		GtfsRTFeeds:     server.GtfsRTFeeds,
	}
}

// boolToFloat converts a bool to the float64 Prometheus expects for gauge
// values (1.0 for true, 0.0 for false).
func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// probeReportedAgencies fetches /api/where/metrics.json for the given server and
// returns the set of agency IDs OBA currently reports, along with the parsed
// response so the caller can pass it into the per-agency metrics calls rather
// than refetching the same body once per agency. Returns an empty map (not an
// error) if the response is missing or malformed — the caller treats empty as
// "no agencies reported this tick" so static-only metrics keep emitting.
func (app *Application) probeReportedAgencies(ctx context.Context, server models.ObaServer) (map[string]bool, *metrics.OBAMetrics, time.Time, error) {
	endpoint := fmt.Sprintf("%s/api/where/metrics.json?key=%s", server.ObaBaseURL, url.QueryEscape(server.ObaApiKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		// The parse error can echo the endpoint, which carries the API key.
		return nil, nil, time.Time{}, utils.SanitizeErrorURL(fmt.Errorf("build /metrics.json request: %w", err), server.ObaBaseURL, server.ObaApiKey)
	}

	client := app.MetricsService.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	// Go sets Referer to the previous URL, query included, so a redirect
	// would otherwise send the API key to the next host.
	resp, err := utils.ClientWithoutQueryReferer(client).Do(req)
	if err != nil {
		// The *url.Error from client.Do repeats the raw request URL,
		// including ?key=, and the caller logs and reports this error.
		return nil, nil, time.Time{}, utils.SanitizeErrorURL(fmt.Errorf("fetch /metrics.json: %w", err), server.ObaBaseURL, server.ObaApiKey)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, time.Time{}, fmt.Errorf("/metrics.json returned %d", resp.StatusCode)
	}
	// Reuse the metrics package's response type so the two decoders of this
	// endpoint can never drift apart. Only entry.AgencyIDs is read here; the
	// rest of the body is returned for fetchObaAPIMetrics to read per agency.
	var decoded metrics.OBAMetrics
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("decode /metrics.json: %w", err)
	}
	// A body without a usable agency list (an error envelope, a missing
	// entry, null) decodes cleanly but would read as "no agency is covered"
	// and retire every agency on the server. It means coverage is unknown, so
	// fail the probe the same way a non-200 status does.
	if !decoded.ReportsAgencyList() {
		return nil, nil, time.Time{}, fmt.Errorf("/metrics.json response has no agency list (code %d)", decoded.Code)
	}
	receivedAt := time.Now().UTC()

	out := make(map[string]bool, len(decoded.Data.Entry.AgencyIDs))
	for _, id := range decoded.Data.Entry.AgencyIDs {
		out[id] = true
	}
	return out, &decoded, receivedAt, nil
}
