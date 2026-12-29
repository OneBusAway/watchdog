package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	// Embedded zones back time.LoadLocation when the host's tz database lacks
	// an agency_timezone name, as newer Debian releases do for links like
	// US/Pacific unless tzdata-legacy is installed.
	_ "time/tzdata"

	"github.com/getsentry/sentry-go"
	"github.com/jackc/pgx/v5/pgxpool"
	"watchdog.onebusaway.org/internal/app"
	"watchdog.onebusaway.org/internal/backup"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/db"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/investigation"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// Application version injected at build time via ldflags.
// Defaults to "dev" when built without ldflags (e.g., go run).
var version = "dev"

func main() {
	var cfg config.Config

	flag.IntVar(&cfg.Port, "port", 4000, "API server port")
	flag.StringVar(&cfg.Env, "env", "development", "Environment (development|staging|production)")
	flag.IntVar(&cfg.FetchInterval, "fetch-interval", 30, "Interval (in seconds) at which the application fetches data from realtime APIs and updates Prometheus metrics")
	flag.IntVar(&cfg.HistoryRetentionDays, "history-retention-days", config.DefaultHistoryRetentionDays, "Number of days to retain investigation history")

	// Server-scope design (deliberate decision, see README "Two observation
	// modes: agency vs. server" and config.json.template):
	//
	// Every entry in config.json is server-scoped at the top level: server_name
	// is required, server_url is derived from oba_base_url, and the operator
	// lists the static feeds each server exposes. agency_id is optional.
	//   - With agency_id set, the entry is narrowed to one agency: its static
	//     snapshot and realtime feed are filtered to that agency.
	//   - Without agency_id, the entry is server-scoped: Watchdog probes
	//     /api/where/metrics.json each tick, cross-references the agencies
	//     IDs against the static feeds' agency.txt declarations, and runs the
	//     per-agency pipeline for every agency that has BOTH a static bundle
	//     AND is reported as currently served.
	//
	// Multi-agency static feeds are consolidated and pointer-shared in server
	// mode; agency mode stores only its owned static snapshot. Ambiguous feeds
	// are Sentry-warned and skipped at download time in server mode.

	var (
		showVersion = flag.Bool("version", false, "display version and exit")
		configFile  = flag.String("config-file", "", "Path to a local JSON configuration file")
		configURL   = flag.String("config-url", "", "URL to a remote JSON configuration file")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		os.Exit(0)
	}

	// Initialize a structured logger for the application
	// This logger will be used throughout the application for logging messages.
	// It can be configured to log to different outputs (e.g., console, file)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	logger.Info("Starting OneBusAway Watchdog", "version", version)
	// Load environment variables for configuration
	configAuthUser := os.Getenv("CONFIG_AUTH_USER")
	configAuthPass := os.Getenv("CONFIG_AUTH_PASS")

	// Validate that only one configuration source is specified
	// Either a config file or a remote config URL can be specified, but not both.
	err := config.ValidateConfigFlags(configFile, configURL)
	if err != nil {
		logger.Error("Error validating config flags", "err", err)
		flag.Usage()
		os.Exit(1)
	}
	if err := config.ValidateFetchInterval(cfg.FetchInterval); err != nil {
		logger.Error("Error validating config flags", "err", err, "fetch_interval", cfg.FetchInterval)
		flag.Usage()
		os.Exit(1)
	}
	if err := config.ValidateHistoryRetentionDays(cfg.HistoryRetentionDays); err != nil {
		logger.Error("Error validating config flags", "err", err, "history_retention_days", cfg.HistoryRetentionDays)
		flag.Usage()
		os.Exit(1)
	}

	// At this point, we are sure that all command line flags have been parsed
	// and we can proceed with the application initialization.

	// Create a context for the application
	// This context will be used to manage the application's lifecycle and cancel operations when needed.
	// It allows us to gracefully shut down the application and clean up resources.
	// we will use it to cancel and clean up routines when the application is shutting down.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Create a new HTTP client with a connection pool
	// This client will be reused across the application to avoid creating new connections for each request.
	// This is particularly useful for polling APIs like GTFS-RT endpoints.
	// It can be configured with timeouts, retries, etc.
	// Using a pooled client allows for better performance and resource management.
	client := app.NewPooledClient()

	// Initialize Sentry for error reporting before anything else that might
	// report an error. Configuration loading (below) validates servers and
	// reports invalid ones to Sentry, so Sentry must be live first — otherwise
	// those startup reports are captured by an uninitialized hub and lost.
	//
	// Note: you should have (SENTRY_DSN) environment variable set to your Sentry DSN.
	// Link to official documentation: https://docs.sentry.io/concepts/key-terms/dsn-explainer/
	report.SetupSentry()
	defer report.FlushSentry()
	report.ConfigureScope(cfg.Env, version)

	// Load the configuration from the specified source
	// If a config file is specified, load it from disk.
	// If a config URL is specified, fetch it over HTTP(S).
	// The dropped-servers store is shared between the initial load and the
	// periodic refresh so an invalid server is reported to Sentry only once.
	droppedStore := config.NewDroppedServersStore()
	var servers []models.ObaServer
	if *configFile != "" {
		servers, err = config.LoadConfigFromFile(*configFile, logger, droppedStore)
	} else if *configURL != "" {
		servers, err = config.LoadConfigFromURL(ctx, client, *configURL, configAuthUser, configAuthPass, 20, logger, droppedStore)
	}

	remote := *configURL != ""
	if config.ShouldExitOnStartupLoad(remote, servers, err) {
		if err != nil {
			logger.Error("Error loading configuration", "err", err)
		} else {
			logger.Error("Error: No servers found in configuration.")
		}
		os.Exit(1)
	}

	// A remote config that is empty, unreachable, or entirely invalid at boot
	// must not take the process down: exiting crash-loops the service into
	// suspension, and the RefreshConfig loop below recovers on its own once the
	// config is valid. Keep running with no servers (already reported to Sentry
	// by the loader) and let watchdog_configured_servers show the zero.
	if err != nil {
		logger.Error("Error loading remote configuration; starting with no servers until a refresh succeeds", "err", err)
		servers = nil
	} else if len(servers) == 0 {
		logger.Error("Remote configuration contained no valid servers; starting with no servers until a refresh succeeds")
		reportInitialRemoteConfigNoValidServers(*configURL, configAuthPass)
	}

	cfg.UpdateConfig(servers)

	// Connect to the optional PostgreSQL investigation store and apply any
	// pending schema migrations. See openInvestigationDB for why a failure
	// here never stops Watchdog.
	investigationDB := openInvestigationDB(ctx, os.Getenv("DATABASE_URL"), logger)
	if investigationDB != nil {
		defer investigationDB.Close()
	}

	// At this point, we have successfully loaded the configuration
	// and have a list of OBA servers to work with.

	// Initialize the application struct with all services
	// This includes the configuration service, GTFS service, and metrics service.
	// and the required dependencies.
	// this New() function is critical in understanding how we structure the application take a look at it.
	// and also take a look at service file in each package to see the dependencies and the exposed methods and function.
	// The Investigation API is enabled only when INVESTIGATION_API_TOKEN is
	// set. INVESTIGATION_API_TOKEN_NEXT is accepted too, so the token can be
	// rotated without downtime. The tokens are never logged.
	investigationTokens := investigation.AcceptedTokens(
		os.Getenv("INVESTIGATION_API_TOKEN"),
		os.Getenv("INVESTIGATION_API_TOKEN_NEXT"),
		logger,
	)

	// The sidecar backup freshness check is enabled only when every required
	// WATCHDOG_SIDECAR_BACKUP_* variable is set. A partial configuration is logged and
	// reported (by variable name, never value) and leaves it disabled.
	backupCfg := sidecarBackupConfig(logger)

	app := app.New(ctx, &cfg, logger, client, version, droppedStore, investigationDB, investigationTokens, backupCfg)

	// Insert the stop cluster scheme investigation history assigns stops
	// under, if it is missing. A no-op without the investigation store.
	app.HistoryService.EnsureClusterScheme(ctx)

	// Close episodes for agencies and servers removed while Watchdog was down.
	// If remote config is unavailable, defer to the first valid refresh.
	app.ReconcileHistoryAtStartup(ctx, servers)

	// Report the agencies Watchdog is tracking (those that passed config
	// validation). This runs once at startup; it is re-triggered only when the
	// remote config adds or removes an agency, never on the collection tick.
	app.MetricsService.ReportConfiguredServers(len(servers))
	app.MetricsService.ReportTrackedAgencies(servers)

	// From here we set up all dependencies and we are ready to start business logic.

	// Startup uses the same managed campaign as scheduled refreshes so a slow or
	// failing feed cannot block metrics collection or force successful peers to
	// be downloaded again on every retry.
	app.GtfsService.StartStaticRefreshCampaigns(ctx, servers, gtfs.StaticRefreshStartup, 20)

	// This function starts the metrics collection process
	// it intialize a routine the run every FetchInterval seconds (30 seconds by default)
	// and collects metrics from all configured OBA servers.
	app.StartMetricsCollection(ctx)

	// Static bundles are kept current inside the collection tick
	// (app.StaticBundleWatch): it reads the backend metadata hash and downloads
	// on a change, downloads every feed URL at least once a day whatever the
	// hash says, and every 2 hours once a bundle has expired.

	// Cron job to delete the data of vehicles that has not sent updates for 1 hour
	go app.MetricsService.VehicleLastSeen.ClearRoutine(ctx, 15*time.Minute, time.Hour)

	// Cron job to prune unmatched-stop gauge series that have not been seen for 24 hours
	go app.MetricsService.UnmatchedStopTracker.ClearRoutine(ctx, 15*time.Minute, 24*time.Hour)

	// Cron job to delete expired investigation history now and every 24 hours.
	// It reads the server list on every run, since --config-url can change it.
	app.HistoryService.SetRetentionPeriod(time.Duration(cfg.HistoryRetentionDays) * 24 * time.Hour)
	go app.HistoryService.RetentionRoutine(ctx, app.ConfigService.Config.GetServers)

	// List the sidecar's Litestream replica every minute and export how old
	// its newest backup object is. See internal/backup for the listing strategy.
	if app.BackupService != nil {
		go app.BackupService.Run(ctx, backup.DefaultCheckInterval)
	}

	// If a remote URL is specified, refresh the configuration every minute
	if *configURL != "" {
		go app.ConfigService.RefreshConfig(ctx, *configURL, configAuthUser, configAuthPass, time.Minute, 20, func(updated []models.ObaServer) {
			app.OnConfigUpdated(ctx, updated)
		})
	}

	// Start the HTTP server to serve the API and metrics endpoints
	// take a look at the app.Routes() function to see how we set up the routes.
	// This function returns an http.Handler that contains all the routes and middleware for the application.
	// The server will listen on the port specified in the configuration (4000 by default).
	// The server will handle incoming HTTP requests and route them to the appropriate handlers.
	// It will also expose Prometheus metrics at /metrics endpoint.
	// There is also a health check endpoint at /health that returns 200 OK if the server is running.

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      app.Routes(ctx),
		IdleTimeout:  time.Minute,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	logger.Info("starting server", "addr", srv.Addr, "env", cfg.Env)

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		logger.Info("Shutting down HTTP server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			report.ReportError(err, sentry.LevelError)
			logger.Error("HTTP server shutdown failed", "error", err)
		}
		// Collection stops with ctx; save the last-reported times of open
		// unmatched episodes before the database pool closes.
		app.FlushHistory()
	case err := <-serverErr:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return
		}
		report.ReportError(err, sentry.LevelFatal)
		report.FlushSentry()
		logger.Error(err.Error())
		os.Exit(1)
	}
}

func reportInitialRemoteConfigNoValidServers(configURL, configAuthPass string) {
	err := fmt.Errorf("initial remote configuration from %s contained no valid servers", configURL)
	err = utils.SanitizeErrorURL(err, configURL, configAuthPass)
	report.ReportErrorWithSentryOptions(err, report.SentryReportOptions{
		Tags:  utils.MakeMap("config_url", utils.SanitizeServerURL(configURL)),
		Level: sentry.LevelError,
	})
}

// investigationDBStartupTimeout bounds connecting and migrating at startup, so
// an unreachable database delays metrics collection by at most this long.
const investigationDBStartupTimeout = 30 * time.Second

// openInvestigationDB returns a migrated pool for the PostgreSQL investigation
// store, or nil when it is disabled or unavailable.
//
// PostgreSQL is optional (ADR 0001): Watchdog must keep collecting and
// exporting Prometheus metrics without it. So an empty databaseURL disables
// the store, and a connection or migration failure is logged and reported to
// Sentry but does not stop startup. There is no reconnect yet; recording
// PostgreSQL outages is deferred in the ADR, so a failed startup connection
// leaves the store disabled until the next restart.
//
// databaseURL contains a password and is never logged.
func openInvestigationDB(ctx context.Context, databaseURL string, logger *slog.Logger) *pgxpool.Pool {
	if databaseURL == "" {
		logger.Info("DATABASE_URL is not set; investigation storage is disabled")
		return nil
	}

	openCtx, cancel := context.WithTimeout(ctx, investigationDBStartupTimeout)
	defer cancel()

	pool, err := db.Open(openCtx, databaseURL, logger)
	if err != nil {
		logger.Error("Investigation database unavailable; continuing without investigation storage", "err", err)
		report.ReportError(fmt.Errorf("investigation database unavailable at startup: %w", err), sentry.LevelError)
		return nil
	}

	logger.Info("Investigation database connected and migrated")
	return pool
}

// sidecarBackupConfig reads the sidecar backup freshness check's configuration
// from the environment, or returns nil when the check is disabled. The
// credentials are never logged.
func sidecarBackupConfig(logger *slog.Logger) *backup.Config {
	cfg, err := backup.ConfigFromEnv(os.Getenv)
	switch {
	case err != nil:
		logger.Error("Sidecar backup freshness check disabled", "err", err)
		report.ReportError(err, sentry.LevelWarning)
	case cfg == nil:
		logger.Info("WATCHDOG_SIDECAR_BACKUP_* is not set; sidecar backup freshness check is disabled")
	}
	return cfg
}
