package history

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
)

// tripsResponse builds a response whose agencyIDs are complete and whose
// unmatched trip lists and counts are unmatched.
func tripsResponse(complete []string, unmatched map[string][]string) *metrics.OBAMetrics {
	response := stopsResponse(complete, map[string][]string{})
	response.Data.Entry.RealtimeTripIDsUnmatched = unmatched
	counts := make(map[string]int, len(unmatched))
	for agencyID, ids := range unmatched {
		counts[agencyID] = len(ids)
	}
	response.Data.Entry.RealtimeTripCountsUnmatched = counts
	return response
}

type storedTripEpisode struct {
	agencyID       string
	tripID         string
	lastReportedAt time.Time
	closeReason    *string
	openedAt       time.Time
	closedAt       *time.Time
}

func storedTripEpisodes(t *testing.T, pool *pgxpool.Pool) []storedTripEpisode {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT a.external_agency_id, tr.oba_trip_id, e.last_reported_at, e.close_reason, opening.observed_at, closing.observed_at
		FROM unmatched_trip_episode e
		JOIN agency a ON a.agency_id = e.agency_id
		JOIN reported_trip tr ON tr.reported_trip_id = e.reported_trip_id
		JOIN onebusaway_metrics_response_agency oa ON oa.response_agency_id = e.first_response_agency_id
		JOIN onebusaway_metrics_response opening ON opening.response_id = oa.response_id
		LEFT JOIN onebusaway_metrics_response_agency ca ON ca.response_agency_id = e.closing_response_agency_id
		LEFT JOIN onebusaway_metrics_response closing ON closing.response_id = ca.response_id
		ORDER BY e.unmatched_trip_episode_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var episodes []storedTripEpisode
	for rows.Next() {
		var e storedTripEpisode
		if err := rows.Scan(&e.agencyID, &e.tripID, &e.lastReportedAt, &e.closeReason, &e.openedAt, &e.closedAt); err != nil {
			t.Fatal(err)
		}
		episodes = append(episodes, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return episodes
}

func onlyTripEpisode(t *testing.T, pool *pgxpool.Pool) storedTripEpisode {
	t.Helper()
	episodes := storedTripEpisodes(t, pool)
	if len(episodes) != 1 {
		t.Fatalf("got %d trip episodes, want 1: %+v", len(episodes), episodes)
	}
	return episodes[0]
}

func memoryTripEpisode(t *testing.T, h *HistoryService, agencyID, tripID string) *openEpisode {
	t.Helper()
	entry := h.unmatched.forServer(stopServer.ObaBaseURL, stopServer)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.open[tripKey(agencyID, tripID)]
}

// withTrips makes h look trips up in a fake compiled schedule holding trips,
// keyed by the agency server key.
func withTrips(h *HistoryService, trips map[string]map[string]gtfs.TripInfo) {
	h.lookupTrip = func(serverKey, tripID string) gtfs.TripLookup {
		agencyTrips, ok := trips[serverKey]
		if !ok {
			return gtfs.TripLookup{}
		}
		trip, found := agencyTrips[tripID]
		return gtfs.TripLookup{ScheduleAvailable: true, Found: found, Trip: trip}
	}
}

func agencyATrips(trips map[string]gtfs.TripInfo) map[string]map[string]gtfs.TripInfo {
	return map[string]map[string]gtfs.TripInfo{models.ServerKey(stopServer.ObaBaseURL, "a"): trips}
}

type storedTripMetadata struct {
	found     bool
	routeID   *string
	serviceID *string
	blockID   *string
}

func tripMetadataRows(t *testing.T, pool *pgxpool.Pool) []storedTripMetadata {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT v.static_trip_found, v.route_id, v.service_id, v.block_id
		FROM unmatched_trip_episode_metadata m
		JOIN trip_metadata_version v ON v.trip_metadata_version_id = m.trip_metadata_version_id
		ORDER BY m.unmatched_trip_episode_id, v.trip_metadata_version_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedTripMetadata
	for rows.Next() {
		var m storedTripMetadata
		if err := rows.Scan(&m.found, &m.routeID, &m.serviceID, &m.blockID); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func strValue(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func TestPlanUnmatchedEpisodes_StopsAndTrips(t *testing.T) {
	open := map[unmatchedKey]*openEpisode{
		stopKey("a", "1"): {kind: unmatchedStop},
		tripKey("a", "1"): {kind: unmatchedTrip},
		tripKey("a", "2"): {kind: unmatchedTrip},
	}
	response := tripsResponse([]string{"a"}, map[string][]string{"a": {"2", "3", "3", ""}})
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"1"}}

	plan := planUnmatchedEpisodes(open, stopAgencies("a"), response)

	// A stop and a trip with the same ID are different identities.
	if want := []unmatchedKey{tripKey("a", "3")}; !equalKeys(plan.opens, want) {
		t.Errorf("opens = %v, want %v", plan.opens, want)
	}
	if want := []unmatchedKey{tripKey("a", "1")}; !equalKeys(plan.closes, want) {
		t.Errorf("closes = %v, want %v", plan.closes, want)
	}
	if want := []unmatchedKey{stopKey("a", "1"), tripKey("a", "2")}; !equalKeys(plan.still, want) {
		t.Errorf("still = %v, want %v", plan.still, want)
	}
}

func TestRecordOBAMetrics_OpensTripEpisode(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	response := tripsResponse([]string{"a"}, map[string][]string{"a": {"a_trip-1"}})
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"1"}}
	response.Data.Entry.StopIDsUnmatchedCount = map[string]int{"a": 1}

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, stopT0)

	// The ID is stored exactly as OBA reported it, prefix included.
	episode := onlyTripEpisode(t, pool)
	if episode.tripID != "a_trip-1" || !episode.openedAt.Equal(stopT0) || !episode.lastReportedAt.Equal(stopT0) || episode.closeReason != nil {
		t.Errorf("trip episode = %+v, want a_trip-1 open at %v", episode, stopT0)
	}
	// The stop and the trip share one response.
	if n := len(storedEpisodes(t, pool)); n != 1 {
		t.Errorf("got %d stop episodes, want 1", n)
	}
	if n := count(t, pool, "onebusaway_metrics_response"); n != 1 {
		t.Errorf("got %d responses, want 1 shared by the stop and the trip", n)
	}
	var unmatchedTrips *int32
	if err := pool.QueryRow(ctx, `SELECT unmatched_trip_count FROM onebusaway_metrics_response_agency`).Scan(&unmatchedTrips); err != nil {
		t.Fatal(err)
	}
	if unmatchedTrips == nil || *unmatchedTrips != 1 {
		t.Errorf("unmatched_trip_count = %v, want 1", unmatchedTrips)
	}
}

func TestRecordOBAMetrics_TripStillReportedThenCloses(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	reported := tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	counter.reset()

	lastSeen := stopT0.Add(30 * time.Second)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, lastSeen)
	if n := counter.count(""); n != 0 {
		t.Fatalf("still-reported poll ran %d statements, want 0", n)
	}
	if got := memoryTripEpisode(t, h, "a", "t1").lastReportedAt; !got.Equal(lastSeen) {
		t.Errorf("last reported in memory = %v, want %v", got, lastSeen)
	}

	closedAt := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{}), closedAt)

	episode := onlyTripEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != closeReasonNotReported {
		t.Fatalf("close_reason = %v, want not_reported", episode.closeReason)
	}
	if episode.closedAt == nil || !episode.closedAt.Equal(closedAt) || !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("closed at %v with last_reported_at %v, want %v and %v", episode.closedAt, episode.lastReportedAt, closedAt, lastSeen)
	}
	if memoryTripEpisode(t, h, "a", "t1") != nil {
		t.Error("closed trip episode is still in memory")
	}
}

// OBA copies a feed's unmatched trips to every agency the feed covers.
// Watchdog records them as reported, one episode per agency.
func TestRecordOBAMetrics_TripReportedForSeveralAgencies(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	response := tripsResponse([]string{"a", "b"}, map[string][]string{"a": {"t1"}, "b": {"t1"}})

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a", "b"), response, stopT0)

	episodes := storedTripEpisodes(t, pool)
	if len(episodes) != 2 || episodes[0].tripID != "t1" || episodes[1].tripID != "t1" || episodes[0].agencyID == episodes[1].agencyID {
		t.Fatalf("trip episodes = %+v, want t1 once for each of a and b", episodes)
	}
}

// An agency missing from agencyIDs has no complete response, so its reported
// trips open nothing.
func TestRecordOBAMetrics_IncompleteAgencyOpensNoTrips(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	response := tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}, "b": {"t2"}})

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a", "b"), response, stopT0)

	episode := onlyTripEpisode(t, pool)
	if episode.agencyID != "a" || episode.tripID != "t1" {
		t.Fatalf("trip episode = %+v, want only a's t1", episode)
	}
}

func TestRecordOBAMetrics_LoadsOpenTripEpisodesAfterRestart(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	reported := tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)

	restarted := NewHistoryService(pool, discardLogger(), "test-build", nil)
	restarted.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0.Add(time.Minute))

	if n := count(t, pool, "unmatched_trip_episode"); n != 1 {
		t.Fatalf("got %d trip episodes after restart, want 1", n)
	}
	if memoryTripEpisode(t, restarted, "a", "t1") == nil {
		t.Fatal("restarted service did not load the open trip episode")
	}
}

func TestLastReported_TripSavedEveryTenMinutes(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	reported := tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	counter.reset()

	saveAt := stopT0.Add(10 * time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, saveAt)

	if n := counter.count("SaveUnmatchedTripLastReported"); n != 1 {
		t.Fatalf("trip save ran %d times, want 1", n)
	}
	if n := counter.count("SaveUnmatchedStopLastReported"); n != 0 {
		t.Errorf("stop save ran %d times with no open stop episode, want 0", n)
	}
	if got := onlyTripEpisode(t, pool).lastReportedAt; !got.Equal(saveAt) {
		t.Errorf("stored last_reported_at = %v, want %v", got, saveAt)
	}
}

func TestRecordOBAMetrics_UnlistedAgencyClosesTripEpisodes(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}}), stopT0)

	// OBA stops listing agency a, and server-scoped collection no longer
	// records it.
	h.RecordOBAMetrics(ctx, stopServer, nil, tripsResponse([]string{}, map[string][]string{}), stopT0.Add(time.Minute))

	episode := onlyTripEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != closeReasonAgencyUnlisted {
		t.Fatalf("close_reason = %v, want agency_unlisted", episode.closeReason)
	}
	if episode.closedAt == nil || !episode.closedAt.Equal(stopT0) {
		t.Errorf("closed at %v, want the last complete observation %v", episode.closedAt, stopT0)
	}
}

func TestCloseServer_ClosesTripEpisodesAsAgencyRemoved(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}}), stopT0)

	if !h.CloseServer(ctx, stopServer.ObaBaseURL) {
		t.Fatal("CloseServer reported a failure")
	}

	episode := onlyTripEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != closeReasonAgencyRemoved {
		t.Errorf("close_reason = %v, want agency_removed", episode.closeReason)
	}
}

// A server removed while Watchdog was down is found through its open trip
// episodes alone.
func TestReconcileRemovedServers_ClosesTripOnlyServer(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}}), stopT0)

	restarted := NewHistoryService(pool, discardLogger(), "test-build", nil)
	other := models.ObaServer{ServerName: "Other", ObaBaseURL: "https://api.other.example"}
	if !restarted.ReconcileRemovedServers(ctx, []models.ObaServer{other}) {
		t.Fatal("ReconcileRemovedServers reported a failure")
	}

	episode := onlyTripEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != closeReasonAgencyRemoved {
		t.Errorf("close_reason = %v, want agency_removed", episode.closeReason)
	}
	if urls := restarted.TrackedServerURLs(); len(urls) != 0 {
		t.Errorf("removed server still tracked: %v", urls)
	}
}

func TestTripMetadata_FromLookupTrip(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour))
	withTrips(h, agencyATrips(map[string]gtfs.TripInfo{
		"t1": {RouteID: "r1", ServiceID: "weekday", BlockID: "b1"},
		"t2": {RouteID: "r2", ServiceID: "weekday"},
	}))

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{"a": {"t1", "t2", "a_t1"}}), stopT0)

	rows := tripMetadataRows(t, pool)
	if len(rows) != 3 {
		t.Fatalf("got %d trip metadata rows, want 3: %+v", len(rows), rows)
	}
	byTrip := map[string]storedTripMetadata{}
	for i, episode := range storedTripEpisodes(t, pool) {
		byTrip[episode.tripID] = rows[i]
	}
	if m := byTrip["t1"]; !m.found || strValue(m.routeID) != "r1" || strValue(m.serviceID) != "weekday" || strValue(m.blockID) != "b1" {
		t.Errorf("t1 metadata = found %v route %s service %s block %s, want r1/weekday/b1", m.found, strValue(m.routeID), strValue(m.serviceID), strValue(m.blockID))
	}
	// An empty block_id is stored as null.
	if m := byTrip["t2"]; !m.found || strValue(m.routeID) != "r2" || m.blockID != nil {
		t.Errorf("t2 metadata = found %v route %s block %s, want r2 and a null block", m.found, strValue(m.routeID), strValue(m.blockID))
	}
	// The ID is looked up exactly as reported, so a prefixed ID is not found.
	if m := byTrip["a_t1"]; m.found || m.routeID != nil || m.serviceID != nil || m.blockID != nil {
		t.Errorf("a_t1 metadata = %+v, want not found and all null", m)
	}
}

// Without a compiled schedule with a trip index, no metadata row is written:
// "not found" would be a false claim.
func TestTripMetadata_NoScheduleWritesNothing(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour))
	h.lookupTrip = func(string, string) gtfs.TripLookup { return gtfs.TripLookup{} }

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}}), stopT0)

	if n := count(t, pool, "unmatched_trip_episode"); n != 1 {
		t.Fatalf("got %d trip episodes, want 1", n)
	}
	if n := count(t, pool, "trip_metadata_version"); n != 0 {
		t.Errorf("got %d trip metadata rows without a schedule, want 0", n)
	}
}

func TestTripMetadata_Trigger1Reuse(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour))
	withTrips(h, agencyATrips(map[string]gtfs.TripInfo{"t1": {RouteID: "r1", ServiceID: "weekday"}}))
	reported := tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}})
	quiet := tripsResponse([]string{"a"}, map[string][]string{})

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), quiet, stopT0.Add(time.Minute))
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0.Add(2*time.Minute))

	if n := count(t, pool, "unmatched_trip_episode"); n != 2 {
		t.Fatalf("got %d trip episodes, want 2", n)
	}
	if n := count(t, pool, "trip_metadata_version"); n != 1 {
		t.Errorf("got %d trip metadata rows, want the first one reused", n)
	}
	if n := count(t, pool, "unmatched_trip_episode_metadata"); n != 2 {
		t.Errorf("got %d links, want 2", n)
	}
}

func TestTripMetadata_Trigger2OnlyWhenChanged(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	store := gtfs.NewStaticStore()
	withStaticVersion(t, h, pool, store, stopT0.Add(-time.Hour))
	withTrips(h, agencyATrips(map[string]gtfs.TripInfo{"t1": {RouteID: "r1", ServiceID: "weekday"}}))
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}}), stopT0)

	unchanged := withStaticVersion(t, h, pool, store, stopT0.Add(time.Hour))
	h.onStaticVersion(ctx, stopServer, unchanged)
	if n := count(t, pool, "trip_metadata_version"); n != 1 {
		t.Fatalf("unchanged facts wrote %d trip metadata rows, want 1", n)
	}

	moved := withStaticVersion(t, h, pool, store, stopT0.Add(2*time.Hour))
	withTrips(h, agencyATrips(map[string]gtfs.TripInfo{"t1": {RouteID: "r9", ServiceID: "weekday"}}))
	h.onStaticVersion(ctx, stopServer, moved)
	if n := count(t, pool, "trip_metadata_version"); n != 2 {
		t.Fatalf("changed facts left %d trip metadata rows, want 2", n)
	}
	if n := count(t, pool, "unmatched_trip_episode_metadata"); n != 2 {
		t.Errorf("got %d links, want 2", n)
	}
}

// An episode opened while no static version is current gets its metadata
// from trigger 2.
func TestTripMetadata_Trigger2AfterOpenWithoutVersion(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	withTrips(h, agencyATrips(map[string]gtfs.TripInfo{"t1": {RouteID: "r1", ServiceID: "weekday"}}))
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}}), stopT0)
	if n := count(t, pool, "trip_metadata_version"); n != 0 {
		t.Fatalf("got %d trip metadata rows before any version, want 0", n)
	}

	version := withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(time.Hour))
	h.onStaticVersion(ctx, stopServer, version)

	rows := tripMetadataRows(t, pool)
	if len(rows) != 1 || !rows[0].found || strValue(rows[0].routeID) != "r1" {
		t.Fatalf("trip metadata = %+v, want one found row for r1", rows)
	}
}

// Stop and trip episode IDs come from different tables, so retention deleting
// one kind must not drop the other kind's episode with the same ID.
func TestDropEpisodes_KeepsOtherKind(t *testing.T) {
	episodes := newOpenEpisodes()
	entry := episodes.forServer(stopServer.ObaBaseURL, stopServer)
	entry.open[stopKey("a", "1")] = &openEpisode{kind: unmatchedStop, episodeID: 7}
	entry.open[tripKey("a", "1")] = &openEpisode{kind: unmatchedTrip, episodeID: 7}

	episodes.dropTripEpisodes([]int64{7})

	if _, ok := entry.open[tripKey("a", "1")]; ok {
		t.Error("deleted trip episode is still in memory")
	}
	if _, ok := entry.open[stopKey("a", "1")]; !ok {
		t.Error("stop episode with the same ID was dropped")
	}
}

func TestRecordOBAMetrics_TripFailedWriteReplayedWithOwnTime(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	reported := tripsResponse([]string{"a"}, map[string][]string{"a": {"t1"}})
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	h.RecordOBAMetrics(canceled, stopServer, stopAgencies("a"), reported, stopT0)
	if n := count(t, pool, "unmatched_trip_episode"); n != 0 {
		t.Fatalf("failed write left %d trip episodes", n)
	}
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0.Add(time.Minute))
	if got := onlyTripEpisode(t, pool).openedAt; !got.Equal(stopT0) {
		t.Fatalf("opened at %v, want the failed poll's time %v", got, stopT0)
	}
}

func TestRecordOBAMetrics_LargeTripListCommitsWithinTimeout(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	const numTrips = 2500
	tripIDs := make([]string, numTrips)
	for i := 0; i < numTrips; i++ {
		tripIDs[i] = fmt.Sprintf("trip-%04d", i)
	}

	reported := tripsResponse([]string{"a"}, map[string][]string{"a": tripIDs})
	reported.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"stop-1", "stop-2"}}
	reported.Data.Entry.StopIDsUnmatchedCount = map[string]int{"a": 2}

	start := time.Now()
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	elapsed := time.Since(start)

	if elapsed >= writeTimeout {
		t.Fatalf("opening %d unmatched trips took %v, want < %v", numTrips, elapsed, writeTimeout)
	}
	if n := count(t, pool, "unmatched_trip_episode"); n != numTrips {
		t.Fatalf("got %d trip episodes, want %d", n, numTrips)
	}
	if n := count(t, pool, "unmatched_stop_episode"); n != 2 {
		t.Fatalf("got %d stop episodes, want 2 (stops must commit alongside batched trips)", n)
	}

	// The subsequent poll closing them must also commit within writeTimeout.
	quiet := tripsResponse([]string{"a"}, map[string][]string{})
	startClose := time.Now()
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), quiet, stopT0.Add(time.Minute))
	elapsedClose := time.Since(startClose)

	if elapsedClose >= writeTimeout {
		t.Fatalf("closing %d unmatched trips took %v, want < %v", numTrips, elapsedClose, writeTimeout)
	}

	var closedCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM unmatched_trip_episode WHERE close_reason = 'not_reported'`).Scan(&closedCount); err != nil {
		t.Fatal(err)
	}
	if closedCount != numTrips {
		t.Fatalf("closed trip episodes = %d, want %d", closedCount, numTrips)
	}
}

func TestGetNewestTripMetadataForTrips_PublishedAtOrdering(t *testing.T) {
	pool := newMigratedPool(t)
	serverID := mustEnsureServer(t, pool, testServer)

	var agencyID int64
	inTx(t, pool, func(q *dbgen.Queries) error {
		var err error
		agencyID, err = ensureAgency(ctx, q, serverID, "S", "1", "")
		return err
	})

	tOld := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	var vOldID, vNewID int64
	inTx(t, pool, func(q *dbgen.Queries) error {
		var err error
		vOldID, err = q.InsertGTFSStaticVersion(ctx, dbgen.InsertGTFSStaticVersionParams{
			ServerID:    serverID,
			PublishedAt: tOld,
		})
		if err != nil {
			return err
		}

		vNewID, err = q.InsertGTFSStaticVersion(ctx, dbgen.InsertGTFSStaticVersionParams{
			ServerID:    serverID,
			PublishedAt: tNew,
		})
		return err
	})

	var repID int64
	inTx(t, pool, func(q *dbgen.Queries) error {
		var err error
		repID, err = ensureReportedTrip(ctx, q, agencyID, "trip_ordering_test")
		return err
	})

	// Insert metadata for vNew FIRST (lower trip_metadata_version_id), then vOld.
	// Sorting by trip_metadata_version_id DESC would pick vOld, but sorting by
	// g.published_at DESC picks vNew, matching GetNewestTripMetadataForTrip.
	inTx(t, pool, func(q *dbgen.Queries) error {
		rNew := "new_version_route"
		_, err := q.InsertTripMetadataVersion(ctx, dbgen.InsertTripMetadataVersionParams{
			GtfsStaticVersionID: vNewID,
			AgencyID:            agencyID,
			ReportedTripID:      repID,
			StaticTripFound:     true,
			RouteID:             &rNew,
		})
		if err != nil {
			return err
		}
		rOld := "old_version_route"
		_, err = q.InsertTripMetadataVersion(ctx, dbgen.InsertTripMetadataVersionParams{
			GtfsStaticVersionID: vOldID,
			AgencyID:            agencyID,
			ReportedTripID:      repID,
			StaticTripFound:     true,
			RouteID:             &rOld,
		})
		return err
	})

	inTx(t, pool, func(q *dbgen.Queries) error {
		rows, err := q.GetNewestTripMetadataForTrips(ctx, []int64{repID})
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		if rows[0].GtfsStaticVersionID != vNewID {
			t.Fatalf("got version ID %d (published_at %v), want %d (published_at %v)",
				rows[0].GtfsStaticVersionID, tOld, vNewID, tNew)
		}
		if rows[0].RouteID == nil || *rows[0].RouteID != "new_version_route" {
			t.Fatalf("got route_id %v, want 'new_version_route'", rows[0].RouteID)
		}
		return nil
	})
}

func TestRecordOBAMetrics_ConcurrentTripBatchFirstInsert(t *testing.T) {
	pool := newMigratedPool(t)
	hs := NewHistoryService(pool, discardLogger(), "test", nil)

	const concurrency = 8
	const tripsPerBatch = 30
	var wg sync.WaitGroup
	wg.Add(concurrency)

	observedAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// Run RecordOBAMetrics concurrently with overlapping new trip IDs from
	// several goroutines to drive openTripChunk and its retry under READ COMMITTED.
	for i := 0; i < concurrency; i++ {
		go func(workerID int) {
			defer wg.Done()
			tripIDs := make([]string, tripsPerBatch)
			for j := 0; j < tripsPerBatch; j++ {
				tripIDs[j] = fmt.Sprintf("trip_%d", j+(workerID*15))
			}
			resp := tripsResponse([]string{"a"}, map[string][]string{"a": tripIDs})
			server := models.ObaServer{ServerName: "Concurrent Test", ObaBaseURL: "https://concurrent.example.com", AgencyID: "a"}
			servers := []models.ObaServer{{AgencyID: "a", AgencyName: "Agency a"}}

			hs.RecordOBAMetrics(ctx, server, servers, resp, observedAt)
		}(i)
	}

	wg.Wait()

	expectedTrips := make(map[string]bool)
	for i := 0; i < concurrency; i++ {
		for j := 0; j < tripsPerBatch; j++ {
			expectedTrips[fmt.Sprintf("trip_%d", j+(i*15))] = true
		}
	}

	if got := count(t, pool, "reported_trip"); got != len(expectedTrips) {
		t.Fatalf("reported_trip has %d rows, want %d", got, len(expectedTrips))
	}
}
