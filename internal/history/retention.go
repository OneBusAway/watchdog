package history

import (
	"context"
	"fmt"
	"time"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// Retention follows D16 in docs/investigation-api.md: closed episodes are
// deleted 90 days after closed_at, and open episodes of servers no longer in
// the configuration 90 days after their last observation. Rows nothing
// references any more are deleted afterwards.
const (
	retentionPeriod    = 90 * 24 * time.Hour
	retentionBatchSize = 1000
	retentionTxTimeout = time.Minute
)

// retentionWindow is what one retention run deletes against.
type retentionWindow struct {
	cutoff     time.Time
	configured []string
	batchSize  int32
}

func newRetentionWindow(now time.Time, servers []models.ObaServer, batchSize int32) retentionWindow {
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
	return retentionWindow{cutoff: now.Add(-retentionPeriod), configured: configured, batchSize: batchSize}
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

func runRetention(ctx context.Context, db txBeginner, window retentionWindow) (retentionCounts, error) {
	var counts retentionCounts
	err := deleteExpiredEpisodes(ctx, db, window, &counts)
	return counts, err
}

// deleteExpiredEpisodes deletes vehicle episodes, then unmatched stop and
// trip episodes, each in batches of at most window.batchSize.
func deleteExpiredEpisodes(ctx context.Context, db txBeginner, window retentionWindow, counts *retentionCounts) error {
	batches := []func(context.Context, *dbgen.Queries, retentionWindow, *retentionCounts) (int, error){
		deleteExpiredVehicleEpisodes,
		deleteExpiredStopEpisodes,
		deleteExpiredTripEpisodes,
	}
	for _, batch := range batches {
		if err := inBatches(ctx, db, window, counts, batch); err != nil {
			return err
		}
	}
	return nil
}

// inBatches runs batch, one transaction each, until a batch deletes fewer
// than window.batchSize episodes. Counts are merged only after a commit, so
// a rolled-back batch is not reported as deleted.
func inBatches(ctx context.Context, db txBeginner, window retentionWindow, counts *retentionCounts, batch func(context.Context, *dbgen.Queries, retentionWindow, *retentionCounts) (int, error)) error {
	for {
		var (
			deleted int
			local   retentionCounts
		)
		txCtx, cancel := context.WithTimeout(ctx, retentionTxTimeout)
		err := runInTx(txCtx, db, func(q *dbgen.Queries) error {
			var err error
			deleted, err = batch(txCtx, q, window, &local)
			return err
		})
		cancel()
		if err != nil {
			return err
		}
		if deleted > 0 {
			local.batches = 1
		}
		counts.merge(local)
		if deleted < int(window.batchSize) {
			return nil
		}
	}
}

func deleteExpiredVehicleEpisodes(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) (int, error) {
	ids, err := q.ListExpiredVehicleAnomalyEpisodes(ctx, dbgen.ListExpiredVehicleAnomalyEpisodesParams{
		Cutoff:             window.cutoff,
		ConfiguredBaseUrls: window.configured,
		BatchSize:          window.batchSize,
	})
	if err != nil || len(ids) == 0 {
		return 0, wrapRetention("list expired vehicle anomaly episodes", err)
	}
	evidenceIDs, err := q.DeleteVehicleAnomalyEpisodeEvidenceLinks(ctx, ids)
	if err != nil {
		return 0, wrapRetention("delete vehicle anomaly episode evidence links", err)
	}
	counts.add("vehicle_anomaly_episode_evidence", int64(len(evidenceIDs)))
	n, err := q.DeleteUnlinkedVehiclePositionEvidence(ctx, evidenceIDs)
	if err != nil {
		return 0, wrapRetention("delete unlinked vehicle position evidence", err)
	}
	counts.add("vehicle_position_evidence", n)
	n, err = q.DeleteVehicleAnomalyEpisodes(ctx, ids)
	if err != nil {
		return 0, wrapRetention("delete vehicle anomaly episodes", err)
	}
	counts.add("vehicle_anomaly_episode", n)
	return len(ids), nil
}

func deleteExpiredStopEpisodes(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) (int, error) {
	ids, err := q.ListExpiredUnmatchedStopEpisodes(ctx, dbgen.ListExpiredUnmatchedStopEpisodesParams{
		Cutoff:             window.cutoff,
		ConfiguredBaseUrls: window.configured,
		BatchSize:          window.batchSize,
	})
	if err != nil || len(ids) == 0 {
		return 0, wrapRetention("list expired unmatched stop episodes", err)
	}
	n, err := q.DeleteUnmatchedStopEpisodeMetadataLinks(ctx, ids)
	if err != nil {
		return 0, wrapRetention("delete unmatched stop episode metadata links", err)
	}
	counts.add("unmatched_stop_episode_metadata", n)
	n, err = q.DeleteUnmatchedStopEpisodes(ctx, ids)
	if err != nil {
		return 0, wrapRetention("delete unmatched stop episodes", err)
	}
	counts.add("unmatched_stop_episode", n)
	return len(ids), nil
}

func deleteExpiredTripEpisodes(ctx context.Context, q *dbgen.Queries, window retentionWindow, counts *retentionCounts) (int, error) {
	ids, err := q.ListExpiredUnmatchedTripEpisodes(ctx, dbgen.ListExpiredUnmatchedTripEpisodesParams{
		Cutoff:             window.cutoff,
		ConfiguredBaseUrls: window.configured,
		BatchSize:          window.batchSize,
	})
	if err != nil || len(ids) == 0 {
		return 0, wrapRetention("list expired unmatched trip episodes", err)
	}
	n, err := q.DeleteUnmatchedTripEpisodeMetadataLinks(ctx, ids)
	if err != nil {
		return 0, wrapRetention("delete unmatched trip episode metadata links", err)
	}
	counts.add("unmatched_trip_episode_metadata", n)
	n, err = q.DeleteUnmatchedTripEpisodes(ctx, ids)
	if err != nil {
		return 0, wrapRetention("delete unmatched trip episodes", err)
	}
	counts.add("unmatched_trip_episode", n)
	return len(ids), nil
}

func wrapRetention(step string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", step, err)
}
