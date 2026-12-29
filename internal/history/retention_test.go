package history

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db/dbtest"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// retentionNow is the fixed "now" every retention test runs at.
var retentionNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func daysAgo(days int) time.Time {
	return retentionNow.Add(-time.Duration(days) * 24 * time.Hour)
}

const (
	configuredBaseURL = "https://configured.example.com"
	removedBaseURL    = "https://removed.example.com"
)

var configuredServers = []models.ObaServer{{ServerName: "configured", ObaBaseURL: configuredBaseURL}}

// retentionFixture inserts the rows retention reads directly, so each test
// controls every timestamp.
type retentionFixture struct {
	t           *testing.T
	pool        *pgxpool.Pool
	ruleVersion int64
}

func newRetentionFixture(t *testing.T) *retentionFixture {
	t.Helper()
	return &retentionFixture{t: t, pool: newMigratedPool(t)}
}

func (f *retentionFixture) id(query string, args ...any) int64 {
	f.t.Helper()
	return dbtest.ID(f.t, f.pool, query, args...)
}

func (f *retentionFixture) exec(query string, args ...any) {
	f.t.Helper()
	if err := dbtest.Exec(f.pool, query, args...); err != nil {
		f.t.Fatalf("exec %q: %v", query, err)
	}
}

func (f *retentionFixture) server(baseURL string) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO onebusaway_server (normalized_base_url, display_name)
		VALUES ($1, $1) RETURNING server_id`, utils.SanitizeServerURL(baseURL))
}

func (f *retentionFixture) agency(serverID int64, externalID string) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO agency (server_id, external_agency_id)
		VALUES ($1, $2) RETURNING agency_id`, serverID, externalID)
}

// responseAgency inserts a complete metrics response observed at the given
// time and returns its agency row.
func (f *retentionFixture) responseAgency(agencyID int64, observedAt time.Time) int64 {
	f.t.Helper()
	responseID := f.id(`INSERT INTO onebusaway_metrics_response (server_id, observed_at)
		SELECT server_id, $2 FROM agency WHERE agency_id = $1 RETURNING response_id`, agencyID, observedAt)
	return f.id(`INSERT INTO onebusaway_metrics_response_agency (response_id, agency_id, response_complete)
		VALUES ($1, $2, TRUE) RETURNING response_agency_id`, responseID, agencyID)
}

// stopEpisode inserts an unmatched stop episode opened at openedAt. It is
// closed at closedAt unless that is nil, and was last reported at
// lastReportedAt.
func (f *retentionFixture) stopEpisode(agencyID int64, stopID string, openedAt time.Time, closedAt *time.Time, lastReportedAt time.Time) int64 {
	f.t.Helper()
	stop := f.id(`INSERT INTO reported_stop (agency_id, oba_stop_id) VALUES ($1, $2) RETURNING reported_stop_id`, agencyID, stopID)
	first := f.responseAgency(agencyID, openedAt)
	var closing *int64
	var reason *string
	if closedAt != nil {
		id := f.responseAgency(agencyID, *closedAt)
		closing = &id
		r := "not_reported"
		reason = &r
	}
	return f.id(`INSERT INTO unmatched_stop_episode
		(reported_stop_id, agency_id, first_response_agency_id, closing_response_agency_id, last_reported_at, close_reason)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING unmatched_stop_episode_id`,
		stop, agencyID, first, closing, lastReportedAt, reason)
}

// tripEpisode is the unmatched trip counterpart of stopEpisode.
func (f *retentionFixture) tripEpisode(agencyID int64, tripID string, openedAt time.Time, closedAt *time.Time, lastReportedAt time.Time) int64 {
	f.t.Helper()
	trip := f.id(`INSERT INTO reported_trip (agency_id, oba_trip_id) VALUES ($1, $2) RETURNING reported_trip_id`, agencyID, tripID)
	first := f.responseAgency(agencyID, openedAt)
	var closing *int64
	var reason *string
	if closedAt != nil {
		id := f.responseAgency(agencyID, *closedAt)
		closing = &id
		r := "not_reported"
		reason = &r
	}
	return f.id(`INSERT INTO unmatched_trip_episode
		(reported_trip_id, agency_id, first_response_agency_id, closing_response_agency_id, last_reported_at, close_reason)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING unmatched_trip_episode_id`,
		trip, agencyID, first, closing, lastReportedAt, reason)
}

func (f *retentionFixture) endpoint(serverID int64, feedURL string) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO vehicle_position_endpoint (server_id, normalized_vehicle_position_url)
		VALUES ($1, $2) RETURNING endpoint_id`, serverID, feedURL)
}

func (f *retentionFixture) vehicleResponse(endpointID int64, observedAt time.Time) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO vehicle_position_response (endpoint_id, observed_at, incrementality)
		VALUES ($1, $2, 'FULL_DATASET') RETURNING vehicle_position_response_id`, endpointID, observedAt)
}

// vehicleEpisode inserts a stale-timestamp episode for a new vehicle on the
// endpoint, opened at openedAt and closed at closedAt unless that is nil,
// with one meaningful_change evidence row per evidenceAt.
func (f *retentionFixture) vehicleEpisode(endpointID int64, vehicleID string, openedAt time.Time, closedAt *time.Time, evidenceAt ...time.Time) int64 {
	f.t.Helper()
	if f.ruleVersion == 0 {
		f.ruleVersion = f.id(`INSERT INTO vehicle_anomaly_rule_version (anomaly_type_id, rule_logic_version, version_name, effective_at)
			VALUES (1, 1, 'v1', $1) RETURNING rule_version_id`, daysAgo(365))
	}
	vehicle := f.id(`INSERT INTO vehicle_entity (endpoint_id, external_vehicle_id) VALUES ($1, $2) RETURNING vehicle_entity_id`, endpointID, vehicleID)
	opening := f.vehicleResponse(endpointID, openedAt)
	var closing *int64
	var reason *string
	if closedAt != nil {
		id := f.vehicleResponse(endpointID, *closedAt)
		closing = &id
		r := "fresh_source_timestamp"
		reason = &r
	}
	episode := f.id(`INSERT INTO vehicle_anomaly_episode
		(vehicle_entity_id, anomaly_type_id, rule_version_id, opening_response_id, closing_response_id, close_reason)
		VALUES ($1, 1, $2, $3, $4, $5) RETURNING vehicle_anomaly_episode_id`,
		vehicle, f.ruleVersion, opening, closing, reason)
	for _, at := range evidenceAt {
		f.evidence(episode, vehicle, f.vehicleResponse(endpointID, at), "meaningful_change")
	}
	return episode
}

// evidence inserts an evidence row for the vehicle on the response and links
// it to the episode with the given role.
func (f *retentionFixture) evidence(episodeID, vehicleID, responseID int64, role string) int64 {
	f.t.Helper()
	evidenceID := f.id(`INSERT INTO vehicle_position_evidence (vehicle_position_response_id, vehicle_entity_id, position_valid)
		VALUES ($1, $2, TRUE) RETURNING vehicle_position_evidence_id`, responseID, vehicleID)
	f.exec(`INSERT INTO vehicle_anomaly_episode_evidence (vehicle_anomaly_episode_id, vehicle_position_evidence_id, evidence_role)
		VALUES ($1, $2, $3)`, episodeID, evidenceID, role)
	return evidenceID
}

// exists reports whether table has a row whose column equals id.
func (f *retentionFixture) exists(table, column string, id int64) bool {
	f.t.Helper()
	var found bool
	if err := f.pool.QueryRow(context.Background(),
		"SELECT EXISTS (SELECT 1 FROM "+table+" WHERE "+column+" = $1)", id).Scan(&found); err != nil {
		f.t.Fatalf("exists %s.%s = %d: %v", table, column, id, err)
	}
	return found
}

func (f *retentionFixture) run(servers []models.ObaServer, batchSize int32) retentionCounts {
	f.t.Helper()
	counts, err := runRetention(context.Background(), f.pool, newRetentionWindow(retentionNow, servers, batchSize, defaultRetentionPeriod))
	if err != nil {
		f.t.Fatalf("runRetention: %v", err)
	}
	return counts
}

func TestRetention_ClosedAfter90Days(t *testing.T) {
	f := newRetentionFixture(t)
	agency := f.agency(f.server(configuredBaseURL), "1")
	endpoint := f.endpoint(f.id("SELECT server_id FROM agency WHERE agency_id = $1", agency), "https://configured.example.com/vehicles")

	expiredStop := f.stopEpisode(agency, "stop-91", daysAgo(100), ptr(daysAgo(91)), daysAgo(91))
	keptStop := f.stopEpisode(agency, "stop-89", daysAgo(100), ptr(daysAgo(89)), daysAgo(89))
	expiredTrip := f.tripEpisode(agency, "trip-91", daysAgo(100), ptr(daysAgo(91)), daysAgo(91))
	keptTrip := f.tripEpisode(agency, "trip-89", daysAgo(100), ptr(daysAgo(89)), daysAgo(89))
	expiredVehicle := f.vehicleEpisode(endpoint, "bus-91", daysAgo(100), ptr(daysAgo(91)), daysAgo(95))
	keptVehicle := f.vehicleEpisode(endpoint, "bus-89", daysAgo(100), ptr(daysAgo(89)), daysAgo(95))

	f.run(configuredServers, retentionBatchSize)

	for _, c := range []struct {
		table, column string
		id            int64
		want          bool
	}{
		{"unmatched_stop_episode", "unmatched_stop_episode_id", expiredStop, false},
		{"unmatched_stop_episode", "unmatched_stop_episode_id", keptStop, true},
		{"unmatched_trip_episode", "unmatched_trip_episode_id", expiredTrip, false},
		{"unmatched_trip_episode", "unmatched_trip_episode_id", keptTrip, true},
		{"vehicle_anomaly_episode", "vehicle_anomaly_episode_id", expiredVehicle, false},
		{"vehicle_anomaly_episode", "vehicle_anomaly_episode_id", keptVehicle, true},
		{"vehicle_anomaly_episode_evidence", "vehicle_anomaly_episode_id", expiredVehicle, false},
		{"vehicle_anomaly_episode_evidence", "vehicle_anomaly_episode_id", keptVehicle, true},
	} {
		if got := f.exists(c.table, c.column, c.id); got != c.want {
			t.Errorf("%s %d exists = %v, want %v", c.table, c.id, got, c.want)
		}
	}
	// Only the kept episode's evidence row is left.
	if got := count(t, f.pool, "vehicle_position_evidence"); got != 1 {
		t.Errorf("vehicle_position_evidence rows = %d, want 1", got)
	}
}

func TestRetention_OpenConfiguredAfter90Days(t *testing.T) {
	f := newRetentionFixture(t)
	server := f.server(configuredBaseURL)
	agency := f.agency(server, "1")
	endpoint := f.endpoint(server, "https://configured.example.com/vehicles")

	expiredStop := f.stopEpisode(agency, "stop-91", daysAgo(120), nil, daysAgo(91))
	keptStop := f.stopEpisode(agency, "stop-89", daysAgo(120), nil, daysAgo(89))
	expiredTrip := f.tripEpisode(agency, "trip-91", daysAgo(120), nil, daysAgo(91))
	keptTrip := f.tripEpisode(agency, "trip-89", daysAgo(120), nil, daysAgo(89))
	// Without evidence, the opening response is the last observation.
	expiredNoEvidence := f.vehicleEpisode(endpoint, "bus-opened-91", daysAgo(91), nil)
	keptNoEvidence := f.vehicleEpisode(endpoint, "bus-opened-89", daysAgo(89), nil)
	// With evidence, the newest evidence's response is, however old the opening.
	expiredEvidence := f.vehicleEpisode(endpoint, "bus-seen-91", daysAgo(120), nil, daysAgo(100), daysAgo(91))
	keptEvidence := f.vehicleEpisode(endpoint, "bus-seen-89", daysAgo(120), nil, daysAgo(100), daysAgo(89))

	f.run(configuredServers, retentionBatchSize)

	for _, c := range []struct {
		name, table, column string
		id                  int64
		want                bool
	}{
		{"stop last reported 91 days ago", "unmatched_stop_episode", "unmatched_stop_episode_id", expiredStop, false},
		{"stop last reported 89 days ago", "unmatched_stop_episode", "unmatched_stop_episode_id", keptStop, true},
		{"trip last reported 91 days ago", "unmatched_trip_episode", "unmatched_trip_episode_id", expiredTrip, false},
		{"trip last reported 89 days ago", "unmatched_trip_episode", "unmatched_trip_episode_id", keptTrip, true},
		{"vehicle opened 91 days ago", "vehicle_anomaly_episode", "vehicle_anomaly_episode_id", expiredNoEvidence, false},
		{"vehicle opened 89 days ago", "vehicle_anomaly_episode", "vehicle_anomaly_episode_id", keptNoEvidence, true},
		{"vehicle last seen 91 days ago", "vehicle_anomaly_episode", "vehicle_anomaly_episode_id", expiredEvidence, false},
		{"vehicle last seen 89 days ago", "vehicle_anomaly_episode", "vehicle_anomaly_episode_id", keptEvidence, true},
	} {
		if got := f.exists(c.table, c.column, c.id); got != c.want {
			t.Errorf("%s: exists = %v, want %v", c.name, got, c.want)
		}
	}
}

// Recording closes a removed server's open episodes; until it does,
// retention leaves them alone however old they are.
func TestRetention_OpenUnconfiguredKept(t *testing.T) {
	f := newRetentionFixture(t)
	f.server(configuredBaseURL)
	removed := f.server(removedBaseURL)
	agency := f.agency(removed, "1")
	endpoint := f.endpoint(removed, "https://removed.example.com/vehicles")

	stop := f.stopEpisode(agency, "stop", daysAgo(400), nil, daysAgo(200))
	vehicle := f.vehicleEpisode(endpoint, "bus", daysAgo(400), nil, daysAgo(200))

	f.run(configuredServers, retentionBatchSize)

	if !f.exists("unmatched_stop_episode", "unmatched_stop_episode_id", stop) {
		t.Error("open stop episode of an unconfigured server was deleted")
	}
	if !f.exists("vehicle_anomaly_episode", "vehicle_anomaly_episode_id", vehicle) {
		t.Error("open vehicle episode of an unconfigured server was deleted")
	}
}

func TestRetention_Batches(t *testing.T) {
	f := newRetentionFixture(t)
	agency := f.agency(f.server(configuredBaseURL), "1")
	first := f.responseAgency(agency, daysAgo(100))
	closing := f.responseAgency(agency, daysAgo(91))
	f.exec(`INSERT INTO reported_stop (agency_id, oba_stop_id)
		SELECT $1, 'stop-' || g FROM generate_series(1, 2500) g`, agency)
	f.exec(`INSERT INTO unmatched_stop_episode
		(reported_stop_id, agency_id, first_response_agency_id, closing_response_agency_id, last_reported_at, close_reason)
		SELECT reported_stop_id, agency_id, $2, $3, $4, 'not_reported' FROM reported_stop WHERE agency_id = $1`,
		agency, first, closing, daysAgo(91))

	counts := f.run(configuredServers, 1000)

	if counts.batches != 3 {
		t.Errorf("batches = %d, want 3", counts.batches)
	}
	if got := counts.rows["unmatched_stop_episode"]; got != 2500 {
		t.Errorf("deleted unmatched_stop_episode = %d, want 2500", got)
	}
	if got := count(t, f.pool, "unmatched_stop_episode"); got != 0 {
		t.Errorf("unmatched_stop_episode rows left = %d, want 0", got)
	}
}

func (f *retentionFixture) staticVersion(serverID int64, publishedAt time.Time, serverScoped bool) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO gtfs_static_version (server_id, published_at, server_scoped)
		VALUES ($1, $2, $3) RETURNING gtfs_static_version_id`, serverID, publishedAt, serverScoped)
}

func (f *retentionFixture) boundingBox(versionID, serverID int64) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO bounding_box_version
		(gtfs_static_version_id, server_id, minimum_latitude, maximum_latitude, minimum_longitude, maximum_longitude)
		VALUES ($1, $2, 47, 48, -123, -122) RETURNING bounding_box_version_id`, versionID, serverID)
}

// stopMetadata links the stop episode to a new metadata row on the static
// version, assigned to the S2 cell.
func (f *retentionFixture) stopMetadata(episodeID, versionID int64, cellID string) int64 {
	f.t.Helper()
	f.exec(`INSERT INTO cluster_scheme (scheme_version, s2_level, station_grouping, description)
		VALUES ('test', 13, 'none', 'test') ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO s2_cell (scheme_version, cell_id, cell_level, center_latitude, center_longitude)
		VALUES ('test', $1, 13, 47.6, -122.3) ON CONFLICT DO NOTHING`, cellID)
	metadataID := f.id(`INSERT INTO stop_metadata_version (gtfs_static_version_id, agency_id, reported_stop_id, static_stop_found)
		SELECT $2, agency_id, reported_stop_id, FALSE FROM unmatched_stop_episode WHERE unmatched_stop_episode_id = $1
		RETURNING stop_metadata_version_id`, episodeID, versionID)
	f.exec(`INSERT INTO unmatched_stop_episode_metadata (unmatched_stop_episode_id, reported_stop_id, agency_id, stop_metadata_version_id)
		SELECT unmatched_stop_episode_id, reported_stop_id, agency_id, $2 FROM unmatched_stop_episode WHERE unmatched_stop_episode_id = $1`,
		episodeID, metadataID)
	f.exec(`INSERT INTO stop_cluster_assignment (stop_metadata_version_id, scheme_version, cell_id) VALUES ($1, 'test', $2)`,
		metadataID, cellID)
	return metadataID
}

func TestRetention_Unreferenced(t *testing.T) {
	f := newRetentionFixture(t)

	// A removed server whose only episodes expire: everything under it
	// except its onebusaway_server row goes.
	removed := f.server(removedBaseURL)
	removedAgency := f.agency(removed, "gone")
	removedVersion := f.staticVersion(removed, daysAgo(200), true)
	removedSource := f.id(`INSERT INTO static_gtfs_source (server_id, normalized_source_url)
		VALUES ($1, 'https://removed.example.com/gtfs.zip') RETURNING source_id`, removed)
	f.exec(`INSERT INTO gtfs_static_version_source (gtfs_static_version_id, source_id, source_content_sha256)
		VALUES ($1, $2, repeat('a', 64))`, removedVersion, removedSource)
	f.exec(`INSERT INTO gtfs_static_version_agency (gtfs_static_version_id, agency_id) VALUES ($1, $2)`, removedVersion, removedAgency)
	removedEpisode := f.stopEpisode(removedAgency, "gone-stop", daysAgo(150), ptr(daysAgo(120)), daysAgo(120))
	removedStop := f.id("SELECT reported_stop_id FROM unmatched_stop_episode WHERE unmatched_stop_episode_id = $1", removedEpisode)
	removedMetadata := f.stopMetadata(removedEpisode, removedVersion, "cell-gone")
	removedEndpoint := f.endpoint(removed, "https://removed.example.com/vehicles")
	removedVehicleEpisode := f.vehicleEpisode(removedEndpoint, "gone-bus", daysAgo(150), ptr(daysAgo(120)), daysAgo(130))
	removedVehicle := f.id("SELECT vehicle_entity_id FROM vehicle_anomaly_episode WHERE vehicle_anomaly_episode_id = $1", removedVehicleEpisode)

	// A configured server with one kept and one expired episode.
	configured := f.server(configuredBaseURL)
	agencyA := f.agency(configured, "A")
	agencyB := f.agency(configured, "B")
	configuredSource := f.id(`INSERT INTO static_gtfs_source (server_id, normalized_source_url)
		VALUES ($1, 'https://configured.example.com/server.zip') RETURNING source_id`, configured)
	agencySource := f.id(`INSERT INTO static_gtfs_source (server_id, normalized_source_url)
		VALUES ($1, 'https://configured.example.com/agency.zip') RETURNING source_id`, configured)
	// An old version with the same hash as the current one, on the same source.
	// It is not the newest and not the replaced bundle, so only the metadata
	// reference below keeps it.
	referencedVersion := f.staticVersion(configured, daysAgo(300), true)
	f.exec(`INSERT INTO gtfs_static_version_source (gtfs_static_version_id, source_id, source_content_sha256)
		VALUES ($1, $2, repeat('b', 64))`, referencedVersion, configuredSource)
	unreferencedVersion := f.staticVersion(configured, daysAgo(250), true)
	f.exec(`INSERT INTO gtfs_static_version_source (gtfs_static_version_id, source_id, source_content_sha256)
		VALUES ($1, $2, repeat('0', 64))`, unreferencedVersion, configuredSource)
	unreferencedBox := f.boundingBox(unreferencedVersion, configured)
	replacedVersion := f.staticVersion(configured, daysAgo(200), true)
	f.exec(`INSERT INTO gtfs_static_version_source (gtfs_static_version_id, source_id, source_content_sha256)
		VALUES ($1, $2, repeat('a', 64))`, replacedVersion, configuredSource)
	var agencyVersions []int64
	for i, age := range []int{220, 210, 20} {
		version := f.staticVersion(configured, daysAgo(age), false)
		f.exec(`INSERT INTO gtfs_static_version_agency (gtfs_static_version_id, agency_id) VALUES ($1, $2)`, version, agencyA)
		hashChar := string(rune('b' + i))
		f.exec(`INSERT INTO gtfs_static_version_source (gtfs_static_version_id, source_id, source_content_sha256)
			VALUES ($1, $2, repeat($3, 64))`, version, agencySource, hashChar)
		agencyVersions = append(agencyVersions, version)
	}
	currentVersion := f.staticVersion(configured, daysAgo(30), true)
	f.exec(`INSERT INTO gtfs_static_version_source (gtfs_static_version_id, source_id, source_content_sha256)
		VALUES ($1, $2, repeat('b', 64))`, currentVersion, configuredSource)
	currentBox := f.boundingBox(currentVersion, configured)

	kept := f.stopEpisode(agencyA, "kept-stop", daysAgo(100), ptr(daysAgo(10)), daysAgo(10))
	keptMetadata := f.stopMetadata(kept, referencedVersion, "cell-kept")
	expired := f.stopEpisode(agencyA, "expired-stop", daysAgo(150), ptr(daysAgo(120)), daysAgo(120))
	expiredMetadata := f.stopMetadata(expired, referencedVersion, "cell-expired")
	idleStop := f.id(`INSERT INTO reported_stop (agency_id, oba_stop_id) VALUES ($1, 'idle') RETURNING reported_stop_id`, agencyA)

	// The kept episode's opening response also carries agency B's row,
	// which nothing references. It must stay with its response.
	keptFirst := f.id("SELECT first_response_agency_id FROM unmatched_stop_episode WHERE unmatched_stop_episode_id = $1", kept)
	siblingRow := f.id(`INSERT INTO onebusaway_metrics_response_agency (response_id, agency_id, response_complete)
		SELECT response_id, $2, TRUE FROM onebusaway_metrics_response_agency WHERE response_agency_id = $1
		RETURNING response_agency_id`, keptFirst, agencyB)
	oldUnreferenced := f.responseAgency(agencyB, daysAgo(100))
	recentUnreferenced := f.responseAgency(agencyB, daysAgo(5))
	parentOf := func(responseAgencyID int64) int64 {
		return f.id("SELECT response_id FROM onebusaway_metrics_response_agency WHERE response_agency_id = $1", responseAgencyID)
	}
	siblingResponse, oldResponse, recentResponse := parentOf(siblingRow), parentOf(oldUnreferenced), parentOf(recentUnreferenced)

	counts := f.run(configuredServers, retentionBatchSize)

	for _, c := range []struct {
		name, table, column string
		id                  int64
		want                bool
	}{
		{"removed server row", "onebusaway_server", "server_id", removed, true},
		{"removed agency", "agency", "agency_id", removedAgency, false},
		{"removed reported stop", "reported_stop", "reported_stop_id", removedStop, false},
		{"removed metadata", "stop_metadata_version", "stop_metadata_version_id", removedMetadata, false},
		{"removed static version", "gtfs_static_version", "gtfs_static_version_id", removedVersion, false},
		{"removed static version's source link", "gtfs_static_version_source", "gtfs_static_version_id", removedVersion, false},
		{"removed static version's agency link", "gtfs_static_version_agency", "gtfs_static_version_id", removedVersion, false},
		{"removed static source", "static_gtfs_source", "source_id", removedSource, false},
		{"removed vehicle", "vehicle_entity", "vehicle_entity_id", removedVehicle, false},
		{"removed endpoint", "vehicle_position_endpoint", "endpoint_id", removedEndpoint, false},

		{"configured agency", "agency", "agency_id", agencyA, true},
		{"configured server's idle reported stop", "reported_stop", "reported_stop_id", idleStop, true},
		{"kept episode's metadata", "stop_metadata_version", "stop_metadata_version_id", keptMetadata, true},
		{"expired episode's metadata", "stop_metadata_version", "stop_metadata_version_id", expiredMetadata, false},
		{"expired episode's cluster assignment", "stop_cluster_assignment", "stop_metadata_version_id", expiredMetadata, false},
		{"version referenced by metadata", "gtfs_static_version", "gtfs_static_version_id", referencedVersion, true},
		{"unreferenced older version", "gtfs_static_version", "gtfs_static_version_id", unreferencedVersion, false},
		{"unreferenced older version's box", "bounding_box_version", "bounding_box_version_id", unreferencedBox, false},
		{"version the current one replaced", "gtfs_static_version", "gtfs_static_version_id", replacedVersion, true},
		{"current version", "gtfs_static_version", "gtfs_static_version_id", currentVersion, true},
		{"unreferenced older agency version", "gtfs_static_version", "gtfs_static_version_id", agencyVersions[0], false},
		{"agency version the current one replaced", "gtfs_static_version", "gtfs_static_version_id", agencyVersions[1], true},
		{"current agency version", "gtfs_static_version", "gtfs_static_version_id", agencyVersions[2], true},
		{"current version's box", "bounding_box_version", "bounding_box_version_id", currentBox, true},

		{"referenced response's sibling agency row", "onebusaway_metrics_response_agency", "response_agency_id", siblingRow, true},
		{"old unreferenced response", "onebusaway_metrics_response_agency", "response_agency_id", oldUnreferenced, false},
		{"recent unreferenced response", "onebusaway_metrics_response_agency", "response_agency_id", recentUnreferenced, true},
		{"referenced response", "onebusaway_metrics_response", "response_id", siblingResponse, true},
		{"old unreferenced response's parent", "onebusaway_metrics_response", "response_id", oldResponse, false},
		{"recent unreferenced response's parent", "onebusaway_metrics_response", "response_id", recentResponse, true},
	} {
		if got := f.exists(c.table, c.column, c.id); got != c.want {
			t.Errorf("%s: exists = %v, want %v", c.name, got, c.want)
		}
	}

	var cells []string
	rows, err := f.pool.Query(context.Background(), "SELECT cell_id FROM s2_cell ORDER BY cell_id")
	if err != nil {
		t.Fatalf("list s2 cells: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cell string
		if err := rows.Scan(&cell); err != nil {
			t.Fatalf("scan s2 cell: %v", err)
		}
		cells = append(cells, cell)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list s2 cells: %v", err)
	}
	if len(cells) != 1 || cells[0] != "cell-kept" {
		t.Errorf("s2 cells left = %v, want [cell-kept]", cells)
	}
	if got := count(t, f.pool, "vehicle_position_response"); got != 0 {
		t.Errorf("vehicle_position_response rows left = %d, want 0", got)
	}
	if counts.rows["s2_cell"] != 2 {
		t.Errorf("counted s2_cell deletions = %d, want 2", counts.rows["s2_cell"])
	}
}

func TestRetentionRoutine_NoDatabase(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test", nil)
	done := make(chan struct{})
	go func() {
		h.RetentionRoutine(context.Background(), func() []models.ObaServer { return configuredServers })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RetentionRoutine did not return without a database")
	}
}

// syncBuffer is a bytes.Buffer safe to read while a goroutine logs to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRetentionRoutine_RunsAtStartupUntilCancelled(t *testing.T) {
	pool := newMigratedPool(t)
	f := &retentionFixture{t: t, pool: pool}
	agency := f.agency(f.server(configuredBaseURL), "1")
	// Expired whatever the real clock reads.
	expired := f.stopEpisode(agency, "stop", time.Unix(0, 0), ptr(time.Unix(1, 0)), time.Unix(1, 0))

	var logs syncBuffer
	h := NewHistoryService(pool, slog.New(slog.NewTextHandler(&logs, nil)), "test", configuredServers)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		// The interval is far longer than the test, so only the startup run
		// can finish.
		h.retentionRoutine(ctx, func() []models.ObaServer { return configuredServers }, time.Hour)
		close(done)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "Investigation history retention finished") {
		if time.Now().After(deadline) {
			t.Fatalf("startup run did not finish; logs:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if f.exists("unmatched_stop_episode", "unmatched_stop_episode_id", expired) {
		t.Error("startup run did not delete the expired episode")
	}
	if !strings.Contains(logs.String(), "unmatched_stop_episode=1") {
		t.Errorf("retention log missing per-table counts:\n%s", logs.String())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RetentionRoutine did not stop when its context was cancelled")
	}
}

func TestRetentionRoutine_SkipsWithoutServers(t *testing.T) {
	f := newRetentionFixture(t)
	agency := f.agency(f.server(configuredBaseURL), "1")
	expired := f.stopEpisode(agency, "stop", time.Unix(0, 0), ptr(time.Unix(1, 0)), time.Unix(1, 0))
	current := f.staticVersion(f.id("SELECT server_id FROM agency WHERE agency_id = $1", agency), time.Unix(0, 0), true)

	var logs syncBuffer
	h := NewHistoryService(f.pool, slog.New(slog.NewTextHandler(&logs, nil)), "test", nil)
	h.retain(context.Background(), nil)

	if !f.exists("unmatched_stop_episode", "unmatched_stop_episode_id", expired) {
		t.Error("retention ran without configured servers")
	}
	if !f.exists("gtfs_static_version", "gtfs_static_version_id", current) {
		t.Error("retention deleted a static version without configured servers")
	}
	if !strings.Contains(logs.String(), "retention skipped: no configured servers") {
		t.Errorf("skip not logged:\n%s", logs.String())
	}
}

// publishingDB commits a new static version, once, right after the static
// step reads its keep list and before it deletes against it.
type publishingDB struct {
	*pgxpool.Pool
	publish func()
	once    sync.Once
}

func (d *publishingDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.Pool.Begin(ctx)
	return &publishingTx{Tx: tx, db: d}, err
}

func (d *publishingDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := d.Pool.BeginTx(ctx, opts)
	return &publishingTx{Tx: tx, db: d}, err
}

type publishingTx struct {
	pgx.Tx
	db *publishingDB
}

func (tx *publishingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := tx.Tx.Query(ctx, sql, args...)
	if strings.Contains(sql, "ListNewestServerScopedGTFSStaticVersions") {
		tx.db.once.Do(tx.db.publish)
	}
	return rows, err
}

func TestRetention_StaticVersionPublishedDuringCleanup(t *testing.T) {
	f := newRetentionFixture(t)
	server := f.server(configuredBaseURL)
	f.staticVersion(server, daysAgo(30), true)

	var published, publishedBox int64
	db := &publishingDB{Pool: f.pool}
	db.publish = func() {
		published = f.staticVersion(server, daysAgo(1), true)
		publishedBox = f.boundingBox(published, server)
	}
	if _, err := runRetention(context.Background(), db, newRetentionWindow(retentionNow, configuredServers, retentionBatchSize, defaultRetentionPeriod)); err != nil {
		t.Fatalf("runRetention: %v", err)
	}

	if published == 0 {
		t.Fatal("the static step never read its keep list")
	}
	if !f.exists("gtfs_static_version", "gtfs_static_version_id", published) {
		t.Error("a static version published during cleanup was deleted")
	}
	if !f.exists("bounding_box_version", "bounding_box_version_id", publishedBox) {
		t.Error("the bounding box of a static version published during cleanup was deleted")
	}
}

func TestRetention_StaticVersionPublishedAfterRunStartKept(t *testing.T) {
	f := newRetentionFixture(t)
	// Server not in configuredServers:
	newServer := f.server("https://added-mid-run.example.com")
	// Published at or after retentionNow (window.startedAt):
	newVersion := f.staticVersion(newServer, retentionNow.Add(5*time.Second), true)
	newBox := f.boundingBox(newVersion, newServer)

	// Old version published before run start on unconfigured server:
	oldServer := f.server("https://unconfigured-old.example.com")
	oldVersion := f.staticVersion(oldServer, retentionNow.Add(-10*time.Minute), true)
	oldBox := f.boundingBox(oldVersion, oldServer)

	f.run(configuredServers, retentionBatchSize)

	if !f.exists("gtfs_static_version", "gtfs_static_version_id", newVersion) {
		t.Errorf("static version %d published after run start was deleted; want kept", newVersion)
	}
	if !f.exists("bounding_box_version", "bounding_box_version_id", newBox) {
		t.Errorf("bounding box version %d published after run start was deleted; want kept", newBox)
	}
	if f.exists("gtfs_static_version", "gtfs_static_version_id", oldVersion) {
		t.Errorf("old unconfigured static version %d was kept; want deleted", oldVersion)
	}
	if f.exists("bounding_box_version", "bounding_box_version_id", oldBox) {
		t.Errorf("old unconfigured bounding box version %d was kept; want deleted", oldBox)
	}
}

func TestRetention_InvalidatesInMemoryOpenEpisodes(t *testing.T) {
	f := newRetentionFixture(t)
	server := f.server(configuredBaseURL)
	agency := f.agency(server, "1")
	endpoint := f.endpoint(server, "https://configured.example.com/vehicles")

	expiredStop := f.stopEpisode(agency, "stop-91", daysAgo(120), nil, daysAgo(91))
	keptStop := f.stopEpisode(agency, "stop-89", daysAgo(120), nil, daysAgo(89))

	expiredVehicle := f.vehicleEpisode(endpoint, "bus-91", daysAgo(91), nil)
	keptVehicle := f.vehicleEpisode(endpoint, "bus-89", daysAgo(89), nil)

	stops := newOpenEpisodes()
	stopEntry := stops.forServer(configuredBaseURL, models.ObaServer{ObaBaseURL: configuredBaseURL})
	stopEntry.open[stopKey("1", "stop-91")] = &openEpisode{episodeID: expiredStop}
	stopEntry.open[stopKey("1", "stop-89")] = &openEpisode{episodeID: keptStop}

	vehicles := newOpenVehicleEpisodes()
	vehicleEntry := vehicles.forServer(configuredBaseURL, models.ObaServer{ObaBaseURL: configuredBaseURL})
	vehicleEntry.open[vehicleEpisodeKey{vehicleID: "bus-91", anomaly: anomalyStaleSourceTimestamp}] = &openVehicleEpisode{episodeID: expiredVehicle}
	vehicleEntry.open[vehicleEpisodeKey{vehicleID: "bus-89", anomaly: anomalyStaleSourceTimestamp}] = &openVehicleEpisode{episodeID: keptVehicle}

	window := newRetentionWindow(retentionNow, configuredServers, retentionBatchSize, defaultRetentionPeriod)
	window.onDeleteStops = stops.dropStopEpisodes
	window.onDeleteVehicles = vehicles.dropEpisodes

	if _, err := runRetention(context.Background(), f.pool, window); err != nil {
		t.Fatalf("runRetention: %v", err)
	}

	if _, found := stopEntry.open[stopKey("1", "stop-91")]; found {
		t.Errorf("expired stop episode %d still in cache; want dropped", expiredStop)
	}
	if _, found := stopEntry.open[stopKey("1", "stop-89")]; !found {
		t.Errorf("kept stop episode %d missing from cache; want kept", keptStop)
	}
	if _, found := vehicleEntry.open[vehicleEpisodeKey{vehicleID: "bus-91", anomaly: anomalyStaleSourceTimestamp}]; found {
		t.Errorf("expired vehicle episode %d still in cache; want dropped", expiredVehicle)
	}
	if _, found := vehicleEntry.open[vehicleEpisodeKey{vehicleID: "bus-89", anomaly: anomalyStaleSourceTimestamp}]; !found {
		t.Errorf("kept vehicle episode %d missing from cache; want kept", keptVehicle)
	}
}

func TestDropEpisodes_NilAndEmptyEdgeCases(t *testing.T) {
	// Exercise nil receivers and empty slices to cover defensive guards.
	var nilStops *openEpisodes
	nilStops.dropStopEpisodes([]int64{1})
	nilStops.dropStopEpisodes(nil)

	stops := newOpenEpisodes()
	stops.dropStopEpisodes(nil)
	stops.dropStopEpisodes([]int64{})
	// Drop against empty servers map:
	stops.dropStopEpisodes([]int64{999})

	var nilVehicles *openVehicleEpisodes
	nilVehicles.dropEpisodes([]int64{1})
	nilVehicles.dropEpisodes(nil)

	vehicles := newOpenVehicleEpisodes()
	vehicles.dropEpisodes(nil)
	vehicles.dropEpisodes([]int64{})
	// Drop against empty entries map:
	vehicles.dropEpisodes([]int64{999})
	if entries := vehicles.all(); len(entries) != 0 {
		t.Errorf("empty vehicles all() returned %d entries; want 0", len(entries))
	}
}

func TestRetention_ReReadsConfiguredServersBeforeStaticStep(t *testing.T) {
	f := newRetentionFixture(t)
	reAddedURL := "https://readded.example.com"
	reAddedServer := f.server(reAddedURL)
	// Version has an old published_at (before retentionNow / window.startedAt),
	// simulating a re-added server whose content hash reused an older version.
	reusedVersion := f.staticVersion(reAddedServer, daysAgo(30), true)
	reusedBox := f.boundingBox(reusedVersion, reAddedServer)

	window := newRetentionWindow(retentionNow, configuredServers, retentionBatchSize, defaultRetentionPeriod)
	window.refreshConfigured = func() []string {
		return configuredServerURLs([]models.ObaServer{
			{ServerName: "configured", ObaBaseURL: configuredBaseURL},
			{ServerName: "readded", ObaBaseURL: reAddedURL},
		})
	}

	if _, err := runRetention(context.Background(), f.pool, window); err != nil {
		t.Fatalf("runRetention: %v", err)
	}

	if !f.exists("gtfs_static_version", "gtfs_static_version_id", reusedVersion) {
		t.Errorf("static version %d for server re-added mid-run was deleted; want kept", reusedVersion)
	}
	if !f.exists("bounding_box_version", "bounding_box_version_id", reusedBox) {
		t.Errorf("bounding box %d for server re-added mid-run was deleted; want kept", reusedBox)
	}
}

func TestRetention_KeepsNewestDistinctHashVersionForReplacedLookup(t *testing.T) {
	f := newRetentionFixture(t)
	srv := f.server(configuredBaseURL)
	src1URL := "https://configured.example.com/gtfs.zip"
	src2URL := "https://configured.example.com/gtfs-v2.zip"
	src1 := f.id(`INSERT INTO static_gtfs_source (server_id, normalized_source_url)
		VALUES ($1, $2) RETURNING source_id`, srv, src1URL)
	src2 := f.id(`INSERT INTO static_gtfs_source (server_id, normalized_source_url)
		VALUES ($1, $2) RETURNING source_id`, srv, src2URL)

	addVersion := func(sourceID int64, days int, hashChar string) int64 {
		v := f.staticVersion(srv, daysAgo(days), true)
		f.exec(`INSERT INTO gtfs_static_version_source (gtfs_static_version_id, source_id, source_content_sha256)
			VALUES ($1, $2, repeat($3, 64))`, v, sourceID, hashChar)
		return v
	}

	vOlder := addVersion(src1, 120, "0")
	vReplaced := addVersion(src1, 90, "a")
	vDupHash := addVersion(src1, 60, "b")
	vCurrent := addVersion(src1, 30, "b")

	vSrc2Replaced := addVersion(src2, 40, "c")
	vSrc2Current := addVersion(src2, 10, "d")

	f.run(configuredServers, retentionBatchSize)

	for _, id := range []int64{vCurrent, vReplaced, vSrc2Current, vSrc2Replaced} {
		if !f.exists("gtfs_static_version", "gtfs_static_version_id", id) {
			t.Errorf("version %d was deleted; want kept", id)
		}
	}
	for _, id := range []int64{vDupHash, vOlder} {
		if f.exists("gtfs_static_version", "gtfs_static_version_id", id) {
			t.Errorf("version %d was kept; want deleted", id)
		}
	}

	h := NewHistoryService(f.pool, discardLogger(), "test-build", nil)
	if got := h.ReplacedStaticHash(context.Background(), models.ObaServer{
		ServerName:      "configured",
		ObaBaseURL:      configuredBaseURL,
		GtfsStaticFeeds: []string{src1URL},
	}, strings.Repeat("b", 64)); got != strings.Repeat("a", 64) {
		t.Errorf("src1 ReplacedStaticHash = %q, want %q", got, strings.Repeat("a", 64))
	}
	if got := h.ReplacedStaticHash(context.Background(), models.ObaServer{
		ServerName:      "configured",
		ObaBaseURL:      configuredBaseURL,
		GtfsStaticFeeds: []string{src2URL},
	}, strings.Repeat("d", 64)); got != strings.Repeat("c", 64) {
		t.Errorf("src2 ReplacedStaticHash = %q, want %q", got, strings.Repeat("c", 64))
	}
}

// A feed URL change with unchanged content reuses the static version and adds
// the new source URL to it. Later publications can have the same source hash
// but different agency coverage; retention must still preserve the version
// with the distinct hash so ReplacedStaticHash can find it after a restart.
func TestRetention_PreservesReplacedHashAfterFeedURLAndCoverageChanges(t *testing.T) {
	f := newRetentionFixture(t)
	f.server(configuredBaseURL)
	h := NewHistoryService(f.pool, discardLogger(), "test-build", configuredServers)

	feedURLA := "https://configured.example.com/gtfs-a.zip"
	feedURLB := "https://configured.example.com/gtfs-b.zip"
	publish := func(feedURL, content string, publishedAt time.Time, agencyIDs ...string) int64 {
		server := models.ObaServer{
			ServerName:      "configured",
			ObaBaseURL:      configuredBaseURL,
			GtfsStaticFeeds: []string{feedURL},
		}
		agencies := make([]gtfs.StaticPublishedAgency, 0, len(agencyIDs))
		for _, id := range agencyIDs {
			agencies = append(agencies, gtfs.StaticPublishedAgency{
				AgencyID:   id,
				AgencyName: "Agency " + id,
			})
		}
		h.StaticVersionObserver()(gtfs.StaticVersionPublication{
			Server:      server,
			PublishedAt: publishedAt,
			Feeds:       []gtfs.StaticFeedContent{{URL: feedURL, ContentSHA256: hashOf(content)}},
			Agencies:    agencies,
		})
		versionID, ok := h.CurrentStaticVersion(server.ServerKey())
		if !ok {
			t.Fatalf("publication for %s did not produce a current static version", feedURL)
		}
		return versionID
	}

	original := publish(feedURLA, "feed-v0", daysAgo(90), "A")
	reused := publish(feedURLB, "feed-v0", daysAgo(80), "A")
	if reused != original {
		t.Fatalf("same content from a new feed URL created version %d; want reused version %d", reused, original)
	}

	// The content changes, then agency coverage changes without another
	// content change. The newest version therefore has the same hash as the
	// immediately preceding version, while the replaced bundle is original.
	duplicateHash := publish(feedURLB, "feed-v1", daysAgo(60), "A")
	current := publish(feedURLB, "feed-v1", daysAgo(30), "A", "B")
	if duplicateHash == original || current == duplicateHash || current == original {
		t.Fatalf("publications did not create three distinct versions: original=%d duplicateHash=%d current=%d", original, duplicateHash, current)
	}

	f.run(configuredServers, retentionBatchSize)

	if !f.exists("gtfs_static_version", "gtfs_static_version_id", original) {
		t.Errorf("replaced static version %d was deleted", original)
	}
	if f.exists("gtfs_static_version", "gtfs_static_version_id", duplicateHash) {
		t.Errorf("intermediate duplicate-hash version %d was retained; want deleted", duplicateHash)
	}
	if !f.exists("gtfs_static_version", "gtfs_static_version_id", current) {
		t.Errorf("current static version %d was deleted", current)
	}
	var linkedSources int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT count(*)
		FROM gtfs_static_version_source vs
		JOIN static_gtfs_source s ON s.source_id = vs.source_id
		WHERE vs.gtfs_static_version_id = $1
		  AND s.normalized_source_url = ANY($2::text[])`,
		original, []string{feedURLA, feedURLB}).Scan(&linkedSources); err != nil {
		t.Fatalf("count retained source links: %v", err)
	}
	if linkedSources != 2 {
		t.Errorf("reused version has %d source links after retention, want both feed URLs", linkedSources)
	}

	server := models.ObaServer{
		ServerName:      "configured",
		ObaBaseURL:      configuredBaseURL,
		GtfsStaticFeeds: []string{feedURLB},
	}
	if got, want := h.ReplacedStaticHash(context.Background(), server, hashOf("feed-v1")), hashOf("feed-v0"); got != want {
		t.Errorf("ReplacedStaticHash after retention = %q, want %q", got, want)
	}
}
