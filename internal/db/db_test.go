package db_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db"
	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/db/dbtest"
)

// expectedTables is every table the migrations create, excluding goose's own
// version table. It must match docs/historical-investigation-schema.md.
var expectedTables = []string{
	"agency",
	"bounding_box_version",
	"cluster_scheme",
	"gtfs_static_version",
	"gtfs_static_version_agency",
	"gtfs_static_version_source",
	"onebusaway_metrics_response",
	"onebusaway_metrics_response_agency",
	"onebusaway_server",
	"reported_stop",
	"reported_trip",
	"s2_cell",
	"static_gtfs_source",
	"stop_cluster_assignment",
	"stop_metadata_version",
	"trip_metadata_version",
	"unmatched_stop_episode",
	"unmatched_stop_episode_metadata",
	"unmatched_trip_episode",
	"unmatched_trip_episode_metadata",
	"vehicle_anomaly_episode",
	"vehicle_anomaly_episode_evidence",
	"vehicle_anomaly_rule_version",
	"vehicle_anomaly_type",
	"vehicle_entity",
	"vehicle_position_endpoint",
	"vehicle_position_evidence",
	"vehicle_position_response",
}

// expectedViews is every view the migrations create. It must match the
// "Views for the investigation API" section of the schema document.
var expectedViews = []string{
	"unmatched_stop_episode_view",
	"unmatched_trip_episode_view",
	"vehicle_anomaly_episode_view",
}

// PostgreSQL error codes the constraint tests expect.
const (
	codeForeignKeyViolation = "23503"
	codeUniqueViolation     = "23505"
	codeCheckViolation      = "23514"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestMigrationsAreEmbedded(t *testing.T) {
	entries, err := fs.ReadDir(db.Migrations(), ".")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no migrations embedded")
	}
	if got := entries[0].Name(); got != "00001_create_investigation_schema.sql" {
		t.Fatalf("first migration = %q, want 00001_create_investigation_schema.sql", got)
	}
}

func TestOpenRejectsInvalidURL(t *testing.T) {
	_, err := db.Open(context.Background(), "postgres://user:pass@host:notaport/db", discardLogger())
	if err == nil {
		t.Fatal("Open succeeded with an invalid URL")
	}
}

// The error from a failed connection is logged and sent to Sentry, so it must
// not contain the password from the URL.
func TestOpenErrorDoesNotLeakPassword(t *testing.T) {
	const password = "s3cret-do-not-log"
	url := fmt.Sprintf("postgres://watchdog:%s@127.0.0.1:1/watchdog?connect_timeout=1", password)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := db.Open(ctx, url, discardLogger())
	if err == nil {
		t.Fatal("Open succeeded against a closed port")
	}
	if strings.Contains(err.Error(), password) {
		t.Fatalf("error contains the password: %v", err)
	}
}

// listNames runs a query that returns one text column and collects the values.
func listNames(t *testing.T, pool *pgxpool.Pool, query string, args ...any) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan name: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return names
}

// listTables returns the base tables in the test schema. information_schema
// also lists views, so they are excluded here and checked by listViews.
func listTables(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	return listNames(t, pool, `
		SELECT table_name FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'
		  AND table_name <> 'goose_db_version'
		ORDER BY table_name`)
}

func listViews(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	return listNames(t, pool, `
		SELECT table_name FROM information_schema.views
		WHERE table_schema = current_schema()
		ORDER BY table_name`)
}

func expectNames(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s:\n got  %v\n want %v", what, got, want)
	}
}

func TestMigrateCreatesSchema(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)

	expectNames(t, "tables after migrating", listTables(t, pool), expectedTables)
	expectNames(t, "views after migrating", listViews(t, pool), expectedViews)

	var anomalyCodes []string
	rows, err := pool.Query(context.Background(), "SELECT anomaly_code FROM vehicle_anomaly_type ORDER BY anomaly_code")
	if err != nil {
		t.Fatalf("query anomaly types: %v", err)
	}
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			t.Fatalf("scan anomaly code: %v", err)
		}
		anomalyCodes = append(anomalyCodes, code)
	}
	rows.Close()
	want := "invalid_coordinate,invalid_timestamp,stale_source_timestamp,stopped_out_of_bounds"
	if got := strings.Join(anomalyCodes, ","); got != want {
		t.Fatalf("seeded anomaly types = %s, want %s", got, want)
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	if err := db.Migrate(context.Background(), pool, discardLogger()); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

func TestMigrationsRollBackAndReapply(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()

	provider, err := db.NewProvider(pool)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer provider.Close()

	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if got := listTables(t, pool); len(got) != 0 {
		t.Fatalf("tables left after migrating down: %v", got)
	}
	if got := listViews(t, pool); len(got) != 0 {
		t.Fatalf("views left after migrating down: %v", got)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	expectNames(t, "tables after re-applying", listTables(t, pool), expectedTables)
	expectNames(t, "views after re-applying", listViews(t, pool), expectedViews)
	expectNames(t, "API indexes after re-applying", listAPIIndexes(t, pool), expectedAPIIndexes)
}

// Migrations 00004 and 00008 restore the old close-reason constraints on
// their down steps, so they first map the disappearance reasons back to
// 'not_reported'; without the mapping the rollback would fail on any episode
// closed with one.
func TestMigrateDownMapsDisappearanceCloseReasons(t *testing.T) {
	u := newUnmatchedFixture(t)
	ctx := context.Background()
	closed := u.response(u.agency, true)
	expectOK(t, u.exec(insertStopEpisode, u.stop, u.agency, closed, closed, "agency_removed"))
	expectOK(t, u.exec(insertTripEpisode, u.trip, u.agency, closed, closed, "agency_unlisted"))

	provider, err := db.NewProvider(u.pool)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer provider.Close()

	if _, err := provider.DownTo(ctx, 3); err != nil {
		t.Fatalf("migrate down over a disappearance-closed episode: %v", err)
	}
	for _, table := range []string{"unmatched_stop_episode", "unmatched_trip_episode"} {
		var reason string
		if err := u.pool.QueryRow(ctx, "SELECT close_reason FROM "+table).Scan(&reason); err != nil {
			t.Fatal(err)
		}
		if reason != "not_reported" {
			t.Errorf("%s close_reason after downgrade = %q, want not_reported", table, reason)
		}
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
}

// Migration 00009 fills last_reported_at for the episodes it finds: with the
// newest evidence's time, or the opening response's without evidence.
func TestMigrateFillsVehicleLastReported(t *testing.T) {
	v := newVehicleFixture(t)
	ctx := context.Background()
	provider, err := db.NewProvider(v.pool)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer provider.Close()
	if _, err := provider.DownTo(ctx, 8); err != nil {
		t.Fatalf("migrate down: %v", err)
	}

	openedAt := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	episode := func(vehicleID string) int64 {
		vehicle := v.id("INSERT INTO vehicle_entity (endpoint_id, external_vehicle_id) VALUES ($1, $2) RETURNING vehicle_entity_id", v.endpointA, vehicleID)
		return v.id(`INSERT INTO vehicle_anomaly_episode (vehicle_entity_id, anomaly_type_id, rule_version_id, opening_response_id)
			VALUES ($1, $2, $3, $4) RETURNING vehicle_anomaly_episode_id`, vehicle, v.anomalyType, v.rule, v.response(v.endpointA, openedAt))
	}
	withoutEvidence := episode("no-evidence")
	withEvidence := episode("evidence")
	for hours, role := range map[int]string{0: "opening", 5: "meaningful_change", 2: "meaningful_change"} {
		evidence := v.id(`INSERT INTO vehicle_position_evidence (vehicle_position_response_id, position_valid)
			VALUES ($1, true) RETURNING vehicle_position_evidence_id`, v.response(v.endpointA, openedAt.Add(time.Duration(hours)*time.Hour)))
		expectOK(t, v.exec(`INSERT INTO vehicle_anomaly_episode_evidence
			(vehicle_anomaly_episode_id, vehicle_position_evidence_id, evidence_role) VALUES ($1, $2, $3)`, withEvidence, evidence, role))
	}

	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	for id, want := range map[int64]time.Time{withoutEvidence: openedAt, withEvidence: openedAt.Add(5 * time.Hour)} {
		var got time.Time
		if err := v.pool.QueryRow(ctx, "SELECT last_reported_at FROM vehicle_anomaly_episode WHERE vehicle_anomaly_episode_id = $1", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if !got.Equal(want) {
			t.Errorf("episode %d last_reported_at = %v, want %v", id, got, want)
		}
	}
}

// expectedAPIIndexes are the list-endpoint indexes migration 00002 adds.
var expectedAPIIndexes = []string{
	"unmatched_stop_episode_agency_id_desc",
	"unmatched_trip_episode_agency_id_desc",
	"vehicle_anomaly_episode_type_id_desc",
	"vehicle_position_evidence_agency_response",
}

func listAPIIndexes(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	return listNames(t, pool, `
		SELECT indexname FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname = ANY($1)
		ORDER BY indexname`, expectedAPIIndexes)
}

func TestMigrateCreatesAPIIndexes(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	expectNames(t, "API indexes after migrating", listAPIIndexes(t, pool), expectedAPIIndexes)
}

func TestGeneratedQueriesMatchSchema(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()

	const url = "https://api.example.com"
	if _, err := pool.Exec(ctx,
		"INSERT INTO onebusaway_server (normalized_base_url, display_name) VALUES ($1, 'Example')", url); err != nil {
		t.Fatalf("insert server: %v", err)
	}

	server, err := dbgen.New(pool).GetOneBusAwayServerByURL(ctx, url)
	if err != nil {
		t.Fatalf("GetOneBusAwayServerByURL: %v", err)
	}
	if server.DisplayName != "Example" || server.CreatedAt.IsZero() {
		t.Fatalf("unexpected server row: %+v", server)
	}
}

// fixture inserts rows through SQL with RETURNING and remembers IDs, so the
// constraint tests can stay short.
type fixture struct {
	t    *testing.T
	pool *pgxpool.Pool
}

func (f fixture) id(query string, args ...any) int64 {
	f.t.Helper()
	return dbtest.ID(f.t, f.pool, query, args...)
}

func (f fixture) exec(query string, args ...any) error {
	return dbtest.Exec(f.pool, query, args...)
}

func expectCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("got error %v, want PostgreSQL error %s", err, code)
	}
	if pgErr.Code != code {
		t.Fatalf("got PostgreSQL error %s (%s), want %s", pgErr.Code, pgErr.Message, code)
	}
}

func expectOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestReportedStopIsScopedToAgency(t *testing.T) {
	f := fixture{t, dbtest.NewMigratedPool(t)}
	server := f.id("INSERT INTO onebusaway_server (normalized_base_url, display_name) VALUES ('u', 'n') RETURNING server_id")
	agencyA := f.id("INSERT INTO agency (server_id, external_agency_id) VALUES ($1, 'A') RETURNING agency_id", server)
	agencyB := f.id("INSERT INTO agency (server_id, external_agency_id) VALUES ($1, 'B') RETURNING agency_id", server)

	insert := "INSERT INTO reported_stop (agency_id, oba_stop_id) VALUES ($1, '123')"
	expectOK(t, f.exec(insert, agencyA))
	expectOK(t, f.exec(insert, agencyB))
	expectCode(t, f.exec(insert, agencyA), codeUniqueViolation)
}

// unmatchedFixture is one agency with a reported stop and a reported trip,
// plus helpers to add OBA responses for it.
type unmatchedFixture struct {
	fixture
	agency, otherAgency, stop, trip int64
}

func newUnmatchedFixture(t *testing.T) unmatchedFixture {
	f := fixture{t, dbtest.NewMigratedPool(t)}
	server := f.id("INSERT INTO onebusaway_server (normalized_base_url, display_name) VALUES ('u', 'n') RETURNING server_id")
	agency := f.id("INSERT INTO agency (server_id, external_agency_id) VALUES ($1, 'A') RETURNING agency_id", server)
	other := f.id("INSERT INTO agency (server_id, external_agency_id) VALUES ($1, 'B') RETURNING agency_id", server)
	stop := f.id("INSERT INTO reported_stop (agency_id, oba_stop_id) VALUES ($1, '123') RETURNING reported_stop_id", agency)
	trip := f.id("INSERT INTO reported_trip (agency_id, oba_trip_id) VALUES ($1, 't1') RETURNING reported_trip_id", agency)
	return unmatchedFixture{f, agency, other, stop, trip}
}

func (u unmatchedFixture) response(agency int64, complete bool) int64 {
	response := u.id(`INSERT INTO onebusaway_metrics_response (server_id, observed_at)
		SELECT server_id, now() FROM agency WHERE agency_id = $1 RETURNING response_id`, agency)
	return u.id(`INSERT INTO onebusaway_metrics_response_agency (response_id, agency_id, response_complete)
		VALUES ($1, $2, $3) RETURNING response_agency_id`, response, agency, complete)
}

const insertStopEpisode = `INSERT INTO unmatched_stop_episode
	(reported_stop_id, agency_id, first_response_agency_id, closing_response_agency_id, last_reported_at, close_reason)
	VALUES ($1, $2, $3, $4, now(), $5)`

const insertTripEpisode = `INSERT INTO unmatched_trip_episode
	(reported_trip_id, agency_id, first_response_agency_id, closing_response_agency_id, last_reported_at, close_reason)
	VALUES ($1, $2, $3, $4, now(), $5)`

func TestUnmatchedEpisodeOpensOnlyFromCompleteResponse(t *testing.T) {
	u := newUnmatchedFixture(t)
	incomplete := u.response(u.agency, false)
	expectCode(t, u.exec(insertStopEpisode, u.stop, u.agency, incomplete, nil, nil), codeCheckViolation)

	complete := u.response(u.agency, true)
	expectOK(t, u.exec(insertStopEpisode, u.stop, u.agency, complete, nil, nil))
}

func TestUnmatchedEpisodeAllowsOneOpenEpisodePerStop(t *testing.T) {
	u := newUnmatchedFixture(t)
	first := u.response(u.agency, true)
	expectOK(t, u.exec(insertStopEpisode, u.stop, u.agency, first, nil, nil))

	second := u.response(u.agency, true)
	expectCode(t, u.exec(insertStopEpisode, u.stop, u.agency, second, nil, nil), codeUniqueViolation)

	// A closed episode does not block a new open one.
	closing := u.response(u.agency, true)
	expectOK(t, u.exec(`UPDATE unmatched_stop_episode
		SET closing_response_agency_id = $1, close_reason = 'not_reported'`, closing))
	expectOK(t, u.exec(insertStopEpisode, u.stop, u.agency, second, nil, nil))
}

func TestUnmatchedEpisodeCloseRules(t *testing.T) {
	u := newUnmatchedFixture(t)
	opening := u.response(u.agency, true)
	closing := u.response(u.agency, true)

	t.Run("close reason requires a closing response", func(t *testing.T) {
		expectCode(t, u.exec(insertStopEpisode, u.stop, u.agency, opening, nil, "not_reported"), codeCheckViolation)
	})
	t.Run("closing response requires a close reason", func(t *testing.T) {
		expectCode(t, u.exec(insertStopEpisode, u.stop, u.agency, opening, closing, nil), codeCheckViolation)
	})
	t.Run("unknown close reason is rejected", func(t *testing.T) {
		expectCode(t, u.exec(insertStopEpisode, u.stop, u.agency, opening, closing, "matched"), codeCheckViolation)
	})
	t.Run("another agency's response cannot close it", func(t *testing.T) {
		otherAgency := u.response(u.otherAgency, true)
		expectCode(t, u.exec(insertStopEpisode, u.stop, u.agency, opening, otherAgency, "not_reported"), codeForeignKeyViolation)
	})
	t.Run("incomplete response cannot close it", func(t *testing.T) {
		incomplete := u.response(u.agency, false)
		expectCode(t, u.exec(insertStopEpisode, u.stop, u.agency, opening, incomplete, "not_reported"), codeCheckViolation)
	})
}

func TestStopMetadataNotFoundRowIsEmpty(t *testing.T) {
	u := newUnmatchedFixture(t)
	version := u.id(`INSERT INTO gtfs_static_version (server_id, published_at)
		SELECT server_id, now() FROM agency WHERE agency_id = $1 RETURNING gtfs_static_version_id`, u.agency)

	insert := `INSERT INTO stop_metadata_version
		(gtfs_static_version_id, agency_id, reported_stop_id, static_stop_found, stop_name)
		VALUES ($1, $2, $3, $4, $5)`
	expectCode(t, u.exec(insert, version, u.agency, u.stop, false, "Main St"), codeCheckViolation)
	expectOK(t, u.exec(insert, version, u.agency, u.stop, false, nil))
}

func TestStopMetadataMustMatchStopAgency(t *testing.T) {
	u := newUnmatchedFixture(t)
	version := u.id(`INSERT INTO gtfs_static_version (server_id, published_at)
		SELECT server_id, now() FROM agency WHERE agency_id = $1 RETURNING gtfs_static_version_id`, u.agency)

	expectCode(t, u.exec(`INSERT INTO stop_metadata_version
		(gtfs_static_version_id, agency_id, reported_stop_id, static_stop_found)
		VALUES ($1, $2, $3, false)`, version, u.otherAgency, u.stop), codeForeignKeyViolation)
}

// vehicleFixture is one vehicle on endpoint A, a second endpoint B, and a rule
// version for the stale-source-timestamp anomaly.
type vehicleFixture struct {
	fixture
	vehicle, endpointA, endpointB, anomalyType, rule int64
}

func newVehicleFixture(t *testing.T) vehicleFixture {
	f := fixture{t, dbtest.NewMigratedPool(t)}
	server := f.id("INSERT INTO onebusaway_server (normalized_base_url, display_name) VALUES ('u', 'n') RETURNING server_id")
	endpointA := f.id("INSERT INTO vehicle_position_endpoint (server_id, normalized_vehicle_position_url) VALUES ($1, 'a') RETURNING endpoint_id", server)
	endpointB := f.id("INSERT INTO vehicle_position_endpoint (server_id, normalized_vehicle_position_url) VALUES ($1, 'b') RETURNING endpoint_id", server)
	vehicle := f.id("INSERT INTO vehicle_entity (endpoint_id, external_vehicle_id) VALUES ($1, '101') RETURNING vehicle_entity_id", endpointA)
	anomalyType := f.id("SELECT anomaly_type_id FROM vehicle_anomaly_type WHERE anomaly_code = 'stale_source_timestamp'")
	rule := f.id(`INSERT INTO vehicle_anomaly_rule_version
		(anomaly_type_id, rule_logic_version, version_name, effective_at, stale_age_threshold_seconds)
		VALUES ($1, 1, 'logic 1, stale > 150s', now(), 150) RETURNING rule_version_id`, anomalyType)
	return vehicleFixture{f, vehicle, endpointA, endpointB, anomalyType, rule}
}

func (v vehicleFixture) response(endpoint int64, observedAt time.Time) int64 {
	return v.id(`INSERT INTO vehicle_position_response (endpoint_id, observed_at, incrementality)
		VALUES ($1, $2, 'FULL_DATASET') RETURNING vehicle_position_response_id`, endpoint, observedAt)
}

const insertVehicleEpisode = `INSERT INTO vehicle_anomaly_episode
	(vehicle_entity_id, anomaly_type_id, rule_version_id, opening_response_id, closing_response_id, close_reason, last_reported_at)
	VALUES ($1, $2, $3, $4, $5, $6,
		(SELECT observed_at FROM vehicle_position_response WHERE vehicle_position_response_id = $4))`

func TestVehicleEpisodeResponsesMustBeFromVehicleEndpoint(t *testing.T) {
	v := newVehicleFixture(t)
	now := time.Now()

	otherEndpoint := v.response(v.endpointB, now)
	expectCode(t, v.exec(insertVehicleEpisode, v.vehicle, v.anomalyType, v.rule, otherEndpoint, nil, nil), codeCheckViolation)

	opening := v.response(v.endpointA, now)
	closingElsewhere := v.response(v.endpointB, now.Add(time.Minute))
	expectCode(t, v.exec(insertVehicleEpisode, v.vehicle, v.anomalyType, v.rule, opening, closingElsewhere, "fresh_source_timestamp"), codeCheckViolation)
}

func TestVehicleEpisodeCannotCloseBeforeItOpens(t *testing.T) {
	v := newVehicleFixture(t)
	now := time.Now()
	opening := v.response(v.endpointA, now)
	earlier := v.response(v.endpointA, now.Add(-time.Minute))
	later := v.response(v.endpointA, now.Add(time.Minute))

	expectCode(t, v.exec(insertVehicleEpisode, v.vehicle, v.anomalyType, v.rule, opening, earlier, "fresh_source_timestamp"), codeCheckViolation)
	expectOK(t, v.exec(insertVehicleEpisode, v.vehicle, v.anomalyType, v.rule, opening, later, "fresh_source_timestamp"))
}

func TestVehicleEpisodeAllowsOneOpenEpisodePerType(t *testing.T) {
	v := newVehicleFixture(t)
	opening := v.response(v.endpointA, time.Now())
	expectOK(t, v.exec(insertVehicleEpisode, v.vehicle, v.anomalyType, v.rule, opening, nil, nil))
	expectCode(t, v.exec(insertVehicleEpisode, v.vehicle, v.anomalyType, v.rule, opening, nil, nil), codeUniqueViolation)
}

func TestVehicleEpisodeHasOneOpeningEvidenceLink(t *testing.T) {
	v := newVehicleFixture(t)
	response := v.response(v.endpointA, time.Now())
	episode := v.id(insertVehicleEpisode+" RETURNING vehicle_anomaly_episode_id", v.vehicle, v.anomalyType, v.rule, response, nil, nil)

	evidence := func() int64 {
		return v.id(`INSERT INTO vehicle_position_evidence (vehicle_position_response_id, position_valid)
			VALUES ($1, true) RETURNING vehicle_position_evidence_id`, response)
	}
	link := `INSERT INTO vehicle_anomaly_episode_evidence
		(vehicle_anomaly_episode_id, vehicle_position_evidence_id, evidence_role) VALUES ($1, $2, $3)`

	expectOK(t, v.exec(link, episode, evidence(), "opening"))
	expectCode(t, v.exec(link, episode, evidence(), "opening"), codeUniqueViolation)
	expectOK(t, v.exec(link, episode, evidence(), "meaningful_change"))
	expectOK(t, v.exec(link, episode, evidence(), "meaningful_change"))
}

func TestS2CellLevelMustMatchScheme(t *testing.T) {
	f := fixture{t, dbtest.NewMigratedPool(t)}
	expectOK(t, f.exec(`INSERT INTO cluster_scheme (scheme_version, s2_level, station_grouping, description)
		VALUES ('s2_l13_root_station_v1', 13, 'root_parent_station', 'test')`))

	insert := `INSERT INTO s2_cell (scheme_version, cell_id, cell_level, center_latitude, center_longitude)
		VALUES ('s2_l13_root_station_v1', $1, $2, 47.6, -122.3)`
	expectCode(t, f.exec(insert, "cell-14", 14), codeForeignKeyViolation)
	expectOK(t, f.exec(insert, "cell-13", 13))
}

func TestVehicleEvidenceReasonCodes(t *testing.T) {
	v := newVehicleFixture(t)
	response := v.response(v.endpointA, time.Now())

	insert := func(column string, positionValid bool, values ...any) error {
		cols := "vehicle_position_response_id, position_valid"
		params := "$1, $2"
		args := []any{response, positionValid}
		if column != "" {
			cols += ", " + column
			for i, value := range values {
				params += fmt.Sprintf(", $%d", i+3)
				args = append(args, value)
			}
		}
		return v.exec("INSERT INTO vehicle_position_evidence ("+cols+") VALUES ("+params+")", args...)
	}

	t.Run("validation reason is required when the position is invalid", func(t *testing.T) {
		expectCode(t, insert("", false), codeCheckViolation)
		expectOK(t, insert("position_validation_reason", false, "latitude_out_of_range"))
	})
	t.Run("validation reason is rejected when the position is valid", func(t *testing.T) {
		expectCode(t, insert("position_validation_reason", true, "latitude_out_of_range"), codeCheckViolation)
	})
	t.Run("unknown validation reason is rejected", func(t *testing.T) {
		expectCode(t, insert("position_validation_reason", false, "bad_gps"), codeCheckViolation)
	})
	t.Run("unknown attribution reason is rejected", func(t *testing.T) {
		expectCode(t, insert("attribution_reason", true, "no_idea"), codeCheckViolation)
		expectOK(t, insert("attribution_reason", true, "unknown_route_id"))
	})
	t.Run("schedule reason must belong to its state", func(t *testing.T) {
		expectCode(t, insert("expected_schedule_state, expected_schedule_reason", true, "expected_active", "after_scheduled_window"), codeCheckViolation)
		expectCode(t, insert("expected_schedule_state, expected_schedule_reason", true, "unknown", nil), codeCheckViolation)
		expectCode(t, insert("expected_schedule_reason", true, "within_scheduled_window"), codeCheckViolation)
		expectOK(t, insert("expected_schedule_state, expected_schedule_reason", true, "expected_inactive", "after_scheduled_window"))
		expectOK(t, insert("expected_schedule_state, expected_schedule_reason", true, "expected_active", "within_scheduled_window"))
	})
}
