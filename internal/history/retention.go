package history

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/jackc/pgx/v5"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// Retention follows D16 in docs/investigation-api.md: closed episodes are
// deleted after the configured retention period (default 90 days) past
// closed_at, and open episodes of configured servers after the same period
// past their last observation. Episodes of a removed server or feed are
// closed when it leaves the configuration, so the closed rule covers them.
// Rows nothing references any more are deleted afterwards.
const (
	defaultRetentionPeriod = 90 * 24 * time.Hour
	retentionBatchSize     = 1000
	retentionTxTimeout     = time.Minute
)

// retentionWindow is what one retention run deletes against.
type retentionWindow struct {
	startedAt         time.Time
	cutoff            time.Time
	configured        []string
	refreshConfigured func() []string
	batchSize         int32
	logger            *slog.Logger
	onDeleteStops     func([]int64)
	onDeleteTrips     func([]int64)
	onDeleteVehicles  func([]int64)
}

func configuredServerURLs(servers []models.ObaServer) []string {
	configured := make([]string, 0, len(servers))
	seen := make(map[string]bool, len(servers))
	for _, server := range servers {
		baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
		if baseURL == "" || seen[baseURL] {
			continue
		}
		seen[baseURL] = true
		configured = append(configured, baseURL)
	}
	return configured
}

func newRetentionWindow(now time.Time, servers []models.ObaServer, batchSize int32, period time.Duration) retentionWindow {
	if period <= 0 {
		period = defaultRetentionPeriod
	}
	return retentionWindow{
		startedAt:  now,
		cutoff:     now.Add(-period),
		configured: configuredServerURLs(servers),
		batchSize:  batchSize,
	}
}

// SetRetentionPeriod configures how long investigation history is kept.
// Values <= 0 fall back to defaultRetentionPeriod.
func (h *HistoryService) SetRetentionPeriod(period time.Duration) {
	if period <= 0 {
		h.retentionPeriod = defaultRetentionPeriod
		return
	}
	h.retentionPeriod = period
}

// retentionCounts records the rows one run deleted per table, in the order
// the tables were first touched, and how many episode batches ran.
type retentionCounts struct {
	tables  []string
	rows    map[string]int64
	batches int
}

func (c *retentionCounts) add(table string, n int64) {
	if c.rows == nil {
		c.rows = make(map[string]int64)
	}
	if _, ok := c.rows[table]; !ok {
		c.tables = append(c.tables, table)
	}
	c.rows[table] += n
}

func (c *retentionCounts) merge(other retentionCounts) {
	for _, table := range other.tables {
		c.add(table, other.rows[table])
	}
	c.batches += other.batches
}

func runRetention(ctx context.Context, db retentionDB, window retentionWindow) (retentionCounts, error) {
	var counts retentionCounts
	if err := deleteExpiredEpisodes(ctx, db, window, &counts); err != nil {
		return counts, err
	}
	err := deleteUnreferenced(ctx, db, window, &counts)
	return counts, err
}

// deleteExpiredEpisodes deletes vehicle episodes, then unmatched stop and
// trip episodes, each in batches of at most window.batchSize.
func deleteExpiredEpisodes(ctx context.Context, db txBeginner, window retentionWindow, counts *retentionCounts) error {
	if err := inBatches(ctx, db, window, counts, deleteExpiredVehicleEpisodes, window.onDeleteVehicles); err != nil {
		return err
	}
	if err := inBatches(ctx, db, window, counts, deleteExpiredStopEpisodes, window.onDeleteStops); err != nil {
		return err
	}
	return inBatches(ctx, db, window, counts, deleteExpiredTripEpisodes, window.onDeleteTrips)
}

// inBatches runs batch, one transaction each, until a batch deletes fewer
// than window.batchSize episodes. Counts are merged and onCommit is called
// only after a commit, so a rolled-back batch is not reported as deleted or
// dropped from cache.
func inBatches(ctx context.Context, db txBeginner, window retentionWindow, counts *retentionCounts, batch func(context.Context, *dbgen.Queries, retentionWindow, *retentionCounts) ([]int64, error), onCommit func([]int64)) error {
	for {
		var (
			deletedIDs []int64
			local      retentionCounts
		)
		txCtx, cancel := context.WithTimeout(ctx, retentionTxTimeout)
		err := runInTx(txCtx, db, func(q *dbgen.Queries) error {
			var err error
			deletedIDs, err = batch(txCtx, q, window, &local)
			return err
		})
		cancel()
		if err != nil {
			return err
		}
		if onCommit != nil && len(deletedIDs) > 0 {
			onCommit(deletedIDs)
		}
		if len(deletedIDs) > 0 {
			local.batches = 1
		}
		counts.merge(local)
		if len(deletedIDs) < int(window.batchSize) {
			return nil
		}
	}
}

func deleteExpiredVehicleEpisodes(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) ([]int64, error) {
	ids, err := q.ListExpiredVehicleAnomalyEpisodes(ctx, dbgen.ListExpiredVehicleAnomalyEpisodesParams{
		Cutoff:             window.cutoff,
		ConfiguredBaseUrls: window.configured,
		BatchSize:          window.batchSize,
	})
	if err != nil || len(ids) == 0 {
		return nil, wrapRetention("list expired vehicle anomaly episodes", err)
	}
	evidenceIDs, err := q.DeleteVehicleAnomalyEpisodeEvidenceLinks(ctx, ids)
	if err != nil {
		return nil, wrapRetention("delete vehicle anomaly episode evidence links", err)
	}
	counts.add("vehicle_anomaly_episode_evidence", int64(len(evidenceIDs)))
	n, err := q.DeleteUnlinkedVehiclePositionEvidence(ctx, evidenceIDs)
	if err != nil {
		return nil, wrapRetention("delete unlinked vehicle position evidence", err)
	}
	counts.add("vehicle_position_evidence", n)
	n, err = q.DeleteVehicleAnomalyEpisodes(ctx, ids)
	if err != nil {
		return nil, wrapRetention("delete vehicle anomaly episodes", err)
	}
	counts.add("vehicle_anomaly_episode", n)
	return ids, nil
}

func deleteExpiredStopEpisodes(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) ([]int64, error) {
	ids, err := q.ListExpiredUnmatchedStopEpisodes(ctx, dbgen.ListExpiredUnmatchedStopEpisodesParams{
		Cutoff:             window.cutoff,
		ConfiguredBaseUrls: window.configured,
		BatchSize:          window.batchSize,
	})
	if err != nil || len(ids) == 0 {
		return nil, wrapRetention("list expired unmatched stop episodes", err)
	}
	n, err := q.DeleteUnmatchedStopEpisodeMetadataLinks(ctx, ids)
	if err != nil {
		return nil, wrapRetention("delete unmatched stop episode metadata links", err)
	}
	counts.add("unmatched_stop_episode_metadata", n)
	n, err = q.DeleteUnmatchedStopEpisodes(ctx, ids)
	if err != nil {
		return nil, wrapRetention("delete unmatched stop episodes", err)
	}
	counts.add("unmatched_stop_episode", n)
	return ids, nil
}

func deleteExpiredTripEpisodes(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) ([]int64, error) {
	ids, err := q.ListExpiredUnmatchedTripEpisodes(ctx, dbgen.ListExpiredUnmatchedTripEpisodesParams{
		Cutoff:             window.cutoff,
		ConfiguredBaseUrls: window.configured,
		BatchSize:          window.batchSize,
	})
	if err != nil || len(ids) == 0 {
		return nil, wrapRetention("list expired unmatched trip episodes", err)
	}
	n, err := q.DeleteUnmatchedTripEpisodeMetadataLinks(ctx, ids)
	if err != nil {
		return nil, wrapRetention("delete unmatched trip episode metadata links", err)
	}
	counts.add("unmatched_trip_episode_metadata", n)
	n, err = q.DeleteUnmatchedTripEpisodes(ctx, ids)
	if err != nil {
		return nil, wrapRetention("delete unmatched trip episodes", err)
	}
	counts.add("unmatched_trip_episode", n)
	return ids, nil
}

// retentionDB is the pool retention runs against. BeginTx lets a step pick
// its isolation level.
type retentionDB interface {
	txBeginner
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// repeatableRead begins its transactions at REPEATABLE READ, so every
// statement in one reads the same snapshot.
type repeatableRead struct{ db retentionDB }

func (r repeatableRead) Begin(ctx context.Context) (pgx.Tx, error) {
	return r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
}

type unreferencedStep struct {
	run func(context.Context, *dbgen.Queries, retentionWindow, *retentionCounts) error
	// snapshot runs the step at REPEATABLE READ. The static step needs it:
	// it reads its keep list, then deletes against it, and a version
	// published in between must not be a candidate.
	snapshot bool
}

func deleteUnreferenced(ctx context.Context, db retentionDB, window retentionWindow, counts *retentionCounts) error {
	steps := []unreferencedStep{
		{run: deleteUnreferencedResponses},
		{run: deleteUnlinkedMetadata},
		{run: deleteUnreferencedStatic, snapshot: true},
		{run: deleteUnreferencedIdentities},
		{run: deleteUnreferencedS2Cells},
	}
	for _, step := range steps {
		if step.snapshot && window.refreshConfigured != nil {
			configured := window.refreshConfigured()
			if len(configured) == 0 {
				// Also skips the remaining identity and S2-cell steps, which
				// is safe since static and identity cleanup cannot run without
				// a configured server list.
				if window.logger != nil {
					window.logger.Warn("Investigation history static retention skipped: no configured servers")
				}
				return nil
			}
			window.configured = configured
		}
		var local retentionCounts
		var begin txBeginner = db
		if step.snapshot {
			begin = repeatableRead{db}
		}
		txCtx, cancel := context.WithTimeout(ctx, retentionTxTimeout)
		err := runInTx(txCtx, begin, func(q *dbgen.Queries) error {
			return step.run(txCtx, q, window, &local)
		})
		cancel()
		if err != nil {
			return err
		}
		counts.merge(local)
	}
	return nil
}

type deletion struct {
	table string
	run   func() (int64, error)
}

func runDeletions(counts *retentionCounts, deletions ...deletion) error {
	for _, d := range deletions {
		n, err := d.run()
		if err != nil {
			return wrapRetention("delete unreferenced "+d.table, err)
		}
		counts.add(d.table, n)
	}
	return nil
}

func deleteUnreferencedResponses(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) error {
	return runDeletions(counts,
		deletion{"onebusaway_metrics_response_agency", func() (int64, error) {
			return q.DeleteUnreferencedOBAMetricsResponseAgencies(ctx, window.cutoff)
		}},
		deletion{"onebusaway_metrics_response", func() (int64, error) {
			return q.DeleteUnreferencedOBAMetricsResponses(ctx, window.cutoff)
		}},
		deletion{"vehicle_position_response", func() (int64, error) {
			return q.DeleteUnreferencedVehiclePositionResponses(ctx, window.cutoff)
		}},
	)
}

func deleteUnlinkedMetadata(ctx context.Context, q *dbgen.Queries, _ retentionWindow, counts *retentionCounts) error {
	return runDeletions(counts,
		deletion{"stop_cluster_assignment", func() (int64, error) { return q.DeleteUnlinkedStopClusterAssignments(ctx) }},
		deletion{"stop_metadata_version", func() (int64, error) { return q.DeleteUnlinkedStopMetadataVersions(ctx) }},
		deletion{"trip_metadata_version", func() (int64, error) { return q.DeleteUnlinkedTripMetadataVersions(ctx) }},
	)
}

// deleteUnreferencedStatic keeps the current static versions of configured
// servers and their bounding boxes, which recording references from cache, the
// versions they replaced, which ReplacedStaticHash reads after a restart, and
// any static version published after the retention run started (#505).
func deleteUnreferencedStatic(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) error {
	serverScoped, err := q.ListNewestServerScopedGTFSStaticVersions(ctx, window.configured)
	if err != nil {
		return wrapRetention("list current server-scoped static versions", err)
	}
	agencyScoped, err := q.ListNewestAgencyScopedGTFSStaticVersions(ctx, window.configured)
	if err != nil {
		return wrapRetention("list current agency-scoped static versions", err)
	}
	recent, err := q.ListGTFSStaticVersionsPublishedSince(ctx, window.startedAt)
	if err != nil {
		return wrapRetention("list recent static versions", err)
	}
	retained := append(append(append(make([]int64, 0, len(serverScoped)+len(agencyScoped)+len(recent)), serverScoped...), agencyScoped...), recent...)

	if err := runDeletions(counts, deletion{"bounding_box_version", func() (int64, error) {
		return q.DeleteUnreferencedBoundingBoxVersions(ctx, retained)
	}}); err != nil {
		return err
	}
	versions, err := q.ListUnreferencedGTFSStaticVersions(ctx, retained)
	if err != nil {
		return wrapRetention("list unreferenced static versions", err)
	}
	if versions == nil {
		versions = []int64{}
	}
	return runDeletions(counts,
		deletion{"gtfs_static_version_source", func() (int64, error) { return q.DeleteGTFSStaticVersionSources(ctx, versions) }},
		deletion{"gtfs_static_version_agency", func() (int64, error) { return q.DeleteGTFSStaticVersionAgencies(ctx, versions) }},
		deletion{"gtfs_static_version", func() (int64, error) { return q.DeleteGTFSStaticVersions(ctx, versions) }},
	)
}

func deleteUnreferencedIdentities(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) error {
	urls := window.configured
	return runDeletions(counts,
		deletion{"reported_stop", func() (int64, error) { return q.DeleteUnreferencedReportedStops(ctx, urls) }},
		deletion{"reported_trip", func() (int64, error) { return q.DeleteUnreferencedReportedTrips(ctx, urls) }},
		deletion{"vehicle_entity", func() (int64, error) { return q.DeleteUnreferencedVehicleEntities(ctx, urls) }},
		deletion{"vehicle_position_endpoint", func() (int64, error) { return q.DeleteUnreferencedVehiclePositionEndpoints(ctx, urls) }},
		deletion{"static_gtfs_source", func() (int64, error) { return q.DeleteUnreferencedStaticGTFSSources(ctx, urls) }},
		deletion{"agency", func() (int64, error) { return q.DeleteUnreferencedAgencies(ctx, urls) }},
	)
}

func deleteUnreferencedS2Cells(ctx context.Context, q *dbgen.Queries, _ retentionWindow, counts *retentionCounts) error {
	return runDeletions(counts, deletion{"s2_cell", func() (int64, error) { return q.DeleteUnreferencedS2Cells(ctx) }})
}
func wrapRetention(step string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", step, err)
}

// retentionInterval is how often RetentionRoutine runs after its first run.
const retentionInterval = 24 * time.Hour

// RetentionRoutine runs retention once straight away and then every 24 hours
// until ctx is done. getServers is read on every run, because the configured
// servers change while Watchdog runs. It returns at once when investigation
// storage is disabled.
func (h *HistoryService) RetentionRoutine(ctx context.Context, getServers func() []models.ObaServer) {
	if h == nil || h.pool == nil {
		return
	}
	h.retentionRoutine(ctx, getServers, retentionInterval)
}

func (h *HistoryService) retentionRoutine(ctx context.Context, getServers func() []models.ObaServer, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		h.retainWith(ctx, getServers(), func() []string {
			return configuredServerURLs(getServers())
		})
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// retain runs retention once and logs what it deleted. A failure is logged
// and reported to Sentry; the next run retries from where this one stopped.
func (h *HistoryService) retain(ctx context.Context, servers []models.ObaServer) {
	h.retainWith(ctx, servers, nil)
}

func (h *HistoryService) retainWith(ctx context.Context, servers []models.ObaServer, refreshConfigured func() []string) {
	if ctx.Err() != nil {
		return
	}
	window := newRetentionWindow(time.Now().UTC(), servers, retentionBatchSize, h.retentionPeriod)
	window.refreshConfigured = refreshConfigured
	window.logger = h.logger
	if h.unmatched != nil {
		window.onDeleteStops = h.unmatched.dropStopEpisodes
		window.onDeleteTrips = h.unmatched.dropTripEpisodes
	}
	if h.vehicles != nil {
		window.onDeleteVehicles = h.vehicles.dropEpisodes
	}
	if len(window.configured) == 0 {
		// No servers means the configuration has not loaded, not that every
		// server was removed: a run now would treat recording's current
		// static versions and identities as deletable.
		h.logger.Warn("Investigation history retention skipped: no configured servers")
		return
	}
	counts, err := runRetention(ctx, h.pool, window)
	attrs := counts.logAttrs()
	if err != nil && ctx.Err() != nil {
		// Shutdown interrupted the run; that is not a failure to report.
		h.logger.Info("Investigation history retention stopped", attrs...)
		return
	}
	if err != nil {
		h.logger.Error("Investigation history retention failed", append(attrs, "error", err)...)
		report.ReportErrorWithSentryOptions(fmt.Errorf("investigation history retention: %w", err), report.SentryReportOptions{
			Level: sentry.LevelError,
		})
		return
	}
	h.logger.Info("Investigation history retention finished", attrs...)
}

// logAttrs returns the episode batch count and the rows deleted per table,
// as slog key-value pairs.
func (c *retentionCounts) logAttrs() []any {
	attrs := make([]any, 0, 2+2*len(c.tables))
	attrs = append(attrs, "episode_batches", c.batches)
	for _, table := range c.tables {
		attrs = append(attrs, table, c.rows[table])
	}
	return attrs
}
