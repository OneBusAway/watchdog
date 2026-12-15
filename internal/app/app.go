package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"watchdog.onebusaway.org/internal/backup"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/history"
	"watchdog.onebusaway.org/internal/investigation"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// Application represents the main application structure.
// It holds references to the configuration service, GTFS service, metrics service,
// logger, and the application version.
// This structure is used to wire all dependencies together and provide a clean API for the application.
// It is initialized with the necessary services and can be used to start the application.
type Application struct {
	ConfigService  *config.ConfigService
	GtfsService    *gtfs.GtfsService
	MetricsService *metrics.MetricsService
	// KnownServers holds the identities of the servers in the most recently
	// seen configuration, so a --config-url refresh can tell newcomers (which
	// need an immediate bundle download) from servers it has already seen.
	KnownServers *KnownServerSet
	// StaticBundleWatch decides each tick whether a deployment's static
	// bundle is kept current by the backend metadata hash or needs a
	// fallback download.
	StaticBundleWatch *StaticBundleWatch
	// BundleExpiry reports each entry's static bundle expiring and recovering once.
	BundleExpiry *BundleExpiryReporter
	// InvestigationDB is the PostgreSQL pool for durable investigation
	// history, already migrated. It is nil when DATABASE_URL is unset or the
	// database was not connected then: PostgreSQL is optional, and every
	// user must treat nil as "investigation storage disabled".
	InvestigationDB *pgxpool.Pool
	// lateDB is a pool that connected after New (ConnectInvestigationDB).
	// Read the pool through db().
	lateDB atomic.Pointer[pgxpool.Pool]
	// InvestigationService serves the read-only Investigation API over
	// InvestigationDB. Routes registers its routes only when it is enabled,
	// which is when INVESTIGATION_API_TOKEN is set.
	InvestigationService *investigation.InvestigationService
	// HistoryService records observations in InvestigationDB. It is always
	// set, and does nothing when InvestigationDB is nil.
	HistoryService *history.HistoryService
	// BackupService watches the sidecar's Litestream replica in object
	// storage. It is nil when the WATCHDOG_SIDECAR_BACKUP_* variables are not all set,
	// and main.go starts it only when non-nil.
	BackupService *backup.Service
	// obaMetricsHistory records each successful OBA metrics response. It is
	// HistoryService when a database is set or awaited, and nil otherwise.
	obaMetricsHistory obaMetricsRecorder
	// vehicleHistory records the vehicle anomalies of each realtime
	// snapshot. It is HistoryService when a database is set or awaited, and nil
	// otherwise.
	vehicleHistory vehiclePositionRecorder
	Logger         *slog.Logger
	Version        string
	// collectMu serializes collection cycles so a new tick never overlaps
	// unfinished work from the previous tick. collectOnce takes it with
	// TryLock and skips the tick when it is already held. refreshHistory
	// and FlushHistory take it too, so a config refresh still writing
	// history can make a tick skip with "previous cycle still running".
	collectMu sync.Mutex
	// historyStartupPending is set before collection starts if remote config
	// is unavailable. The first valid refresh handles it under collectMu.
	historyStartupPending bool
	// reconcileVehicleEpisodesHook overrides HistoryService.ReconcileOpenVehicleEpisodes
	// in tests to isolate vehicle-reconciliation failures from unmatched-episode ones.
	reconcileVehicleEpisodesHook func(context.Context, []models.ObaServer) bool
	// agencyScopedBaseURLs tracks base URLs that have (or had) an agency-scoped
	// entry configured, so flushRemovedServerHistory only flushes removed
	// agency-scoped entries on shared base URLs and skips pure server-scoped URLs.
	agencyScopedBaseURLs map[string]bool
	// collectStart is the round-robin start offset into the collection
	// targets. Each cycle admits targets starting from this offset and then
	// advances it, so a shared cycle deadline cannot persistently starve
	// entries that sort later in configuration order. Only touched while
	// holding collectMu.
	collectStart uint64
	// agencyStarts holds a per-server round-robin offset for agency
	// admission order. Each server rotates independently so one server's
	// cadence can never shift another's: the offset advances only when that
	// server runs its per-agency fan-out. Entries are pruned alongside the
	// other per-server stores when servers leave the configuration.
	// Counters are atomic because concurrent server workers advance their
	// own; the map itself is guarded by agencyStartsMu.
	agencyStartsMu sync.Mutex
	agencyStarts   map[string]*atomic.Uint64
}

// New creates and wires all dependencies for the Application.
// Accepts config, logger, client, and version as arguments.
//
// Server-scope wiring (added with the redesign): the static store and route
// → agency index are now held by the Application so the metrics-collector can
// resolve scopes for both agency-mode and server-mode entries. The
// gtfs-service constructor receives the route index too so it can populate it
// during static-bundle parse.
//
// investigationTokens are the bearer tokens the Investigation API accepts,
// from investigation.AcceptedTokens. When empty, the API is disabled.
//
// ctx is canceled at shutdown.
//
// backupCfg configures the sidecar backup freshness check, from
// backup.ConfigFromEnv. nil disables it.
func New(ctx context.Context, cfg *config.Config, logger *slog.Logger, client *http.Client, version string, droppedStore *config.DroppedServersStore, investigationDB *pgxpool.Pool, investigationTokens []string, backupCfg *backup.Config) *Application {

	staticStore := gtfs.NewStaticStore()
	staticStore.SetConfiguredServers(cfg.GetServers())
	staticStore.SetTripIndexEnabled(investigationDB != nil)
	realtimeStore := gtfs.NewRealtimeStore()
	boundingBoxStore := geo.NewBoundingBoxStore()
	routeAgencyIndex := gtfs.NewRouteAgencyIndex()
	vehicleLastSeen := metrics.NewVehicleLastSeen()
	unmatchedStopTracker := metrics.NewUnmatchedStopTracker()
	backoffStore := config.NewBackoffStore()

	obaSDKClientCache := NewObaSDKClientCache(client)
	configService := config.NewConfigService(logger, client, cfg, backoffStore, droppedStore)
	gtfsService := gtfs.NewGtfsService(staticStore, realtimeStore, boundingBoxStore, routeAgencyIndex, logger, client)
	metricsService := metrics.NewMetricsService(staticStore, realtimeStore, boundingBoxStore, routeAgencyIndex, vehicleLastSeen, unmatchedStopTracker, logger, client, obaSDKClientCache.For)
	metricsService.ReportCollectionInterval(time.Duration(cfg.FetchInterval) * time.Second)
	gtfsService.SetBackendCheckInterval(time.Duration(cfg.FetchInterval) * time.Second)
	metricsService.ReportServerInfo(cfg.GetServers())

	// Wire static bundle and backend hash metrics through callbacks so
	// the metrics package doesn't need to import gtfs (and vice versa).
	gtfsService.SetBackendHashObserver(func(server models.ObaServer, match *bool) {
		labels := []string{server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)}
		if match == nil {
			metrics.GtfsStaticBackendHashMatch.DeleteLabelValues(labels...)
		} else {
			metrics.GtfsStaticBackendHashMatch.WithLabelValues(labels...).Set(boolToFloat(*match))
		}
	})
	gtfsService.SetBundleObserver(metricsService.StaticBundleObserver())
	gtfsService.SetFeedMappingObserver(metricsService.StaticFeedMappingObserver())
	gtfsService.SetStaticRefreshObserver(metricsService.StaticRefreshObserver())
	gtfsService.SetStaticFeedRefreshObserver(metricsService.StaticFeedRefreshObserver())

	investigationService := investigation.NewInvestigationService(investigationDB, cfg.GetServers, investigationTokens, logger)
	investigationService.SetFetchInterval(time.Duration(cfg.FetchInterval) * time.Second)

	// History records each static publication with the bounding boxes the
	// collector computed for it. The observer returns at once when
	// investigation storage is disabled.
	historyService := history.NewHistoryService(investigationDB, logger, version, cfg.GetServers())
	historyService.SetStaticStore(staticStore)
	historyService.SetShutdownContext(ctx)
	historyService.SetFetchInterval(time.Duration(cfg.FetchInterval) * time.Second)
	var obaMetricsHistory obaMetricsRecorder
	var vehicleHistory vehiclePositionRecorder
	if investigationDB != nil {
		obaMetricsHistory = historyService
		vehicleHistory = historyService
	}

	var backupService *backup.Service
	if backupCfg != nil {
		backupService = backup.NewService(*backupCfg, logger, client)
	}

	app := &Application{
		ConfigService:  configService,
		GtfsService:    gtfsService,
		MetricsService: metricsService,
		// Seeded here rather than in main.go: cfg already carries the
		// boot-time server list by the time New is called, so seeding in the
		// constructor makes it impossible to forget and keeps the first
		// refresh after start-up from re-downloading every bundle.
		KnownServers:         NewKnownServerSet(cfg.GetServers()),
		StaticBundleWatch:    NewStaticBundleWatch(time.Duration(cfg.FetchInterval) * time.Second),
		BundleExpiry:         NewBundleExpiryReporter(),
		InvestigationDB:      investigationDB,
		InvestigationService: investigationService,
		HistoryService:       historyService,
		BackupService:        backupService,
		obaMetricsHistory:    obaMetricsHistory,
		vehicleHistory:       vehicleHistory,
		Logger:               logger,
		Version:              version,
		agencyScopedBaseURLs: agencyScopedBaseURLsFrom(cfg.GetServers()),
	}

	gtfsService.SetReplacedStaticHashLookup(historyService.ReplacedStaticHash)
	historyObserver := historyService.StaticVersionObserver()
	gtfsService.SetStaticVersionObserver(func(publication gtfs.StaticVersionPublication) {
		historyObserver(publication)
		if publication.Server.IsServerScoped() {
			app.onStaticPublicationReconcileHistory(publication.Server)
		}
	})

	return app
}

func agencyScopedBaseURLsFrom(servers []models.ObaServer) map[string]bool {
	urls := make(map[string]bool)
	for _, s := range servers {
		if !s.IsServerScoped() {
			if baseURL := utils.SanitizeServerURL(s.ObaBaseURL); baseURL != "" {
				urls[baseURL] = true
			}
		}
	}
	return urls
}
