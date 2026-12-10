package history

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

type fakeMetadataDB struct {
	txs        []*fakeMetadataTx
	nextID     int64
	failCommit int // 1-based tx index whose Commit returns an error; 0 disables
	onCommit   func(txIndex int, tx *fakeMetadataTx) error
}

type fakeMetadataTx struct {
	pgx.Tx
	db          *fakeMetadataDB
	index       int
	deadline    time.Time
	hasDeadline bool
	counts      map[string]int
	committed   bool
	rolledBack  bool
}

func (db *fakeMetadataDB) Begin(ctx context.Context) (pgx.Tx, error) {
	deadline, hasDeadline := ctx.Deadline()
	tx := &fakeMetadataTx{
		db:          db,
		index:       len(db.txs) + 1,
		deadline:    deadline,
		hasDeadline: hasDeadline,
		counts:      make(map[string]int),
	}
	db.txs = append(db.txs, tx)
	return tx, nil
}

func (tx *fakeMetadataTx) Commit(context.Context) error {
	if tx.db.onCommit != nil {
		if err := tx.db.onCommit(tx.index, tx); err != nil {
			return err
		}
	}
	if tx.db.failCommit == tx.index {
		return fmt.Errorf("commit failed on tx %d", tx.index)
	}
	tx.committed = true
	return nil
}

func (tx *fakeMetadataTx) Rollback(context.Context) error {
	if !tx.committed {
		tx.rolledBack = true
	}
	return nil
}

func (tx *fakeMetadataTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.counts[sqlQueryName(sql)]++
	return pgconn.NewCommandTag("EXEC 1"), nil
}

func (tx *fakeMetadataTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	name := sqlQueryName(sql)
	tx.counts[name]++
	switch name {
	case "GetNewestLinkedStopMetadata", "GetNewestStopMetadataForStop", "GetNewestLinkedTripMetadata":
		return fakeRow{err: pgx.ErrNoRows}
	case "InsertStopMetadataVersion":
		tx.db.nextID++
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*int64) = tx.db.nextID
			*dest[1].(*bool) = true
			return nil
		}}
	case "InsertTripMetadataVersion":
		tx.db.nextID++
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*int64) = tx.db.nextID
			return nil
		}}
	default:
		return fakeRow{err: fmt.Errorf("unexpected QueryRow %s", name)}
	}
}

type fakeRow struct {
	err  error
	scan func(dest ...any) error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return r.scan(dest...)
}

func sqlQueryName(sql string) string {
	rest, ok := strings.CutPrefix(sql, "-- name: ")
	if !ok {
		return sql
	}
	name, _, _ := strings.Cut(rest, " ")
	return name
}

func populateOpenStopsAndTrips(h *HistoryService, server models.ObaServer, stopsByAgency, tripsByAgency map[string]int) {
	baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
	entry := h.unmatched.forServer(baseURL, server)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.loaded = true
	var seq int64
	for agencyID, count := range stopsByAgency {
		for i := 1; i <= count; i++ {
			seq++
			id := fmt.Sprintf("stop-%s-%02d", agencyID, i)
			entry.open[stopKey(agencyID, id)] = &openEpisode{
				kind:       unmatchedStop,
				episodeID:  seq,
				reportedID: seq,
				agencyID:   seq,
			}
		}
	}
	for agencyID, count := range tripsByAgency {
		for i := 1; i <= count; i++ {
			seq++
			id := fmt.Sprintf("trip-%s-%02d", agencyID, i)
			entry.open[tripKey(agencyID, id)] = &openEpisode{
				kind:       unmatchedTrip,
				episodeID:  seq,
				reportedID: seq,
				agencyID:   seq,
			}
		}
	}
}

func installStaticStops(h *HistoryService, store *gtfs.StaticStore, server models.ObaServer, versionID int64, publishedAt time.Time, counts map[string]int) {
	snapshots := make(map[string]*models.StaticData, len(counts))
	for agencyID, n := range counts {
		stops := make([]remoteGtfs.Stop, 0, n)
		for i := 1; i <= n; i++ {
			id := fmt.Sprintf("stop-%s-%02d", agencyID, i)
			stops = append(stops, testStop(id, "Name "+id, nil))
		}
		key := models.ServerKey(server.ObaBaseURL, agencyID)
		store.Set(key, &models.StaticData{Stops: stops})
		snapshot, _ := store.Get(key)
		snapshots[key] = snapshot
	}
	h.SetStaticStore(store)
	h.static.set(server.ServerKey(), publishedAt, staticVersion{
		id:        versionID,
		snapshots: snapshots,
	}, nil)
}

func TestLinkOpenedEpisodeMetadata_EnsuresClusterSchemeOncePerTx(t *testing.T) {
	db := &fakeMetadataDB{}
	tx, err := db.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	q := dbgen.New(tx)
	schemeEnsured := false
	for i := int64(1); i <= 3; i++ {
		ep := &openEpisode{kind: unmatchedStop, episodeID: i, reportedID: i, agencyID: 1}
		stop := testStop(fmt.Sprintf("s%d", i), "Stop", nil)
		if err := linkOpenedEpisodeMetadata(context.Background(), q, 10, ep, stop, true, &schemeEnsured); err != nil {
			t.Fatalf("linkOpenedEpisodeMetadata %d: %v", i, err)
		}
	}

	ftx := db.txs[0]
	if got := ftx.counts["EnsureClusterScheme"]; got != 1 {
		t.Errorf("EnsureClusterScheme calls = %d, want 1", got)
	}
	if got := ftx.counts["InsertStopMetadataVersion"]; got != 3 {
		t.Errorf("InsertStopMetadataVersion calls = %d, want 3", got)
	}
	if got := ftx.counts["InsertStopClusterAssignment"]; got != 3 {
		t.Errorf("InsertStopClusterAssignment calls = %d, want 3", got)
	}
	if got := ftx.counts["LinkUnmatchedStopEpisodeMetadata"]; got != 3 {
		t.Errorf("LinkUnmatchedStopEpisodeMetadata calls = %d, want 3", got)
	}
}

func TestRecordMetadataWithDB_BatchesStopsAndTripsAndEnsuresSchemeOncePerTx(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := testServer
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 48, "b": 4}, map[string]int{"a": 4, "b": 4})
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 48, "b": 4})

	pausedPrepare := false
	h.lookupTrip = func(serverKey, tripID string) gtfs.TripLookup {
		if !pausedPrepare {
			pausedPrepare = true
			time.Sleep(30 * time.Millisecond)
		}
		return gtfs.TripLookup{
			ScheduleAvailable: true,
			Found:             true,
			Trip:              gtfs.TripInfo{RouteID: "r1", ServiceID: "svc", BlockID: "blk"},
		}
	}

	db := &fakeMetadataDB{
		onCommit: func(txIndex int, _ *fakeMetadataTx) error {
			if txIndex == 1 {
				time.Sleep(30 * time.Millisecond)
			}
			return nil
		},
	}

	tBeforePrepare := time.Now()
	h.recordMetadataWithDB(context.Background(), db, server, 42)

	if len(db.txs) != 2 {
		t.Fatalf("tx count = %d, want 2 batches for 60 episodes", len(db.txs))
	}
	for i, tx := range db.txs {
		if !tx.committed || tx.rolledBack {
			t.Fatalf("tx[%d] committed=%v rolledBack=%v, want committed only", i, tx.committed, tx.rolledBack)
		}
		if !tx.hasDeadline {
			t.Fatalf("tx[%d] missing writeTimeout deadline", i)
		}
		if tx.counts["EnsureClusterScheme"] != 1 {
			t.Errorf("tx[%d] EnsureClusterScheme calls = %d, want 1", i, tx.counts["EnsureClusterScheme"])
		}
	}
	if diff := db.txs[0].deadline.Sub(tBeforePrepare.Add(writeTimeout)); diff < 15*time.Millisecond {
		t.Errorf("tx[0] deadline offset after tBeforePrepare+writeTimeout = %v, want >= 15ms (static indexing must run outside writeTimeout)", diff)
	}
	if diff := db.txs[1].deadline.Sub(db.txs[0].deadline); diff < 15*time.Millisecond {
		t.Errorf("tx[1] deadline - tx[0] deadline = %v, want >= 15ms (each batch must get a fresh writeTimeout)", diff)
	}

	// Sorted order puts agency "a" (48 stops + 4 trips = 52) first, then "b" (4 stops + 4 trips = 8).
	// Batch 1 [0:50]: 48 stops + 2 trips; Batch 2 [50:60]: 4 stops + 6 trips.
	tx0 := db.txs[0].counts
	if tx0["InsertStopMetadataVersion"] != 48 || tx0["InsertTripMetadataVersion"] != 2 {
		t.Errorf("batch 1 inserts = (stops:%d, trips:%d), want (48, 2)", tx0["InsertStopMetadataVersion"], tx0["InsertTripMetadataVersion"])
	}
	if tx0["LinkUnmatchedStopEpisodeMetadata"] != 48 || tx0["LinkUnmatchedTripEpisodeMetadata"] != 2 {
		t.Errorf("batch 1 links = (stops:%d, trips:%d), want (48, 2)", tx0["LinkUnmatchedStopEpisodeMetadata"], tx0["LinkUnmatchedTripEpisodeMetadata"])
	}
	tx1 := db.txs[1].counts
	if tx1["InsertStopMetadataVersion"] != 4 || tx1["InsertTripMetadataVersion"] != 6 {
		t.Errorf("batch 2 inserts = (stops:%d, trips:%d), want (4, 6)", tx1["InsertStopMetadataVersion"], tx1["InsertTripMetadataVersion"])
	}
	if tx1["LinkUnmatchedStopEpisodeMetadata"] != 4 || tx1["LinkUnmatchedTripEpisodeMetadata"] != 6 {
		t.Errorf("batch 2 links = (stops:%d, trips:%d), want (4, 6)", tx1["LinkUnmatchedStopEpisodeMetadata"], tx1["LinkUnmatchedTripEpisodeMetadata"])
	}
}

func TestRecordMetadataWithDB_SkipsTxWhenNoPreparedEpisodes(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := testServer
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 2}, map[string]int{"a": 2})
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 2})
	// Overwrite the snapshot in store so stops.matches(version, "a") is false.
	store.Set(models.ServerKey(server.ObaBaseURL, "a"), &models.StaticData{})
	h.lookupTrip = func(string, string) gtfs.TripLookup {
		return gtfs.TripLookup{ScheduleAvailable: false}
	}

	db := &fakeMetadataDB{}
	h.recordMetadataWithDB(context.Background(), db, server, 42)
	if len(db.txs) != 0 {
		t.Fatalf("tx count = %d, want 0 when snapshots mismatch and schedule is unavailable", len(db.txs))
	}
}

func TestRecordMetadataWithDB_StopsOnFailedBatchPreservingPriorBatches(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := testServer
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 110}, nil)
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 110})

	db := &fakeMetadataDB{failCommit: 2}
	h.recordMetadataWithDB(context.Background(), db, server, 42)

	if len(db.txs) != 2 {
		t.Fatalf("tx count = %d, want 2 (must stop before batch 3 when batch 2 fails)", len(db.txs))
	}
	if !db.txs[0].committed || db.txs[0].rolledBack {
		t.Errorf("tx[0] committed=%v rolledBack=%v, want committed only", db.txs[0].committed, db.txs[0].rolledBack)
	}
	if db.txs[1].committed || !db.txs[1].rolledBack {
		t.Errorf("tx[1] committed=%v rolledBack=%v, want rolled back", db.txs[1].committed, db.txs[1].rolledBack)
	}
}

func TestRecordMetadataWithDB_StopsWhenVersionSupersededBetweenBatches(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := testServer
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 60}, nil)
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 60})

	db := &fakeMetadataDB{
		onCommit: func(txIndex int, _ *fakeMetadataTx) error {
			if txIndex == 1 {
				installStaticStops(h, store, server, 43, publishedAt.Add(time.Second), map[string]int{"a": 60})
			}
			return nil
		},
	}
	h.recordMetadataWithDB(context.Background(), db, server, 42)

	if len(db.txs) != 1 {
		t.Fatalf("tx count = %d, want 1 (batch 2 must stop when version is superseded)", len(db.txs))
	}
	if !db.txs[0].committed {
		t.Error("tx[0] committed = false, want true")
	}
}

func TestRecordMetadataWithDB_CancelledContextSkipsDB(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := testServer
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 5}, nil)
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 5})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	db := &fakeMetadataDB{}
	h.recordMetadataWithDB(ctx, db, server, 42)
	if len(db.txs) != 0 {
		t.Fatalf("tx count = %d, want 0 for cancelled context", len(db.txs))
	}
}

func TestRecordMetadataWithDB_AgencyScopedFiltersOtherAgencies(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := models.ObaServer{
		ServerName: "Agency A",
		ObaBaseURL: "https://api.test-transit.example/",
		AgencyID:   "a",
	}
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 2, "b": 3}, nil)
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 2, "b": 3})

	db := &fakeMetadataDB{}
	h.recordMetadataWithDB(context.Background(), db, server, 42)
	if len(db.txs) != 1 {
		t.Fatalf("tx count = %d, want 1", len(db.txs))
	}
	if got := db.txs[0].counts["InsertStopMetadataVersion"]; got != 2 {
		t.Errorf("InsertStopMetadataVersion calls = %d, want 2 covered stops for agency a", got)
	}
}

func TestRecordMetadataWithTimeout_StopsWhenOverallDeadlineExpires(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := testServer
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 110}, nil)
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 110})

	db := &fakeMetadataDB{
		onCommit: func(txIndex int, _ *fakeMetadataTx) error {
			if txIndex == 1 {
				time.Sleep(30 * time.Millisecond)
			}
			return nil
		},
	}
	h.recordMetadataWithTimeout(context.Background(), db, server, 42, 20*time.Millisecond)

	if len(db.txs) != 1 {
		t.Fatalf("tx count = %d, want 1 (must stop when overall batch deadline expires)", len(db.txs))
	}
}

func TestRecordMetadataWithDB_StopsOnCancellationBetweenBatches(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	store := gtfs.NewStaticStore()
	server := testServer
	publishedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	populateOpenStopsAndTrips(h, server, map[string]int{"a": 60}, nil)
	installStaticStops(h, store, server, 42, publishedAt, map[string]int{"a": 60})

	ctx, cancel := context.WithCancel(context.Background())
	db := &fakeMetadataDB{
		onCommit: func(txIndex int, _ *fakeMetadataTx) error {
			if txIndex == 1 {
				cancel()
			}
			return nil
		},
	}
	h.recordMetadataWithDB(ctx, db, server, 42)

	if len(db.txs) != 1 {
		t.Fatalf("tx count = %d, want 1 (must stop between batches when ctx is cancelled)", len(db.txs))
	}
}
