// Package history records Watchdog's observations in the optional PostgreSQL
// investigation store, so problems can be investigated after the current
// upstream snapshot has moved on.
//
// Recording follows the design in docs/investigation-api.md, Section 6: it
// runs synchronously right after a collection step, only when the database is
// configured, and never stops collection (D18, D30). Watchdog writes only when
// something changes (D31), so the identity functions in identities.go run only
// inside a write that opens or closes an episode or records a new static
// version.
package history

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

// HistoryService holds the dependencies every recording step needs. Its
// methods are thin wrappers over the package-private functions, which take
// their dependencies as explicit parameters so tests can call them directly.
type HistoryService struct {
	// pool is the pool given to NewHistoryService, and latePool one that
	// connected afterwards (ConnectDatabase). Read them through db().
	pool     *pgxpool.Pool
	latePool atomic.Pointer[pgxpool.Pool]
	// awaitingPool is set while a configured database has not connected yet:
	// static publications are then kept instead of ignored.
	awaitingPool atomic.Bool
	logger       *slog.Logger
	version      string
	resolver     *ServerNameResolver
	static       *currentStatic
	// pendingStatic holds publications whose write failed, retried each
	// tick by RetryStaticVersion.
	pendingStatic *pendingStatic
	// failPollWrite, when set in tests, fails the write of the poll observed
	// at the given time with the error it returns.
	failPollWrite func(observedAt time.Time) error
	// unmatched holds each server's open unmatched-stop and unmatched-trip
	// episodes, so a poll that opens or closes nothing does not touch the
	// database.
	unmatched *openEpisodes
	// staticStore is Watchdog's static GTFS, read for stop and trip
	// metadata and trip schedules. It is nil until SetStaticStore is called;
	// stops then resolve as not found, unmatched trips get no metadata and
	// trips are not classified.
	staticStore *gtfs.StaticStore
	// lookupTrip looks a trip up in the compiled schedule for unmatched-trip
	// metadata. Nil uses the static store's ScheduleStore.LookupTrip. Tests
	// substitute a fake, since compiled schedules are built only from a
	// downloaded feed.
	lookupTrip func(serverKey, tripID string) gtfs.TripLookup
	// vehicles holds each server's open vehicle anomaly episodes, so a
	// snapshot that changes nothing does not touch the database.
	vehicles *openVehicleEpisodes
	// rules holds the vehicle anomaly rule versions in effect.
	rules *vehicleRuleVersions
	// ruleLogicVersion returns the logic version for an anomaly type. Nil
	// uses defaultRuleLogicVersion. Tests substitute an override to simulate
	// bumping a rule version.
	ruleLogicVersion func(anomaly vehicleAnomalyType) int32
	// fetchInterval is the collection interval the stale threshold is
	// derived from.
	fetchInterval time.Duration
	// startedAt is when this process started applying the vehicle anomaly
	// rules: the effective_at of any rule version it records.
	startedAt time.Time
	// shutdownCtx stops trigger 2 on the publication path.
	shutdownCtx context.Context
}

// NewHistoryService builds the service from the investigation pool (which may
// be nil), the logger, the Watchdog build version, and configured servers for
// canonical display name resolution. The version is recorded with history that
// depends on how Watchdog parsed its input.
func NewHistoryService(pool *pgxpool.Pool, logger *slog.Logger, version string, servers []models.ObaServer) *HistoryService {
	return &HistoryService{
		pool:          pool,
		shutdownCtx:   context.Background(),
		logger:        logger,
		version:       version,
		resolver:      NewServerNameResolver(servers),
		static:        newCurrentStatic(),
		pendingStatic: newPendingStatic(),
		unmatched:     newOpenEpisodes(),
		vehicles:      newOpenVehicleEpisodes(),
		rules:         &vehicleRuleVersions{},
		startedAt:     time.Now().UTC(),
	}
}

// db returns the investigation pool, or nil while there is none. Every
// method returns straight away in that case.
func (h *HistoryService) db() *pgxpool.Pool {
	if h.pool != nil {
		return h.pool
	}
	return h.latePool.Load()
}

// AwaitDatabase marks a configured database as not connected yet. Until
// ConnectDatabase or AbandonDatabase, the newest static publication of each
// server is kept for RetryStaticVersion.
func (h *HistoryService) AwaitDatabase() {
	h.awaitingPool.Store(true)
}

// ConnectDatabase starts recording into pool.
func (h *HistoryService) ConnectDatabase(pool *pgxpool.Pool) {
	h.latePool.Store(pool)
	h.awaitingPool.Store(false)
}

// AbandonDatabase gives up on the awaited database and drops the publications
// kept for it.
func (h *HistoryService) AbandonDatabase() {
	h.awaitingPool.Store(false)
	h.pendingStatic.prune(nil)
}

// SetStaticStore sets the static GTFS store that stop metadata is read from.
// app.New calls it once, before collection starts.
func (h *HistoryService) SetStaticStore(store *gtfs.StaticStore) {
	h.staticStore = store
}

// SetShutdownContext sets the context that is canceled at shutdown.
func (h *HistoryService) SetShutdownContext(ctx context.Context) {
	h.shutdownCtx = ctx
}

// SetServers updates the configured servers for canonical name resolution.
func (h *HistoryService) SetServers(servers []models.ObaServer) {
	if h.resolver == nil {
		h.resolver = NewServerNameResolver(servers)
		return
	}
	h.resolver.Update(servers)
}

// Resolver returns the active ServerNameResolver.
func (h *HistoryService) Resolver() *ServerNameResolver {
	return h.resolver
}

// EnsureServer resolves the server's canonical display name and records or
// updates its row in onebusaway_server.
func (h *HistoryService) EnsureServer(ctx context.Context, q *dbgen.Queries, server models.ObaServer) (int64, error) {
	return ensureServer(ctx, q, server, h.resolver)
}
