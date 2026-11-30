package history

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db/dbtest"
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
	counts, err := runRetention(context.Background(), f.pool, newRetentionWindow(retentionNow, servers, batchSize))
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

func TestRetention_OpenConfiguredKept(t *testing.T) {
	f := newRetentionFixture(t)
	server := f.server(configuredBaseURL)
	agency := f.agency(server, "1")
	endpoint := f.endpoint(server, "https://configured.example.com/vehicles")

	stop := f.stopEpisode(agency, "stop", daysAgo(400), nil, daysAgo(200))
	vehicle := f.vehicleEpisode(endpoint, "bus", daysAgo(400), nil, daysAgo(200))

	f.run(configuredServers, retentionBatchSize)

	if !f.exists("unmatched_stop_episode", "unmatched_stop_episode_id", stop) {
		t.Error("open stop episode of a configured server was deleted")
	}
	if !f.exists("vehicle_anomaly_episode", "vehicle_anomaly_episode_id", vehicle) {
		t.Error("open vehicle episode of a configured server was deleted")
	}
}

func TestRetention_OpenRemovedServer(t *testing.T) {
	f := newRetentionFixture(t)
	f.server(configuredBaseURL)
	removed := f.server(removedBaseURL)
	agency := f.agency(removed, "1")
	endpoint := f.endpoint(removed, "https://removed.example.com/vehicles")

	expiredStop := f.stopEpisode(agency, "stop-91", daysAgo(120), nil, daysAgo(91))
	keptStop := f.stopEpisode(agency, "stop-89", daysAgo(120), nil, daysAgo(89))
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
