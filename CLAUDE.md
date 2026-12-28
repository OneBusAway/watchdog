# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Watchdog is a Go service that monitors [OneBusAway](https://onebusaway.org/) (OBA) REST API servers and their GTFS feeds, exposing the results as Prometheus metrics. It polls every configured OBA server on a fixed interval, validates static GTFS, GTFS-RT, and OBA API responses, and updates gauges/counters that Prometheus scrapes and Grafana visualizes. See `docs/METRICS.md` for the full metric catalog and interpretation guide.

## Commands

```bash
make test          # go test ./...   (unit tests; same as CI minus coverage)
make vet           # go vet ./...
make fmt           # gofmt -w .  (run before committing)
make compile       # CGO_ENABLED=0 go build -v -o . ./cmd/watchdog
make sqlc          # regenerate internal/db/dbgen from queries + migrations
make sqlc-check    # fail if internal/db/dbgen is stale (CI runs this)
make test-db       # PostgreSQL tests; needs WATCHDOG_TEST_DATABASE_URL

go test ./internal/metrics/...                          # single package
go test -run TestCheckBundleExpiration ./internal/metrics/   # single test

# Integration tests are gated behind a build tag and need a real config:
go test -tags=integration ./internal/integration/ -integration-config path/to/integration_config.json
```

CI (`.github/workflows/ci.yml`) runs `go test -v -coverprofile=profile.cov ./...` and uploads to Coveralls. Integration tests are NOT run in CI — they require live OBA/GTFS endpoints.

Running locally requires a `config.json` (git-ignored). Copy `config.json.template`, fill it in, then:
```bash
go run ./cmd/watchdog/ --config-file config.json
```
Or run the full stack (Watchdog :4000, Prometheus :9090, Grafana :3000) with `docker compose up --build`.

## Architecture

**Dependency wiring happens in one place.** `app.New()` (`internal/app/app.go`) constructs every store and service and injects them. `cmd/watchdog/main.go` is the only `main`: it parses flags, loads config, builds the `Application`, kicks off the background goroutines, and starts the HTTP server. When adding a service or store, wire it through `app.New()` rather than constructing it ad hoc — constructor injection is what makes the metric functions testable.

**Service / store separation.** Each domain package (`config`, `gtfs`, `geo`, `metrics`) exposes a `*Service` struct holding injected dependencies (logger, HTTP client, stores). The Service methods are thin wrappers that delegate to lowercase package-private functions (e.g. `MetricsService.CheckBundleExpiration` → `checkBundleExpiration`). The private functions take their dependencies as explicit args, so tests call them directly without building a full Service. Follow this pattern: exported method on the Service for production wiring, private function with explicit params for the logic.

**Stores are the shared state.** In-memory, `sync.RWMutex`-guarded caches passed by pointer so multiple services see the same data. All stores are keyed by a *server key* — `models.ServerKey(oba_base_url, agency_id)`, the sanitized base URL and the agency joined by `|`. Agency IDs are only unique within one OBA deployment, so nothing may be keyed on `agency_id` alone:
- `gtfs.StaticStore` — parsed GTFS static bundles. In agency-mode it stores only the configured agency's owned snapshot (routes, referenced services, stops, and parent stations). In server-mode one merged bundle pointer is registered under every agency `agency.txt` declares; its stop slice is the server-wide flattened set.
- `gtfs.RealtimeStore` — the most recent merged GTFS-RT feed per server key. A server-scoped entry stores its feed under the *server-scoped* key (`models.ServerKey(baseURL, "")`, empty agency), because the vehicle pass runs once for the whole server and reads that single key.
- `geo.BoundingBoxStore` — geographic bounds per server key (used to flag out-of-bounds vehicles). Agency-mode bounds come only from the retained snapshot and do not use the server union; server-mode retains the existing per-agency and union boxes.
- `gtfs.RouteAgencyIndex` — `route_id` and `trip_id` → `agency_id` (plus `agency_id` → `agency_name`), built during static-bundle parse and keyed by composite `ServerKey`. It is shared by agency-mode RT filtering and server-mode vehicle attribution.
- `metrics.VehicleLastSeen` — last-seen timestamps for telemetry/reporting-interval metrics; self-prunes via a `ClearRoutine` goroutine.
- `metrics.UnmatchedStopTracker` — label values of unmatched-stop gauge series so they can be deleted once unseen; also self-prunes via `ClearRoutine`.
- `config.BackoffStore` — per-server exponential backoff state.

**Background goroutines** (started from `main.go`): periodic metrics collection, vehicle last-seen cleanup, unmatched-stop series cleanup, (only with `--config-url`) a config refresh loop, and (only when the `WATCHDOG_SIDECAR_BACKUP_*` variables are set) the sidecar backup freshness check in `internal/backup`, which lists the sidecar's Litestream level-0 prefix in object storage every minute; its package doc explains the listing strategy. All take the root `context.Context` and exit cleanly on cancel. Static bundles are kept current by `app.StaticBundleWatch`, which runs inside the collection tick, once per deployment. It reads the backend metadata hash (with its own backoff, separate from the ping `BackoffStore`) so a changed bundle is picked up within minutes, and it starts a `fallback` download whenever the feed URL has not been downloaded for `gtfs.StaticFallbackEvery` (a day), whatever the hash says: a good hash never puts that daily download off. Once the deployment's bundle has expired it downloads the feed URL at once and every `gtfs.StaticFallbackEveryExpired` (2 hours). `app.BundleExpiry` withholds static-derived metrics while a bundle is expired or the backend is behind (it serves the bundle Watchdog replaced), and reports the cause to Sentry only after that feed URL check. Which refresh triggers count failed campaigns toward conservative mode is decided in one table, `staticTriggerPolicies` (`internal/gtfs/static_refresh_policy.go`); do not compare against a trigger name elsewhere.

**The collection loop is the heart of the system.** `StartMetricsCollection` (`internal/app/metrics_collector.go`) ticks every `--fetch-interval` seconds and dispatches each configured entry through `collectForScope`. Agency-scoped entries go to `CollectMetricsForServer`; server-scoped ones to `collectForServerScope`. Read those doc comments before changing anything. Three constraints matter:
- **Backoff is non-blocking and lives in `BackoffStore`** — not a `time.Sleep`. Agency-mode's `agencyEntryAvailable` checks `NextRetryAt`, then pings, for each entry. Server-mode does the same once per server at the top of `collectForServerScope`, under the agency-less server key, and that one result gates every agency's checks. A failed ping grows the backoff; a success resets it. This is intentional so backoff never exceeds the fetch interval and goroutines never overlap per server. Do not replace it with a blocking retry.
- **`FetchAndStoreGTFSRTFeed` gates the vehicle pass in both modes.** All three passes in `collectVehicleMetrics` (`CountVehiclePositions`, `TrackVehicleTelemetry`, `TrackInvalidVehiclesAndStoppedOutOfBounds`) read the realtime store. A failed fetch must never turn the cached snapshot into a new observation, so agency mode returns and server mode skips its shared vehicle pass while still allowing independent per-agency OBA checks to run. When no agency is live, server mode skips both the fetch and the pass. Everything before the RT fetch logs-and-continues in both modes; backoff and a failed ping stop a tick.
- **The server-mode vehicle pass runs once per server per tick, never once per agency.** `collectVehicleMetrics` walks the consolidated GTFS-RT feed and attributes each vehicle to its owning agency through `gtfs.RouteAgencyIndex` (`route_id` and `trip_id`). Calling it per agency re-walks the same merged feed, inflates transition counters, and files every vehicle under every agency's last-seen slot. In agency-mode, the realtime store is already filtered and the pass consumes that configured entry's snapshot. Its `agencies` argument is the scope dispatch: `nil` means agency-mode, non-nil means server-mode. This is why the per-agency probes live in `collectAgencyChecks` (bundle expiration, OBA API metrics, vehicles-for-agency) — both modes call them once per agency, while the server-mode ping and vehicle pass are deliberately outside that loop.

**Removing a server has to clean up after itself.** `app.PruneStaleServers` runs after every `--config-url` refresh: it drops the departed server's entries from every store *and* deletes its Prometheus series via `metrics.DeleteSeriesForServer`. Without the second half, `/metrics` keeps exposing the server frozen at its last value, which reads to an alert as healthy rather than absent. Metric vectors declared in `internal/metrics/metrics.go` are wrapped in `tracked(...)` so they register themselves for pruning — keep that wrapper when adding a vector.

Series retirement is deliberately *not* edge-triggered on "a store key was removed this refresh". A config refresh can land mid-tick, so the in-flight collection can re-write a departed server's gauges right after they were deleted; if that tick wrote nothing to a store (a failed ping only sets `oba_api_status` and grows the backoff), a key-driven prune would never notice again and the series would sit on `/metrics` forever. `PruneStaleServers` therefore also retires every base URL in `KnownServerSet.DepartedURLs` — everything ever configured that isn't configured now — so a resurrected series is cleaned up on the next refresh regardless of what resurrected it.

**Renames retire labels, not state.** `server_name` and `agency_name` are metric labels but not part of `ServerKey`, so renaming an entry leaves its stores and history alone. `PruneStaleServers` deletes the series under the old name through `KnownServerSet.RetiredNames`, on every refresh for the same mid-tick reason. Entries sharing an `oba_base_url` can share a `server_name`, so a name another entry still uses retires only the renamed entry's own series. Agency names a server-scoped entry reads from `agency.txt` are not covered.

**`app.KnownServerSet`** (`internal/app/newcomers.go`) is the memory of what the configuration used to look like, seeded in `app.New` from the boot config. It holds two spans deliberately: `keys` (`ServerKey()` identities, replaced wholesale each refresh) answers "which entries are new?" for `NewlyAddedServers`, which triggers an immediate bundle download so a newly added server doesn't wait for the backend hash or the fallback; `everConfiguredURLs` (base URLs, accumulated, never dropped) answers "what has ever departed?" for the pruning above. Newcomer-ness must be a property of the *config*, not of the stores: the refresh callback fires on every successful load, not only on change, so asking "does this server have a bundle yet?" makes a server whose download keeps failing a newcomer every single minute.

**Metrics are global `promauto` vectors** declared in `internal/metrics/metrics.go` and registered with the default registry at package init. Metric functions look up data from the stores and `.WithLabelValues(...).Set(...)`. Common label keys: `agency_id`, `agency_name`, `server_name`, `server_url`, `vehicle_id`. `/metrics` is served through a caching handler (`middleware.NewCachedPromHandler`, 10s) to limit scrape cost.

**Error reporting goes through `internal/report`** (Sentry wrapper). Collection code logs via the injected `slog.Logger` AND calls `report.ReportErrorWithSentryOptions` with a `server_name` tag — plus `agency_id`/`agency_name` when the step is agency-scoped — so failures are correlated per server and per agency. Match this dual logging when adding collection steps.

**The PostgreSQL investigation store is optional.** `internal/db` owns it: `db.Open` connects and applies the embedded `goose` migrations in `internal/db/migrations` (under an advisory lock), and `sqlc` generates typed queries from `internal/db/queries` into `internal/db/dbgen` (never edit that directory by hand; run `make sqlc`). `main.go` opens it only when `DATABASE_URL` is set and passes the pool to `app.New` as `Application.InvestigationDB`, which is nil when disabled or unreachable at startup. Collection must never depend on it: treat nil as "storage disabled" and keep exporting Prometheus metrics. Schema changes go in a new numbered migration file (never edit an applied one) plus the matching change to `docs/historical-investigation-schema.md`. The tests in `internal/db`, `internal/history`, and `internal/investigation` skip unless `WATCHDOG_TEST_DATABASE_URL` is set; CI provides one.

**The Investigation API requires a bearer token.** `internal/investigation` serves it through `InvestigationService` (design: `docs/investigation-api.md`). `main.go` reads `INVESTIGATION_API_TOKEN` and the optional `INVESTIGATION_API_TOKEN_NEXT` through `investigation.AcceptedTokens` and passes the result to `app.New`. `app.Routes` calls `InvestigationService.Register` only when the service is enabled, which needs `INVESTIGATION_API_TOKEN`; otherwise the routes return `404`. Register every endpoint with `s.get(router, path, handler)`, never on the router directly: `s.get` adds `GET` and `HEAD` behind the request pipeline (metrics, then `authenticate`, then the database check, then content negotiation). `authenticate` checks `Authorization: Bearer <token>` with `crypto/subtle.ConstantTimeCompare` against both tokens and returns `401` with `WWW-Authenticate: Bearer realm="watchdog-investigation"`. `_NEXT` exists for rotation: set `_NEXT`, update the client, move the value to `INVESTIGATION_API_TOKEN`, then clear `_NEXT`. Never log a token, put one in an error, or send one to Sentry.

**Config** can come from a local file (`--config-file`) or a remote URL (`--config-url`, optionally Basic-Auth'd via `CONFIG_AUTH_USER`/`CONFIG_AUTH_PASS`). Exactly one source is required (`config.ValidateConfigFlags`). A config is a JSON array of `models.ObaServer` objects.

## Testing notes

- Unit tests use `httptest` servers and fixtures under `testdata/`; the metrics package uses `go-vcr` cassettes (`internal/metrics/testdata/vcr/*.yaml`) to replay recorded OBA API responses. Each package has a `test_helpers.go` with constructors like `createTestServer`.
- Because metrics are global vars, tests that assert on them should reset/inspect via the prometheus client model rather than assuming a clean registry.
