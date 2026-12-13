package history

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

var (
	vehicleT0      = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	vehicleFeedURL = "https://vehicles.example/vehicle-positions"
	vehicleServer  = models.ObaServer{
		ServerName: "vehicle-server",
		ObaBaseURL: "https://vehicles.example",
		AgencyID:   "a",
		AgencyName: "Agency A",
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: vehicleFeedURL,
		}},
	}
)

// testVehicle is a fresh, valid vehicle in transit on trip-1.
func testVehicle(id string, at time.Time) remoteGtfs.Vehicle {
	lat, lon := float32(47.6), float32(-122.3)
	sourceTime := at.Add(-10 * time.Second)
	status := gtfsrt.VehiclePosition_IN_TRANSIT_TO
	return remoteGtfs.Vehicle{
		ID:                &remoteGtfs.VehicleID{ID: id},
		Position:          &remoteGtfs.Position{Latitude: &lat, Longitude: &lon},
		Timestamp:         &sourceTime,
		CurrentStatus:     &status,
		Trip:              &remoteGtfs.Trip{ID: remoteGtfs.TripID{ID: "trip-1", RouteID: "route-1"}},
		IsEntityInMessage: true,
	}
}

func zeroCoordinates(v remoteGtfs.Vehicle) remoteGtfs.Vehicle {
	zero := float32(0)
	v.Position = &remoteGtfs.Position{Latitude: &zero, Longitude: &zero}
	return v
}

func onTrip(v remoteGtfs.Vehicle, tripID string) remoteGtfs.Vehicle {
	v.Trip = &remoteGtfs.Trip{ID: remoteGtfs.TripID{ID: tripID, RouteID: "route-1"}}
	return v
}

// vehicleSnapshot is a full-dataset snapshot of vehicleServer's feed.
func vehicleSnapshot(at time.Time, vehicles ...remoteGtfs.Vehicle) *models.RealtimeData {
	return filteredSnapshot(at, nil, vehicles...)
}

// filteredSnapshot is a full-dataset snapshot whose response also held the
// vehicles in alsoReported, which agency-mode filtering left out of this
// entry's view.
func filteredSnapshot(at time.Time, alsoReported []string, vehicles ...remoteGtfs.Vehicle) *models.RealtimeData {
	return sourceSnapshot(vehicleFeedURL, at, alsoReported, vehicles...)
}

// sourceSnapshot is filteredSnapshot for the configured feed rawURL, whose
// sanitized form drops any query string.
func sourceSnapshot(rawURL string, at time.Time, alsoReported []string, vehicles ...remoteGtfs.Vehicle) *models.RealtimeData {
	reported := make(map[string]struct{}, len(vehicles)+len(alsoReported))
	for _, id := range alsoReported {
		reported[id] = struct{}{}
	}
	snapshot := &models.RealtimeData{ObservationAt: at}
	for _, v := range vehicles {
		reported[v.GetID().ID] = struct{}{}
		snapshot.Vehicles = append(snapshot.Vehicles, models.RealtimeVehicle{Vehicle: v, FeedID: "0"})
	}
	snapshot.Feeds = []models.RealtimeFeed{{
		FeedID:             "0",
		FeedURL:            utils.SanitizeServerURL(rawURL),
		FullDataset:        true,
		SourceKey:          models.FeedSourceKey(rawURL),
		ReportedVehicleIDs: reported,
	}}
	return snapshot
}

// noWriteFailures fails the test when the service logged a failed history
// write.
func noWriteFailures(t *testing.T, logs fmt.Stringer) {
	t.Helper()
	if strings.Contains(logs.String(), "Failed to write investigation history") {
		t.Fatalf("a history write failed:\n%s", logs)
	}
}

func testBoxes(server models.ObaServer) *geo.BoundingBoxStore {
	boxes := geo.NewBoundingBoxStore()
	boxes.Set(server.ServerKey(), geo.BoundingBox{MinLat: 47, MaxLat: 48, MinLon: -123, MaxLon: -122})
	return boxes
}

func recordVehicles(h *HistoryService, c context.Context, server models.ObaServer, snapshot *models.RealtimeData) {
	h.RecordVehiclePositions(c, server, snapshot, metrics.NewVehicleAttributor(server, nil, nil), testBoxes(server), nil)
}

type storedVehicleEpisode struct {
	id          int64
	vehicleID   string
	anomaly     string
	closeReason *string
	links       map[string]int
}

func storedVehicleEpisodes(t *testing.T, pool *pgxpool.Pool) []storedVehicleEpisode {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT e.vehicle_anomaly_episode_id, v.external_vehicle_id, t.anomaly_code, e.close_reason
		FROM vehicle_anomaly_episode e
		JOIN vehicle_anomaly_type t ON t.anomaly_type_id = e.anomaly_type_id
		JOIN vehicle_entity v ON v.vehicle_entity_id = e.vehicle_entity_id
		ORDER BY e.vehicle_anomaly_episode_id`)
	if err != nil {
		t.Fatalf("query episodes: %v", err)
	}
	defer rows.Close()
	var ids []int64
	var episodes []storedVehicleEpisode
	for rows.Next() {
		var id int64
		var e storedVehicleEpisode
		if err := rows.Scan(&id, &e.vehicleID, &e.anomaly, &e.closeReason); err != nil {
			t.Fatalf("scan episode: %v", err)
		}
		e.id = id
		ids = append(ids, id)
		episodes = append(episodes, e)
	}
	rows.Close()
	for i, id := range ids {
		episodes[i].links = make(map[string]int)
		linkRows, err := pool.Query(ctx, `SELECT evidence_role FROM vehicle_anomaly_episode_evidence WHERE vehicle_anomaly_episode_id = $1`, id)
		if err != nil {
			t.Fatalf("query links: %v", err)
		}
		for linkRows.Next() {
			var role string
			if err := linkRows.Scan(&role); err != nil {
				t.Fatalf("scan link: %v", err)
			}
			episodes[i].links[role]++
		}
		linkRows.Close()
	}
	return episodes
}

func onlyVehicleEpisode(t *testing.T, pool *pgxpool.Pool) storedVehicleEpisode {
	t.Helper()
	episodes := storedVehicleEpisodes(t, pool)
	if len(episodes) != 1 {
		t.Fatalf("got %d episodes, want 1: %+v", len(episodes), episodes)
	}
	return episodes[0]
}

func findEpisode(t *testing.T, pool *pgxpool.Pool, anomaly vehicleAnomalyType) storedVehicleEpisode {
	t.Helper()
	for _, ep := range storedVehicleEpisodes(t, pool) {
		if ep.anomaly == string(anomaly) {
			return ep
		}
	}
	t.Fatalf("no episode found for anomaly %s", anomaly)
	return storedVehicleEpisode{}
}

func TestRecordVehiclePositions_NilPoolNoop(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test-build", nil)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
}

func TestRecordVehiclePositions_OpensAndCloses(t *testing.T) {
	h, pool, _ := newCountedHistory(t)

	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	episode := onlyVehicleEpisode(t, pool)
	if episode.anomaly != string(anomalyInvalidCoordinate) || episode.closeReason != nil || episode.links[evidenceOpening] != 1 {
		t.Fatalf("after the open: %+v", episode)
	}
	var valid bool
	var reason, agency *string
	if err := pool.QueryRow(ctx, `
		SELECT pe.position_valid, pe.position_validation_reason, a.external_agency_id
		FROM vehicle_position_evidence pe LEFT JOIN agency a ON a.agency_id = pe.agency_id`).Scan(&valid, &reason, &agency); err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	if valid || reason == nil || *reason != string(geo.PositionPlaceholderZeroCoordinate) || agency == nil || *agency != "a" {
		t.Fatalf("evidence valid=%v reason=%v agency=%v", valid, reason, agency)
	}

	later := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(later, testVehicle("bus-1", later)))

	episode = onlyVehicleEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != string(closeCoordinatesValidAgain) || episode.links[evidenceResolution] != 1 {
		t.Fatalf("after the close: %+v", episode)
	}
	if n := count(t, pool, "vehicle_position_response"); n != 2 {
		t.Errorf("got %d responses, want one per tick that changed something", n)
	}
}

// A vehicle with a future timestamp beyond skew does not close an open stale episode,
// while a vehicle with a slightly fast clock (within skew) does close it.
func TestRecordVehiclePositions_FutureTimestampDoesNotCloseStaleEpisode(t *testing.T) {
	h, pool, _ := newCountedHistory(t)

	// Tick 1: open a stale_source_timestamp episode.
	v := testVehicle("bus-1", vehicleT0)
	stale := vehicleT0.Add(-time.Hour)
	v.Timestamp = &stale
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, v))

	staleEp := findEpisode(t, pool, anomalyStaleSourceTimestamp)
	if staleEp.closeReason != nil {
		t.Fatalf("after open: %+v", staleEp)
	}

	// Tick 2: observation with a future timestamp beyond skew.
	// Stale episode stays open; an invalid_timestamp episode opens.
	later := vehicleT0.Add(30 * time.Second)
	vFuture := testVehicle("bus-1", later)
	future := later.Add(15 * time.Minute)
	vFuture.Timestamp = &future
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(later, vFuture))

	staleEp = findEpisode(t, pool, anomalyStaleSourceTimestamp)
	if staleEp.closeReason != nil {
		t.Fatalf("future timestamp closed stale episode: %+v", staleEp)
	}
	invalidEp := findEpisode(t, pool, anomalyInvalidTimestamp)
	if invalidEp.closeReason != nil {
		t.Fatalf("invalid timestamp episode prematurely closed: %+v", invalidEp)
	}

	// Tick 3: slightly fast clock (2s ahead, within skew) legitimately closes both episodes.
	evenLater := later.Add(30 * time.Second)
	vSlightlyFast := testVehicle("bus-1", evenLater)
	slightlyFast := evenLater.Add(2 * time.Second)
	vSlightlyFast.Timestamp = &slightlyFast
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(evenLater, vSlightlyFast))

	staleEp = findEpisode(t, pool, anomalyStaleSourceTimestamp)
	if staleEp.closeReason == nil || *staleEp.closeReason != string(closeFreshSourceTimestamp) {
		t.Fatalf("after slightly fast fresh observation: %+v", staleEp)
	}
	invalidEp = findEpisode(t, pool, anomalyInvalidTimestamp)
	if invalidEp.closeReason == nil || *invalidEp.closeReason != string(closeTimestampValidAgain) {
		t.Fatalf("after slightly fast fresh observation: %+v", invalidEp)
	}
}

// An invalid_timestamp episode opens on malformed timestamps (millisecond encoding,
// non-positive, future clock skew), survives unjudged ticks, and closes with
// timestamp_valid_again once timestamps become valid.
func TestRecordVehiclePositions_InvalidTimestampLifecycle(t *testing.T) {
	h, pool, _ := newCountedHistory(t)

	// Tick 1: open invalid_timestamp with millisecond-encoded timestamp.
	v := testVehicle("bus-1", vehicleT0)
	msec := time.Unix(1732750000000, 0)
	v.Timestamp = &msec
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, v))

	ep := findEpisode(t, pool, anomalyInvalidTimestamp)
	if ep.closeReason != nil || ep.links[evidenceOpening] != 1 {
		t.Fatalf("after open: %+v", ep)
	}

	// Tick 2: non-positive timestamp (Unix 0) is also invalid, episode remains open.
	later := vehicleT0.Add(30 * time.Second)
	vZero := testVehicle("bus-1", later)
	zeroTime := time.Unix(0, 0)
	vZero.Timestamp = &zeroTime
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(later, vZero))

	ep = findEpisode(t, pool, anomalyInvalidTimestamp)
	if ep.closeReason != nil {
		t.Fatalf("zero timestamp closed episode: %+v", ep)
	}

	// Tick 3: missing timestamp (nil) cannot judge, episode remains open.
	stillLater := later.Add(30 * time.Second)
	vNil := testVehicle("bus-1", stillLater)
	vNil.Timestamp = nil
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(stillLater, vNil))

	ep = findEpisode(t, pool, anomalyInvalidTimestamp)
	if ep.closeReason != nil {
		t.Fatalf("nil timestamp closed episode: %+v", ep)
	}

	// Tick 4: valid fresh timestamp closes the episode with timestamp_valid_again.
	finalTick := stillLater.Add(30 * time.Second)
	vValid := testVehicle("bus-1", finalTick)
	vValid.Timestamp = &finalTick
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(finalTick, vValid))

	ep = findEpisode(t, pool, anomalyInvalidTimestamp)
	if ep.closeReason == nil || *ep.closeReason != string(closeTimestampValidAgain) {
		t.Fatalf("valid timestamp did not close episode: %+v", ep)
	}
	if ep.links[evidenceResolution] != 1 {
		t.Fatalf("resolution evidence not linked: %+v", ep)
	}
}

// A vehicle timestamp PostgreSQL cannot store, such as one sent in
// microseconds, must not fail the insert and lose the other vehicles'
// evidence. The invalid_timestamp episode still opens, with a null stored time.
func TestRecordVehiclePositions_OutOfRangeVehicleTimestamp(t *testing.T) {
	for name, ts := range map[string]time.Time{
		"microseconds":  time.Unix(1732750000000000, 0),
		"before year 1": time.Unix(-9000000000000, 0),
	} {
		t.Run(name, func(t *testing.T) {
			logger, logs := bufferLogger()
			h, pool, _ := newCountedHistory(t)
			h.logger = logger

			bad := testVehicle("bus-bad", vehicleT0)
			bad.Timestamp = &ts
			recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0,
				zeroCoordinates(testVehicle("bus-1", vehicleT0)), bad))

			if strings.Contains(logs.String(), "Failed to write investigation history") {
				t.Fatalf("history write failed: %s", logs)
			}
			findEpisode(t, pool, anomalyInvalidCoordinate)
			findEpisode(t, pool, anomalyInvalidTimestamp)

			var sourceTime *time.Time
			if err := pool.QueryRow(context.Background(),
				`SELECT e.vehicle_source_time FROM vehicle_position_evidence e
				 JOIN vehicle_entity v USING (vehicle_entity_id)
				 WHERE v.external_vehicle_id = 'bus-bad'`).Scan(&sourceTime); err != nil {
				t.Fatal(err)
			}
			if sourceTime != nil {
				t.Errorf("vehicle_source_time = %v, want null", sourceTime)
			}
		})
	}
}

// A feed header timestamp PostgreSQL cannot store must not fail the response
// insert either; it is stored as null.
func TestRecordVehiclePositions_OutOfRangeHeaderTimestamp(t *testing.T) {
	logger, logs := bufferLogger()
	h, pool, _ := newCountedHistory(t)
	h.logger = logger

	snapshot := vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0)))
	ts := time.Unix(1732750000000000, 0)
	for i := range snapshot.Feeds {
		snapshot.Feeds[i].SourceTimestamp = &ts
	}
	recordVehicles(h, ctx, vehicleServer, snapshot)

	if strings.Contains(logs.String(), "Failed to write investigation history") {
		t.Fatalf("history write failed: %s", logs)
	}
	findEpisode(t, pool, anomalyInvalidCoordinate)
	var headerTime *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT source_header_time FROM vehicle_position_response`).Scan(&headerTime); err != nil {
		t.Fatal(err)
	}
	if headerTime != nil {
		t.Errorf("source_header_time = %v, want null", headerTime)
	}
}

func TestStorableTime(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   time.Time
		want bool
	}{
		{"now", vehicleT0, true},
		{"year 1", minStorableTime, true},
		{"before year 1", minStorableTime.Add(-time.Nanosecond), false},
		{"last moment before the limit", maxStorableTime.Add(-time.Nanosecond), true},
		{"at the limit", maxStorableTime, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if got := storableTime(&in) != nil; got != tc.want {
				t.Errorf("storableTime(%v) kept = %t, want %t", in, got, tc.want)
			}
		})
	}
	if storableTime(nil) != nil {
		t.Error("storableTime(nil) != nil")
	}
}

// One evidence row per vehicle per response is shared by every episode the
// tick opens for it.
func TestRecordVehiclePositions_SharesEvidenceAcrossEpisodes(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	v := zeroCoordinates(testVehicle("bus-1", vehicleT0))
	stale := vehicleT0.Add(-time.Hour)
	v.Timestamp = &stale

	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, v))

	if n := len(storedVehicleEpisodes(t, pool)); n != 2 {
		t.Fatalf("got %d episodes, want stale and invalid", n)
	}
	if n := count(t, pool, "vehicle_position_evidence"); n != 1 {
		t.Fatalf("got %d evidence rows, want 1", n)
	}
}

func TestRecordVehiclePositions_NotPresentInFullDatasetCloses(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0.Add(30*time.Second)))

	episode := onlyVehicleEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != string(closeNotPresentInFull) {
		t.Fatalf("close_reason = %v, want not_present_in_full_dataset", episode.closeReason)
	}
	if episode.links[evidenceResolution] != 0 {
		t.Fatalf("an absent vehicle got resolution evidence: %+v", episode)
	}
}

func TestVehicle_QuietTickNoDatabase(t *testing.T) {
	h, _, counter := newCountedHistory(t)
	invalid := zeroCoordinates(testVehicle("bus-1", vehicleT0))
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, invalid))
	if episode := onlyVehicleEpisode(t, h.pool); episode.anomaly != string(anomalyInvalidCoordinate) {
		t.Fatalf("first tick opened %+v, want invalid_coordinate", episode)
	}
	counter.reset()

	later := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(later, zeroCoordinates(testVehicle("bus-1", later)), testVehicle("bus-2", later)))

	if n := counter.count(""); n != 0 {
		t.Fatalf("quiet tick ran %d statements, want 0", n)
	}
}

func TestVehicle_MeaningfulChangeSurvivesRestart(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	t1 := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(t1, onTrip(zeroCoordinates(testVehicle("bus-1", t1)), "trip-2")))
	if links := onlyVehicleEpisode(t, pool).links; links[evidenceMeaningfulChange] != 1 {
		t.Fatalf("links after the trip change = %v", links)
	}

	// A restart loads the trip of the newest evidence, so the same trip is
	// not a change.
	restarted := NewHistoryService(pool, discardLogger(), "test-build", nil)
	t2 := vehicleT0.Add(time.Minute)
	recordVehicles(restarted, ctx, vehicleServer, vehicleSnapshot(t2, onTrip(zeroCoordinates(testVehicle("bus-1", t2)), "trip-2")))
	if links := onlyVehicleEpisode(t, pool).links; links[evidenceMeaningfulChange] != 1 {
		t.Fatalf("links after the restart = %v, want no new change", links)
	}
}

func TestVehicle_FailedWriteRecordedNextTick(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, testVehicle("bus-1", vehicleT0)))
	t1 := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, canceled, vehicleServer, vehicleSnapshot(t1, zeroCoordinates(testVehicle("bus-1", t1))))
	if n := count(t, pool, "vehicle_anomaly_episode"); n != 0 {
		t.Fatalf("failed write left %d episodes", n)
	}

	t2 := vehicleT0.Add(time.Minute)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(t2, zeroCoordinates(testVehicle("bus-1", t2))))
	var openedAt time.Time
	if err := pool.QueryRow(ctx, `
		SELECT r.observed_at FROM vehicle_anomaly_episode e
		JOIN vehicle_position_response r ON r.vehicle_position_response_id = e.opening_response_id`).Scan(&openedAt); err != nil {
		t.Fatalf("read opening: %v", err)
	}
	if !openedAt.Equal(t2) {
		t.Fatalf("opened at %v, want the next tick's time %v", openedAt, t2)
	}

	t3 := vehicleT0.Add(90 * time.Second)
	recordVehicles(h, canceled, vehicleServer, vehicleSnapshot(t3, testVehicle("bus-1", t3)))
	if onlyVehicleEpisode(t, pool).closeReason != nil {
		t.Fatal("failed write closed the episode")
	}
	t4 := vehicleT0.Add(2 * time.Minute)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(t4, testVehicle("bus-1", t4)))
	if onlyVehicleEpisode(t, pool).closeReason == nil {
		t.Fatal("the next tick did not close the episode")
	}
}

func TestRuleVersion_CreatedOnceAndOnChange(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.SetFetchInterval(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
	if n := count(t, pool, "vehicle_anomaly_rule_version"); n != len(vehicleAnomalyTypes) {
		t.Fatalf("got %d rule versions, want one per type", n)
	}
	var name string
	var seconds *int32
	if err := pool.QueryRow(ctx, `
		SELECT r.version_name, r.stale_age_threshold_seconds FROM vehicle_anomaly_rule_version r
		JOIN vehicle_anomaly_type t ON t.anomaly_type_id = r.anomaly_type_id
		WHERE t.anomaly_code = 'stale_source_timestamp'`).Scan(&name, &seconds); err != nil {
		t.Fatalf("read stale rule: %v", err)
	}
	if name != "logic 3, stale > 150s" || seconds == nil || *seconds != 150 {
		t.Fatalf("stale rule = %q, %v", name, seconds)
	}

	// The same rules after a restart reuse the stored versions.
	same := NewHistoryService(pool, discardLogger(), "test-build", nil)
	same.SetFetchInterval(30 * time.Second)
	recordVehicles(same, ctx, vehicleServer, vehicleSnapshot(vehicleT0.Add(time.Minute), zeroCoordinates(testVehicle("bus-2", vehicleT0))))
	if n := count(t, pool, "vehicle_anomaly_rule_version"); n != len(vehicleAnomalyTypes) {
		t.Fatalf("got %d rule versions after a restart with the same rules", n)
	}

	// A new fetch interval changes only the stale threshold.
	changed := NewHistoryService(pool, discardLogger(), "test-build", nil)
	changed.startedAt = vehicleT0.Add(time.Hour)
	changed.SetFetchInterval(10 * time.Second)
	recordVehicles(changed, ctx, vehicleServer, vehicleSnapshot(vehicleT0.Add(2*time.Minute), zeroCoordinates(testVehicle("bus-3", vehicleT0))))
	if n := count(t, pool, "vehicle_anomaly_rule_version"); n != len(vehicleAnomalyTypes)+1 {
		t.Fatalf("got %d rule versions, want one more for the stale type", n)
	}
}

// Bumping one anomaly type's rule logic version records a new rule version for
// that type only, leaving the other types' rule version rows unchanged.
func TestRuleVersion_BumpOneTypeLeavesOthersAlone(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.SetFetchInterval(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
	if n := count(t, pool, "vehicle_anomaly_rule_version"); n != len(vehicleAnomalyTypes) {
		t.Fatalf("initial rule versions = %d, want %d", n, len(vehicleAnomalyTypes))
	}

	// Bump only invalid_coordinate from 1 to 2.
	bumped := NewHistoryService(pool, discardLogger(), "test-build", nil)
	bumped.startedAt = vehicleT0.Add(time.Hour)
	bumped.SetFetchInterval(30 * time.Second)
	bumped.ruleLogicVersion = func(anomaly vehicleAnomalyType) int32 {
		if anomaly == anomalyInvalidCoordinate {
			return 2
		}
		return defaultRuleLogicVersion(anomaly)
	}
	recordVehicles(bumped, ctx, vehicleServer, vehicleSnapshot(vehicleT0.Add(time.Minute), zeroCoordinates(testVehicle("bus-2", vehicleT0))))

	// Exactly one new rule version row should be added.
	if n := count(t, pool, "vehicle_anomaly_rule_version"); n != len(vehicleAnomalyTypes)+1 {
		t.Fatalf("got %d rule versions, want %d after bumping one type", n, len(vehicleAnomalyTypes)+1)
	}

	// Verify that invalid_coordinate has 2 rows and the other types still have 1.
	for _, anomaly := range vehicleAnomalyTypes {
		var cnt int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM vehicle_anomaly_rule_version r
			JOIN vehicle_anomaly_type t ON t.anomaly_type_id = r.anomaly_type_id
			WHERE t.anomaly_code = $1`, string(anomaly)).Scan(&cnt); err != nil {
			t.Fatalf("count rule versions for %s: %v", anomaly, err)
		}
		want := 1
		if anomaly == anomalyInvalidCoordinate {
			want = 2
		}
		if cnt != want {
			t.Errorf("type %s has %d rule versions, want %d", anomaly, cnt, want)
		}
	}
}

// Agency-mode entries on one base URL can share a feed URL, each with a
// snapshot filtered to its own agency. A vehicle that moves from agency a's
// trips to agency b's keeps its one open episode: b continues it even when b
// runs first, a's filtered view does not close it, and b closes it when the
// vehicle recovers. The same holds after a restart.
func TestRecordVehiclePositions_HandoffBetweenAgenciesSharingAFeed(t *testing.T) {
	logger, logs := bufferLogger()
	h, pool, _ := newCountedHistory(t)
	h.logger = logger
	agencyB := vehicleServer
	agencyB.AgencyID, agencyB.AgencyName = "b", "Agency B"

	// b has already loaded its memory when a opens the episode.
	recordVehicles(h, ctx, agencyB, filteredSnapshot(vehicleT0.Add(-30*time.Second), nil))
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	t1 := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, agencyB, filteredSnapshot(t1, nil, zeroCoordinates(testVehicle("bus-1", t1))))
	recordVehicles(h, ctx, vehicleServer, filteredSnapshot(t1, []string{"bus-1"}))
	if episode := onlyVehicleEpisode(t, pool); episode.closeReason != nil {
		t.Fatalf("the handoff closed the episode: %+v", episode)
	}

	restarted := NewHistoryService(pool, logger, "test-build", nil)
	t2 := vehicleT0.Add(time.Minute)
	recordVehicles(restarted, ctx, vehicleServer, filteredSnapshot(t2, []string{"bus-1"}))
	recordVehicles(restarted, ctx, agencyB, filteredSnapshot(t2, nil, testVehicle("bus-1", t2)))

	episode := onlyVehicleEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != string(closeCoordinatesValidAgain) {
		t.Fatalf("close_reason = %v, want coordinates_valid_again from agency b", episode.closeReason)
	}
	noWriteFailures(t, logs)
}

// A server-scoped entry and an agency-mode entry on one base URL see the
// same vehicle. The first to record a change records it once; the second
// finds nothing left to do.
func TestRecordVehiclePositions_ServerAndAgencyEntriesShareEpisodes(t *testing.T) {
	logger, logs := bufferLogger()
	h, pool, _ := newCountedHistory(t)
	h.logger = logger
	serverScoped := vehicleServer
	serverScoped.AgencyID, serverScoped.AgencyName = "", ""

	recordVehicles(h, ctx, serverScoped, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
	t1 := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(t1, testVehicle("bus-1", t1)))
	recordVehicles(h, ctx, serverScoped, vehicleSnapshot(t1, testVehicle("bus-1", t1)))

	episode := onlyVehicleEpisode(t, pool)
	if episode.closeReason == nil || episode.links[evidenceResolution] != 1 {
		t.Fatalf("episode = %+v, want one close with one resolution", episode)
	}
	noWriteFailures(t, logs)
}

// separateTripResolver attributes trip-solo to a separately configured agency
// and every other trip to agency a.
type separateTripResolver struct{}

func (separateTripResolver) ResolveVehicleAttribution(_, _, tripID string) gtfs.AttributionResult {
	if tripID == "trip-solo" {
		return gtfs.AttributionResult{AgencyID: "solo", Reason: gtfs.AttributionSeparatelyConfigured}
	}
	return gtfs.AttributionResult{AgencyID: "a"}
}

func (separateTripResolver) AgencyNames(string) map[string]string { return nil }

// A server-scoped entry leaves the vehicles of a separately configured agency
// to that agency's entry. Their anomalies must not fail the transaction that
// also records the other vehicles. On a shared feed source both entries see the
// same episode: the server-scoped entry leaves it open while the vehicle is
// still anomalous, and may close it once the vehicle recovers.
func TestRecordVehiclePositions_ServerScopeSkipsSeparatelyConfiguredAgency(t *testing.T) {
	logger, logs := bufferLogger()
	h, pool, _ := newCountedHistory(t)
	h.logger = logger
	serverScoped := vehicleServer
	serverScoped.AgencyID, serverScoped.AgencyName = "", ""
	solo := vehicleServer
	solo.AgencyID, solo.AgencyName = "solo", "Solo Agency"
	attributor := metrics.NewVehicleAttributor(serverScoped, []models.ObaServer{vehicleServer}, separateTripResolver{})
	recordServerScoped := func(at time.Time, vehicles ...remoteGtfs.Vehicle) {
		h.RecordVehiclePositions(ctx, serverScoped, vehicleSnapshot(at, vehicles...), attributor, testBoxes(serverScoped), nil)
	}

	soloBus := zeroCoordinates(onTrip(testVehicle("bus-solo", vehicleT0), "trip-solo"))
	recordServerScoped(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0)), soloBus)
	noWriteFailures(t, logs)
	if episode := onlyVehicleEpisode(t, pool); episode.vehicleID != "bus-1" {
		t.Fatalf("the server-scoped entry recorded %q, want only bus-1", episode.vehicleID)
	}

	recordVehicles(h, ctx, solo, filteredSnapshot(vehicleT0, []string{"bus-1"}, soloBus))
	t1 := vehicleT0.Add(30 * time.Second)
	recordServerScoped(t1, zeroCoordinates(testVehicle("bus-1", t1)), zeroCoordinates(onTrip(testVehicle("bus-solo", t1), "trip-solo")))
	noWriteFailures(t, logs)
	episodes := storedVehicleEpisodes(t, pool)
	if len(episodes) != 2 {
		t.Fatalf("got %d episodes, want bus-1's and the one solo's entry recorded: %+v", len(episodes), episodes)
	}
	for _, episode := range episodes {
		if episode.closeReason != nil {
			t.Errorf("the episode of %s was closed as %s", episode.vehicleID, *episode.closeReason)
		}
	}

	// bus-solo recovers, and the server-scoped entry sees it first and closes
	// the episode solo's entry opened. Solo's entry then finds nothing to do.
	wantRecovered := func(after string) {
		t.Helper()
		noWriteFailures(t, logs)
		episodes := storedVehicleEpisodes(t, pool)
		if len(episodes) != 2 {
			t.Fatalf("after %s: got %d episodes, want 2: %+v", after, len(episodes), episodes)
		}
		for _, episode := range episodes {
			if episode.vehicleID == "bus-1" {
				if episode.closeReason != nil {
					t.Errorf("after %s: bus-1 is still anomalous, but its episode was closed as %s", after, *episode.closeReason)
				}
				continue
			}
			if episode.closeReason == nil || *episode.closeReason != string(closeCoordinatesValidAgain) || episode.links[evidenceResolution] != 1 {
				t.Errorf("after %s: bus-solo's episode = %+v, want it closed as coordinates_valid_again with one resolution", after, episode)
			}
		}
	}
	t2 := t1.Add(30 * time.Second)
	recovered := onTrip(testVehicle("bus-solo", t2), "trip-solo")
	recordServerScoped(t2, zeroCoordinates(testVehicle("bus-1", t2)), recovered)
	wantRecovered("the server-scoped entry")
	recordVehicles(h, ctx, solo, filteredSnapshot(t2, []string{"bus-1"}, recovered))
	wantRecovered("solo's entry")
}

// The server-scoped entry may have an open episode for a vehicle whose agency
// then gets its own entry, on another feed source. That entry cannot close the
// episode, so the server-scoped entry still does when the vehicle recovers. It
// adds nothing else for the vehicle in the meantime.
func TestRecordVehiclePositions_ServerScopeClosesEpisodeOfSeparatelyConfiguredAgency(t *testing.T) {
	logger, logs := bufferLogger()
	h, pool, _ := newCountedHistory(t)
	h.logger = logger
	serverScoped := vehicleServer
	serverScoped.AgencyID, serverScoped.AgencyName = "", ""
	attributor := metrics.NewVehicleAttributor(serverScoped, []models.ObaServer{vehicleServer}, separateTripResolver{})
	record := func(at time.Time, v remoteGtfs.Vehicle) {
		h.RecordVehiclePositions(ctx, serverScoped, vehicleSnapshot(at, v), attributor, testBoxes(serverScoped), nil)
	}

	record(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0)))
	if onlyVehicleEpisode(t, pool).closeReason != nil {
		t.Fatal("setup: the episode is not open")
	}

	// bus-1 now belongs to solo. It is still broken, on another trip, and its
	// stale timestamp would open a second episode.
	t1 := vehicleT0.Add(30 * time.Second)
	broken := zeroCoordinates(onTrip(testVehicle("bus-1", t1), "trip-solo"))
	stale := t1.Add(-time.Hour)
	broken.Timestamp = &stale
	record(t1, broken)
	if episode := onlyVehicleEpisode(t, pool); episode.closeReason != nil || episode.links[evidenceMeaningfulChange] != 0 {
		t.Fatalf("episode = %+v, want it open with no new evidence", episode)
	}

	t2 := t1.Add(30 * time.Second)
	record(t2, onTrip(testVehicle("bus-1", t2), "trip-solo"))
	episode := onlyVehicleEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != string(closeCoordinatesValidAgain) || episode.links[evidenceResolution] != 1 {
		t.Fatalf("episode = %+v, want it closed as coordinates_valid_again with its resolution", episode)
	}
	var agency string
	var reason *string
	if err := pool.QueryRow(ctx, `SELECT a.external_agency_id, e.attribution_reason
		FROM vehicle_position_evidence e JOIN agency a USING (agency_id)
		ORDER BY e.vehicle_position_evidence_id DESC LIMIT 1`).Scan(&agency, &reason); err != nil {
		t.Fatal(err)
	}
	if agency != "solo" || reason != nil {
		t.Errorf("resolution evidence has agency %q and reason %v, want solo and none", agency, reason)
	}
	noWriteFailures(t, logs)
}

// The rule versions are recorded at the first recording after startup, even
// when that run only closes episodes.
func TestRuleVersion_RecordedWhenARunOnlyCloses(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.SetFetchInterval(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	restarted := NewHistoryService(pool, discardLogger(), "test-build", nil)
	restarted.startedAt = vehicleT0.Add(time.Hour)
	restarted.SetFetchInterval(10 * time.Second)
	t1 := vehicleT0.Add(30 * time.Second)
	recordVehicles(restarted, ctx, vehicleServer, vehicleSnapshot(t1, testVehicle("bus-1", t1)))

	if onlyVehicleEpisode(t, pool).closeReason == nil {
		t.Fatal("the run did not close the episode")
	}
	if n := count(t, pool, "vehicle_anomaly_rule_version"); n != len(vehicleAnomalyTypes)+1 {
		t.Fatalf("got %d rule versions, want the changed stale rule recorded", n)
	}
}

// A vehicle known only from a trip update has no position entity, so it is
// not judged.
func TestRecordVehiclePositions_SkipsTripUpdateOnlyVehicles(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	v := testVehicle("bus-1", vehicleT0)
	v.Position = nil
	v.IsEntityInMessage = false

	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, v))

	if n := count(t, pool, "vehicle_anomaly_episode"); n != 0 {
		t.Fatalf("got %d episodes for a trip-update-only vehicle", n)
	}
}

// Evidence records the speed the telemetry pass computed for the vehicle
// this tick, and null when it computed none.
func TestRecordVehiclePositions_EvidenceCarriesComputedSpeed(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	lastSeen := metrics.NewVehicleLastSeen()
	speed, ratio := 12.5, 0.25
	lastSeen.Set(vehicleServer.ServerKey(), "0", "bus-1", metrics.LastSeen{
		SpeedLastComputed:     vehicleT0,
		ComputedSpeedMps:      &speed,
		SpeedDiscrepancyRatio: &ratio,
	})
	attributor := metrics.NewVehicleAttributor(vehicleServer, nil, nil)
	snapshot := vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0)), zeroCoordinates(testVehicle("bus-2", vehicleT0)))

	h.RecordVehiclePositions(ctx, vehicleServer, snapshot, attributor, testBoxes(vehicleServer), lastSeen)

	rows, err := pool.Query(ctx, `
		SELECT v.external_vehicle_id, pe.computed_speed_mps, pe.speed_discrepancy_ratio
		FROM vehicle_position_evidence pe
		JOIN vehicle_entity v ON v.vehicle_entity_id = pe.vehicle_entity_id
		ORDER BY v.external_vehicle_id`)
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	defer rows.Close()
	got := map[string][2]*float64{}
	for rows.Next() {
		var id string
		var computed, discrepancy *float64
		if err := rows.Scan(&id, &computed, &discrepancy); err != nil {
			t.Fatalf("scan evidence: %v", err)
		}
		got[id] = [2]*float64{computed, discrepancy}
	}
	if s := got["bus-1"]; s[0] == nil || *s[0] != speed || s[1] == nil || *s[1] != ratio {
		t.Errorf("bus-1 speed, ratio = %v, %v; want %v, %v", s[0], s[1], speed, ratio)
	}
	if s := got["bus-2"]; s[0] != nil || s[1] != nil {
		t.Errorf("bus-2 has no computed speed but got %v, %v", s[0], s[1])
	}
}

func TestRecordVehiclePositions_EvidenceCarriesFeedEntityID(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	attributor := metrics.NewVehicleAttributor(vehicleServer, nil, nil)
	snapshot := &models.RealtimeData{
		ObservationAt: vehicleT0,
		Vehicles: []models.RealtimeVehicle{
			{
				Vehicle:      zeroCoordinates(testVehicle("bus-1", vehicleT0)),
				FeedID:       "0",
				FeedEntityID: "entity-bus-1",
			},
			{
				Vehicle:      zeroCoordinates(testVehicle("bus-2", vehicleT0)),
				FeedID:       "0",
				FeedEntityID: "",
			},
		},
		Feeds: []models.RealtimeFeed{{
			FeedID:             "0",
			FeedURL:            utils.SanitizeServerURL(vehicleFeedURL),
			FullDataset:        true,
			SourceKey:          models.FeedSourceKey(vehicleFeedURL),
			ReportedVehicleIDs: map[string]struct{}{"bus-1": {}, "bus-2": {}},
		}},
	}

	h.RecordVehiclePositions(ctx, vehicleServer, snapshot, attributor, testBoxes(vehicleServer), nil)

	rows, err := pool.Query(ctx, `
		SELECT v.external_vehicle_id, pe.vehicle_position_evidence_id, pe.feed_entity_id
		FROM vehicle_position_evidence pe
		JOIN vehicle_entity v ON v.vehicle_entity_id = pe.vehicle_entity_id
		ORDER BY v.external_vehicle_id`)
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	defer rows.Close()
	type evResult struct {
		id           int64
		feedEntityID *string
	}
	got := map[string]evResult{}
	for rows.Next() {
		var extID string
		var evID int64
		var feedEntityID *string
		if err := rows.Scan(&extID, &evID, &feedEntityID); err != nil {
			t.Fatalf("scan evidence: %v", err)
		}
		got[extID] = evResult{id: evID, feedEntityID: feedEntityID}
	}
	if r, ok := got["bus-1"]; !ok || r.feedEntityID == nil || *r.feedEntityID != "entity-bus-1" {
		t.Errorf("bus-1 feed_entity_id = %v; want entity-bus-1", r.feedEntityID)
	}
	if r, ok := got["bus-2"]; !ok || r.feedEntityID != nil {
		t.Errorf("bus-2 feed_entity_id = %v; want nil", r.feedEntityID)
	}

	// Verify that GetVehiclePositionEvidence (the query backing E27 /v1/vehicle-position-evidence)
	// returns the populated and null feed_entity_id values.
	q := dbgen.New(pool)
	apiRows, err := q.GetVehiclePositionEvidence(ctx, []int64{got["bus-1"].id, got["bus-2"].id})
	if err != nil {
		t.Fatalf("GetVehiclePositionEvidence: %v", err)
	}
	byID := map[int64]*string{}
	for _, row := range apiRows {
		byID[row.VehiclePositionEvidenceID] = row.FeedEntityID
	}
	if id := byID[got["bus-1"].id]; id == nil || *id != "entity-bus-1" {
		t.Errorf("bus-1 API row feed_entity_id = %v; want entity-bus-1", id)
	}
	if id := byID[got["bus-2"].id]; id != nil {
		t.Errorf("bus-2 API row feed_entity_id = %v; want nil", id)
	}
}

// Feeds that select the agency by query string share one sanitized feed URL.
// Each entry's full dataset holds only its own agency's vehicles, so it must
// leave the other entry's open episode alone, every tick.
func TestRecordVehiclePositions_FeedsDifferingOnlyByQueryKeepTheirEpisodes(t *testing.T) {
	logger, logs := bufferLogger()
	h, pool, _ := newCountedHistory(t)
	h.logger = logger
	sfURL, acURL := vehicleFeedURL+"?agency=SF", vehicleFeedURL+"?agency=AC"
	sf, ac := vehicleServer, vehicleServer
	sf.AgencyID, sf.GtfsRTFeeds = "sf", []models.GtfsRTFeed{{VehiclePositionURL: sfURL}}
	ac.AgencyID, ac.GtfsRTFeeds = "ac", []models.GtfsRTFeed{{VehiclePositionURL: acURL}}

	for i := 0; i < 3; i++ {
		at := vehicleT0.Add(time.Duration(i) * 30 * time.Second)
		recordVehicles(h, ctx, sf, sourceSnapshot(sfURL, at, nil, zeroCoordinates(testVehicle("sf-1", at))))
		recordVehicles(h, ctx, ac, sourceSnapshot(acURL, at, nil, zeroCoordinates(testVehicle("ac-1", at))))
	}
	episodes := storedVehicleEpisodes(t, pool)
	if len(episodes) != 2 {
		t.Fatalf("got %d episodes, want one per agency: %+v", len(episodes), episodes)
	}
	for _, episode := range episodes {
		if episode.closeReason != nil {
			t.Fatalf("an entry closed the other entry's episode: %+v", episode)
		}
	}

	// Each entry still closes its own episode when its vehicle leaves.
	gone := vehicleT0.Add(2 * time.Minute)
	recordVehicles(h, ctx, sf, sourceSnapshot(sfURL, gone, nil))
	for _, episode := range storedVehicleEpisodes(t, pool) {
		switch episode.vehicleID {
		case "sf-1":
			if episode.closeReason == nil || *episode.closeReason != string(closeNotPresentInFull) {
				t.Errorf("sf-1 close_reason = %v, want not_present_in_full_dataset", episode.closeReason)
			}
		case "ac-1":
			if episode.closeReason != nil {
				t.Errorf("sf's tick closed ac-1's episode with %q", *episode.closeReason)
			}
		}
	}
	noWriteFailures(t, logs)
}

// After a restart, an episode whose feed URL has one configured source knows
// that source, so its vehicle's absence still closes it.
func TestRecordVehiclePositions_RestartWithOneSourceClosesOnAbsence(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	restarted := NewHistoryService(pool, discardLogger(), "test-build", []models.ObaServer{vehicleServer})
	recordVehicles(restarted, ctx, vehicleServer, vehicleSnapshot(vehicleT0.Add(30*time.Second)))

	if reason := onlyVehicleEpisode(t, pool).closeReason; reason == nil || *reason != string(closeNotPresentInFull) {
		t.Fatalf("close_reason = %v, want not_present_in_full_dataset", reason)
	}
}

// A response observed before the one that opened an episode, but recorded
// after it, does not close it.
func TestRecordVehiclePositions_OlderResponseDoesNotClose(t *testing.T) {
	logger, logs := bufferLogger()
	h, pool, _ := newCountedHistory(t)
	h.logger = logger
	newer := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(newer, zeroCoordinates(testVehicle("bus-1", newer))))

	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, testVehicle("bus-1", vehicleT0)))

	if onlyVehicleEpisode(t, pool).closeReason != nil {
		t.Fatal("an older response closed the episode")
	}
	noWriteFailures(t, logs)
}

// A newer healthy response closes the episode; a delayed older anomalous
// response must not open a new one for the old condition.
func TestRecordVehiclePositions_OlderAnomalyAfterCloseDoesNotReopen(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
	t2 := vehicleT0.Add(time.Minute)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(t2, testVehicle("bus-1", t2)))

	t1 := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(t1, zeroCoordinates(testVehicle("bus-1", t1))))

	if episode := onlyVehicleEpisode(t, pool); episode.closeReason == nil {
		t.Fatalf("a delayed older response reopened the condition: %+v", storedVehicleEpisodes(t, pool))
	}
}

// A newer response that reports the vehicle counts as a sighting even when
// agency filtering removed it from this entry's view, so a delayed older
// response from the same source cannot close the episode on absence.
func TestRecordVehiclePositions_FilteredSightingBlocksOlderAbsence(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
	t2 := vehicleT0.Add(time.Minute)
	recordVehicles(h, ctx, vehicleServer, filteredSnapshot(t2, []string{"bus-1"}))

	t1 := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, filteredSnapshot(t1, nil))

	if reason := onlyVehicleEpisode(t, pool).closeReason; reason != nil {
		t.Fatalf("a delayed older response closed the episode with %q", *reason)
	}
}

// Sightings of vehicles with no open episode are dropped after
// sightingRetention, so memory does not keep every vehicle ever seen.
func TestRecordVehiclePositions_PrunesOldSightings(t *testing.T) {
	h, _, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, testVehicle("bus-1", vehicleT0)))
	later := vehicleT0.Add(sightingRetention + time.Minute)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(later, testVehicle("bus-2", later)))

	entry := h.vehicles.forServer(utils.SanitizeServerURL(vehicleServer.ObaBaseURL), vehicleServer)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if _, ok := entry.sightings[vehicleSightingKey{source: models.FeedSourceKey(vehicleFeedURL), vehicleID: "bus-1"}]; ok {
		t.Fatal("kept a sighting older than sightingRetention with no open episode")
	}
	if _, ok := entry.sightings[vehicleSightingKey{source: models.FeedSourceKey(vehicleFeedURL), vehicleID: "bus-2"}]; !ok {
		t.Fatal("dropped a current sighting")
	}
}

// Under D11 a legacy key cannot match a configured feed: the endpoint's old
// identity was replaced by a source key. Its episode must close rather than
// sit open beside the episode the source-keyed endpoint opens.
func TestCollectVehicleDepartures_LegacySources(t *testing.T) {
	known := models.FeedSourceKey(vehicleFeedURL)
	other := models.FeedSourceKey(vehicleFeedURL + "?agency=other")
	legacy := legacySource(42)
	open := map[vehicleEpisodeKey]*openVehicleEpisode{
		{source: known, vehicleID: "kept", anomaly: anomalyInvalidCoordinate}:    {episodeID: 1},
		{source: other, vehicleID: "removed", anomaly: anomalyInvalidCoordinate}: {episodeID: 2},
		{source: legacy, vehicleID: "legacy", anomaly: anomalyInvalidCoordinate}: {episodeID: 3},
		{source: "", vehicleID: "unknown", anomaly: anomalyInvalidCoordinate}:    {episodeID: 4},
	}

	departures := collectVehicleDepartures(open, map[string]struct{}{known: {}}, true)
	if len(departures) != 3 {
		t.Fatalf("configured server departures = %+v, want the removed, legacy and unknown episodes", departures)
	}
	for _, departure := range departures {
		if departure.episodeID == 1 {
			t.Fatal("closed an episode from a configured source")
		}
	}
	all := collectVehicleDepartures(open, map[string]struct{}{known: {}}, false)
	if len(all) != len(open) {
		t.Fatalf("removed server departures = %+v, want all %d episodes", all, len(open))
	}
}

// collectVehicleDepartures must preserve the open episode's endpointID so
// closing does not issue a query to look it up (#480).
func TestCollectVehicleDepartures_CarriesEndpointID(t *testing.T) {
	known := models.FeedSourceKey(vehicleFeedURL)
	open := map[vehicleEpisodeKey]*openVehicleEpisode{
		{source: known, vehicleID: "bus-1", anomaly: anomalyInvalidCoordinate}: {episodeID: 10, endpointID: 99},
	}
	departures := collectVehicleDepartures(open, map[string]struct{}{}, true)
	if len(departures) != 1 {
		t.Fatalf("got %d departures, want 1", len(departures))
	}
	if departures[0].endpointID != 99 {
		t.Errorf("departure endpointID = %d, want 99", departures[0].endpointID)
	}
}

// seedLegacyVehicleEpisode inserts the state an upgrade leaves behind: one
// server, an endpoint with no feed_source_key, and an open episode on it.
func seedLegacyVehicleEpisode(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	var serverID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO onebusaway_server (normalized_base_url, display_name) VALUES ($1, $1)
		RETURNING server_id`, utils.SanitizeServerURL(vehicleServer.ObaBaseURL)).Scan(&serverID); err != nil {
		t.Fatalf("insert server: %v", err)
	}
	var endpointID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO vehicle_position_endpoint (server_id, normalized_vehicle_position_url)
		VALUES ($1, $2) RETURNING endpoint_id`, serverID, vehicleFeedURL).Scan(&endpointID); err != nil {
		t.Fatalf("insert legacy endpoint: %v", err)
	}
	var vehicleEntityID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO vehicle_entity (endpoint_id, external_vehicle_id) VALUES ($1, 'bus-1')
		RETURNING vehicle_entity_id`, endpointID).Scan(&vehicleEntityID); err != nil {
		t.Fatalf("insert vehicle: %v", err)
	}
	var typeID int16
	if err := pool.QueryRow(ctx, `SELECT anomaly_type_id FROM vehicle_anomaly_type WHERE anomaly_code = 'invalid_coordinate'`).Scan(&typeID); err != nil {
		t.Fatalf("find anomaly type: %v", err)
	}
	var ruleID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO vehicle_anomaly_rule_version
			(anomaly_type_id, rule_logic_version, version_name, effective_at)
		VALUES ($1, 1, 'legacy', $2) RETURNING rule_version_id`, typeID, vehicleT0).Scan(&ruleID); err != nil {
		t.Fatalf("insert rule version: %v", err)
	}
	var responseID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO vehicle_position_response (endpoint_id, observed_at, incrementality)
		VALUES ($1, $2, 'FULL_DATASET') RETURNING vehicle_position_response_id`,
		endpointID, vehicleT0).Scan(&responseID); err != nil {
		t.Fatalf("insert response: %v", err)
	}
	var episodeID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO vehicle_anomaly_episode
			(vehicle_entity_id, anomaly_type_id, rule_version_id, opening_response_id)
		VALUES ($1, $2, $3, $4) RETURNING vehicle_anomaly_episode_id`,
		vehicleEntityID, typeID, ruleID, responseID).Scan(&episodeID); err != nil {
		t.Fatalf("insert episode: %v", err)
	}
	var evidenceID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO vehicle_position_evidence
			(vehicle_position_response_id, vehicle_entity_id, position_valid)
		VALUES ($1, $2, TRUE) RETURNING vehicle_position_evidence_id`,
		responseID, vehicleEntityID).Scan(&evidenceID); err != nil {
		t.Fatalf("insert evidence: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO vehicle_anomaly_episode_evidence
			(vehicle_anomaly_episode_id, vehicle_position_evidence_id, evidence_role)
		VALUES ($1, $2, 'opening')`, episodeID, evidenceID); err != nil {
		t.Fatalf("link opening evidence: %v", err)
	}
}

// An empty configuration is a failed remote-config fetch at boot, not a
// departure of every server. No episode may close in that case.
func TestCloseOpenVehicleEpisodes_EmptyConfigClosesNothing(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	seedLegacyVehicleEpisode(t, pool)

	if h.CloseOpenVehicleEpisodes(ctx, nil) {
		t.Fatal("an empty configuration closed an episode")
	}
	if episode := onlyVehicleEpisode(t, pool); episode.closeReason != nil {
		t.Fatalf("empty configuration closed an episode with %q", *episode.closeReason)
	}
}

// After an upgrade, a legacy episode cannot be reached by a tick of the new
// source-keyed feed. It must close as superseded instead of staying open next
// to the new episode the same feed opens.
func TestCloseOpenVehicleEpisodes_LegacyEpisodeSupersededBySourceKey(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	seedLegacyVehicleEpisode(t, pool)
	later := vehicleT0.Add(30 * time.Second)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(later, zeroCoordinates(testVehicle("bus-1", later))))

	if !h.CloseOpenVehicleEpisodes(ctx, []models.ObaServer{vehicleServer}) {
		t.Fatal("did not close the superseded legacy episode")
	}
	episodes := storedVehicleEpisodes(t, pool)
	if len(episodes) != 2 {
		t.Fatalf("got %d episodes, want the legacy and the source-keyed one: %+v", len(episodes), episodes)
	}
	closed := 0
	for _, episode := range episodes {
		if episode.closeReason == nil {
			continue
		}
		if *episode.closeReason != string(closeFeedRemoved) {
			t.Errorf("legacy episode closed with %q, want feed_removed", *episode.closeReason)
		}
		closed++
	}
	if closed != 1 {
		t.Fatalf("closed %d episodes, want only the legacy one: %+v", closed, episodes)
	}
}

// When a feed is removed from a still-configured server during a config
// refresh, in-memory open episodes on that feed close with feed_removed.
func TestCloseOpenVehicleEpisodes_InMemoryFeedRemoved(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))
	if episode := onlyVehicleEpisode(t, pool); episode.closeReason != nil {
		t.Fatalf("after open: %+v", episode)
	}

	serverNoFeeds := vehicleServer
	serverNoFeeds.GtfsRTFeeds = nil
	if !h.CloseOpenVehicleEpisodes(ctx, []models.ObaServer{serverNoFeeds}) {
		t.Fatal("did not close in-memory episode when feed was removed")
	}

	if episode := onlyVehicleEpisode(t, pool); episode.closeReason == nil || *episode.closeReason != string(closeFeedRemoved) {
		t.Fatalf("after feed removed: %+v", episode)
	}
}

// When multiple episodes on the same feed close on feed removal, they share a
// single synthetic closing response rather than creating one per episode (#480).
func TestCloseOpenVehicleEpisodes_SyntheticResponseReusedPerEndpoint(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0,
		zeroCoordinates(testVehicle("bus-1", vehicleT0)),
		zeroCoordinates(testVehicle("bus-2", vehicleT0)),
	))

	serverNoFeeds := vehicleServer
	serverNoFeeds.GtfsRTFeeds = nil
	if !h.CloseOpenVehicleEpisodes(ctx, []models.ObaServer{serverNoFeeds}) {
		t.Fatal("did not close episodes when feed was removed")
	}

	rows, err := pool.Query(ctx, `
		SELECT e.close_reason, e.closing_response_id
		FROM vehicle_anomaly_episode e
		JOIN vehicle_entity v ON v.vehicle_entity_id = e.vehicle_entity_id
		ORDER BY v.external_vehicle_id`)
	if err != nil {
		t.Fatalf("query closed episodes: %v", err)
	}
	defer rows.Close()

	var closingIDs []int64
	for rows.Next() {
		var reason *string
		var closingID *int64
		if err := rows.Scan(&reason, &closingID); err != nil {
			t.Fatalf("scan closed episode: %v", err)
		}
		if reason == nil || *reason != string(closeFeedRemoved) {
			t.Fatalf("closeReason = %v, want feed_removed", reason)
		}
		if closingID == nil {
			t.Fatal("closingResponseID is nil")
		}
		closingIDs = append(closingIDs, *closingID)
	}
	if len(closingIDs) != 2 {
		t.Fatalf("got %d closed episodes, want 2", len(closingIDs))
	}
	if closingIDs[0] != closingIDs[1] {
		t.Fatalf("episodes on same endpoint closed with different synthetic responses: %d vs %d", closingIDs[0], closingIDs[1])
	}
}

// Feeds with empty vehicle-position URLs must be skipped and not treated as
// configured sources (#480).
func TestCloseOpenVehicleEpisodes_EmptyVehiclePositionURLIgnored(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	serverWithEmptyFeed := vehicleServer
	serverWithEmptyFeed.GtfsRTFeeds = []models.GtfsRTFeed{
		{TripUpdateURL: "https://example.com/tu", VehiclePositionURL: ""},
	}
	// The vehicle position feed was removed, only a trip update feed remains.
	// The episode must close as feed_removed.
	if !h.CloseOpenVehicleEpisodes(ctx, []models.ObaServer{serverWithEmptyFeed}) {
		t.Fatal("did not close episode when vehicle feed was replaced by trip-update-only feed")
	}

	if episode := onlyVehicleEpisode(t, pool); episode.closeReason == nil || *episode.closeReason != string(closeFeedRemoved) {
		t.Fatalf("after replacement: %+v", episode)
	}
}

// A canceled context must stop CloseOpenVehicleEpisodes without processing
// or closing episodes (#480).
func TestCloseOpenVehicleEpisodes_CanceledContextStopsPromptly(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, zeroCoordinates(testVehicle("bus-1", vehicleT0))))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel() // pre-canceled

	serverNoFeeds := vehicleServer
	serverNoFeeds.GtfsRTFeeds = nil
	if h.CloseOpenVehicleEpisodes(canceledCtx, []models.ObaServer{serverNoFeeds}) {
		t.Fatal("expected CloseOpenVehicleEpisodes to return false on pre-canceled context")
	}
	if episode := onlyVehicleEpisode(t, pool); episode.closeReason != nil {
		t.Fatalf("canceled context closed an episode: %+v", episode)
	}
}

// When a departure has endpointID == 0 (e.g. from an unpopulated legacy struct),
// closeDepartedVehicleEpisodes falls back to looking up the episode to find its endpoint ID (#480).
func TestCloseDepartedVehicleEpisodes_FallbackLookupWhenEndpointIDZero(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	seedLegacyVehicleEpisode(t, pool)
	episodes := storedVehicleEpisodes(t, pool)
	if len(episodes) != 1 {
		t.Fatalf("want 1 seeded episode, got %d", len(episodes))
	}

	if !h.closeDepartedVehicleEpisodes(ctx, vehicleServer, nil, time.Time{}, vehicleDeparture{episodeID: episodes[0].id, endpointID: 0}) {
		t.Fatal("closeDepartedVehicleEpisodes failed with endpointID: 0")
	}

	if episode := onlyVehicleEpisode(t, pool); episode.closeReason == nil || *episode.closeReason != string(closeFeedRemoved) {
		t.Fatalf("episode did not close with feed_removed: %+v", episode)
	}
}

// Departures are committed in bounded batches of 50. When closing more than 50
// episodes, each batch commits incrementally (#480) and all batches share one
// synthetic closing response per endpoint (#490).
func TestCloseOpenVehicleEpisodes_Batching(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	vehicles := make([]remoteGtfs.Vehicle, 52)
	for i := 0; i < 52; i++ {
		vehicles[i] = zeroCoordinates(testVehicle(fmt.Sprintf("bus-%d", i), vehicleT0))
	}
	recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0, vehicles...))

	serverNoFeeds := vehicleServer
	serverNoFeeds.GtfsRTFeeds = nil
	if !h.CloseOpenVehicleEpisodes(ctx, []models.ObaServer{serverNoFeeds}) {
		t.Fatal("did not close episodes across batch boundary")
	}

	episodes := storedVehicleEpisodes(t, pool)
	if len(episodes) != 52 {
		t.Fatalf("got %d episodes, want 52", len(episodes))
	}
	for _, ep := range episodes {
		if ep.closeReason == nil || *ep.closeReason != string(closeFeedRemoved) {
			t.Fatalf("episode %+v did not close with feed_removed", ep)
		}
	}

	rows, err := pool.Query(ctx, `
		SELECT e.vehicle_anomaly_episode_id, e.closing_response_id, r.observed_at
		FROM vehicle_anomaly_episode e
		JOIN vehicle_position_response r ON r.vehicle_position_response_id = e.closing_response_id
		ORDER BY e.vehicle_anomaly_episode_id`)
	if err != nil {
		t.Fatalf("query closed episodes: %v", err)
	}
	defer rows.Close()

	var sharedClosingID *int64
	var sharedObservedAt *time.Time
	countEpisodes := 0
	for rows.Next() {
		var epID int64
		var closingID int64
		var observedAt time.Time
		if err := rows.Scan(&epID, &closingID, &observedAt); err != nil {
			t.Fatalf("scan episode: %v", err)
		}
		countEpisodes++
		if sharedClosingID == nil {
			sharedClosingID = &closingID
			sharedObservedAt = &observedAt
		} else {
			if closingID != *sharedClosingID {
				t.Fatalf("episode %d closed with response %d, want shared %d", epID, closingID, *sharedClosingID)
			}
			if !observedAt.Equal(*sharedObservedAt) {
				t.Fatalf("episode %d closed_at = %v, want shared %v", epID, observedAt, *sharedObservedAt)
			}
		}
	}
	if countEpisodes != 52 {
		t.Fatalf("got %d closed episodes, want 52", countEpisodes)
	}

	if totalResponses := count(t, pool, "vehicle_position_response"); totalResponses != 2 {
		t.Errorf("total responses = %d, want 2", totalResponses)
	}
}

// PostgreSQL rejects NUL and invalid UTF-8 in text. A vehicle with such an ID
// is skipped, with one warning per poll, and the other vehicles are still
// recorded.
func TestRecordVehiclePositions_SkipsUnstorableVehicleIDs(t *testing.T) {
	for name, badID := range map[string]string{"NUL": "bus\x00x", "invalid UTF-8": "bus\xff"} {
		t.Run(name, func(t *testing.T) {
			pool := newMigratedPool(t)
			logger, logs := bufferLogger()
			h := NewHistoryService(pool, logger, "test", nil)

			recordVehicles(h, ctx, vehicleServer, vehicleSnapshot(vehicleT0,
				zeroCoordinates(testVehicle(badID, vehicleT0)),
				zeroCoordinates(testVehicle(badID+"2", vehicleT0)),
				zeroCoordinates(testVehicle("bus-1", vehicleT0))))

			noWriteFailures(t, logs)
			if ep := onlyVehicleEpisode(t, pool); ep.vehicleID != "bus-1" {
				t.Errorf("episode is for vehicle %q, want bus-1", ep.vehicleID)
			}
			if got := strings.Count(logs.String(), "Skipped vehicles in investigation history"); got != 1 {
				t.Errorf("got %d skip warnings, want 1:\n%s", got, logs)
			}
			if !strings.Contains(logs.String(), "count=2") {
				t.Errorf("the skip warning does not count both vehicles:\n%s", logs)
			}
		})
	}
}

// An unstorable trip, route or feed entity ID is stored as null, and the
// vehicle is still recorded.
func TestRecordVehiclePositions_StoresUnstorableEvidenceIDsAsNull(t *testing.T) {
	const good = "ok"
	for name, bad := range map[string]string{"NUL": "x\x00y", "invalid UTF-8": "x\xff"} {
		for _, field := range []string{"trip_id", "route_id", "feed_entity_id"} {
			t.Run(name+" "+field, func(t *testing.T) {
				pool := newMigratedPool(t)
				logger, logs := bufferLogger()
				h := NewHistoryService(pool, logger, "test", nil)

				values := map[string]string{"trip_id": good, "route_id": good, "feed_entity_id": good}
				values[field] = bad
				snapshotAt := func(at time.Time) *models.RealtimeData {
					v := zeroCoordinates(testVehicle("bus-1", at))
					v.Trip = &remoteGtfs.Trip{ID: remoteGtfs.TripID{ID: values["trip_id"], RouteID: values["route_id"]}}
					snapshot := vehicleSnapshot(at, v)
					snapshot.Vehicles[0].FeedEntityID = values["feed_entity_id"]
					return snapshot
				}
				recordVehicles(h, ctx, vehicleServer, snapshotAt(vehicleT0))
				noWriteFailures(t, logs)

				stored := make(map[string]*string)
				var trip, route, entity *string
				if err := pool.QueryRow(ctx, `SELECT trip_id, route_id, feed_entity_id FROM vehicle_position_evidence`).Scan(&trip, &route, &entity); err != nil {
					t.Fatalf("read evidence: %v", err)
				}
				stored["trip_id"], stored["route_id"], stored["feed_entity_id"] = trip, route, entity
				for column, value := range stored {
					switch {
					case column == field && value != nil:
						t.Errorf("%s = %q, want null", column, *value)
					case column != field && (value == nil || *value != good):
						t.Errorf("%s = %v, want %q", column, value, good)
					}
				}

				// The same trip is not a change, even once a restart reloads
				// the stored null.
				restarted := NewHistoryService(pool, logger, "test", nil)
				recordVehicles(restarted, ctx, vehicleServer, snapshotAt(vehicleT0.Add(30*time.Second)))
				noWriteFailures(t, logs)
				if ep := onlyVehicleEpisode(t, pool); ep.links[evidenceMeaningfulChange] != 0 {
					t.Errorf("got %d change evidence rows, want 0", ep.links[evidenceMeaningfulChange])
				}
			})
		}
	}
}
