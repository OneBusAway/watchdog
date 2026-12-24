package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/julienschmidt/httprouter"
	"watchdog.onebusaway.org/internal/db/dbtest"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
)

// The tests in this file check the rules every investigation endpoint shares,
// as docs/investigation-api.md states them. They walk routes(), so a new
// endpoint is checked as soon as it is registered.
//
// The tests that don't need stored data run without PostgreSQL.

// routeCase is what the shared rules need to know about one route.
type routeCase struct {
	// url is a valid request that returns data.
	url string
	// list is true when the body has items.
	list bool
	// paged is true when the route accepts page_size and cursor. Its url must
	// match at least two items.
	paged bool
	// unchanging is true when url returns a record that never changes, so it
	// may be cached for a day.
	unchanging bool
	// include holds every name the route accepts in include.
	include []string
	// repeat is a parameter the route accepts, used to check that giving it
	// twice is rejected. It is empty when the route accepts no parameters.
	repeat string
}

// ruleFixture holds the IDs that sharedRuleCases builds its URLs from.
type ruleFixture struct {
	server, agency                       int64
	stop, stopEpisode, stopResponse      int64
	trip, tripEpisode                    int64
	endpoint, vehicle, vehicleEpisode    int64
	vehicleResponse, evidence            int64
	ruleVersion, box, staticVersion      int64
	staticSource                         int64
	schemeVersion, anomalyCode, vehicleN string
}

// placeholderFixture has well-formed IDs that name nothing. It is for the
// checks that are answered before the database is read.
func placeholderFixture() ruleFixture {
	return ruleFixture{
		server: 1, agency: 1, stop: 1, stopEpisode: 1, stopResponse: 1, trip: 1, tripEpisode: 1,
		endpoint: 1, vehicle: 1, vehicleEpisode: 1, vehicleResponse: 1, evidence: 1,
		ruleVersion: 1, box: 1, staticVersion: 1, staticSource: 1,
		schemeVersion: "v1", anomalyCode: "stale_source_timestamp", vehicleN: "bus-1",
	}
}

// ruleNow is the clock the shared rules run at. The fixture's data falls in
// the 24 hours before it, which is the default window of the episode lists.
var ruleNow = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

// sharedRuleCases returns one case per route, by path template. A new endpoint
// needs one here, and a row in seedRuleFixture if its url has no data yet.
func sharedRuleCases(f ruleFixture) map[string]routeCase {
	const window = "from=2026-11-01T00:00:00Z&group_by=agency&to=2026-11-02T00:00:00Z"
	return map[string]routeCase{
		"/v1/investigation": {url: "/v1/investigation"},

		"/v1/servers":            {url: "/v1/servers", list: true, repeat: "base_url=https%3A%2F%2Fexample.com"},
		"/v1/servers/:server_id": {url: fmt.Sprintf("/v1/servers/%d", f.server)},
		"/v1/servers/:server_id/agencies": {
			url: fmt.Sprintf("/v1/servers/%d/agencies", f.server), list: true,
			include: []string{"server"}, repeat: "include=server",
		},
		"/v1/agencies/:agency_id": {
			url:     fmt.Sprintf("/v1/agencies/%d", f.agency),
			include: []string{"server"}, repeat: "include=server",
		},
		"/v1/servers/:server_id/vehicle-position-endpoints": {
			url: fmt.Sprintf("/v1/servers/%d/vehicle-position-endpoints", f.server), list: true,
			include: []string{"server"}, repeat: "include=server",
		},
		"/v1/vehicle-position-endpoints/:endpoint_id": {
			url:     fmt.Sprintf("/v1/vehicle-position-endpoints/%d", f.endpoint),
			include: []string{"server"}, repeat: "include=server",
		},

		"/v1/reported-stops": {
			url: fmt.Sprintf("/v1/reported-stops?agency_id=%d&stop_id=1_75403", f.agency), list: true,
			include: []string{"agency"}, repeat: "include=agency",
		},
		"/v1/reported-stops/:reported_stop_id": {
			url: fmt.Sprintf("/v1/reported-stops/%d", f.stop), unchanging: true,
			include: []string{"agency"}, repeat: "include=agency",
		},
		"/v1/reported-stops/:reported_stop_id/unmatched-stop-episodes": {
			url: fmt.Sprintf("/v1/reported-stops/%d/unmatched-stop-episodes", f.stop), list: true, paged: true,
			include: []string{"agency", "closing_response", "opening_response", "reported_stop", "server", "static_contexts"},
			repeat:  "page_size=1",
		},
		"/v1/reported-trips": {
			url: fmt.Sprintf("/v1/reported-trips?agency_id=%d&trip_id=Trip_A", f.agency), list: true,
			include: []string{"agency"}, repeat: "include=agency",
		},
		"/v1/reported-trips/:reported_trip_id": {
			url: fmt.Sprintf("/v1/reported-trips/%d", f.trip), unchanging: true,
			include: []string{"agency"}, repeat: "include=agency",
		},
		"/v1/reported-trips/:reported_trip_id/unmatched-trip-episodes": {
			url: fmt.Sprintf("/v1/reported-trips/%d/unmatched-trip-episodes", f.trip), list: true, paged: true,
			include: []string{"agency", "closing_response", "opening_response", "reported_trip", "server", "static_contexts"},
			repeat:  "page_size=1",
		},

		"/v1/unmatched-stop-episodes": {
			url: "/v1/unmatched-stop-episodes", list: true, paged: true,
			include: []string{"agency", "closing_response", "opening_response", "reported_stop", "server", "static_contexts"},
			repeat:  "page_size=1",
		},
		"/v1/unmatched-stop-episodes/:episode_id": {
			url: fmt.Sprintf("/v1/unmatched-stop-episodes/%d", f.stopEpisode), unchanging: true,
			include: []string{"agency", "closing_response", "opening_response", "reported_stop", "server", "static_contexts"},
			repeat:  "include=agency",
		},
		"/v1/unmatched-stop-episodes/:episode_id/static-contexts": {
			url: fmt.Sprintf("/v1/unmatched-stop-episodes/%d/static-contexts", f.stopEpisode), list: true, unchanging: true,
			include: []string{"gtfs_static_version"}, repeat: "include=gtfs_static_version",
		},
		"/v1/unmatched-trip-episodes": {
			url: "/v1/unmatched-trip-episodes", list: true, paged: true,
			include: []string{"agency", "closing_response", "opening_response", "reported_trip", "server", "static_contexts"},
			repeat:  "page_size=1",
		},
		"/v1/unmatched-trip-episodes/:episode_id": {
			url: fmt.Sprintf("/v1/unmatched-trip-episodes/%d", f.tripEpisode), unchanging: true,
			include: []string{"agency", "closing_response", "opening_response", "reported_trip", "server", "static_contexts"},
			repeat:  "include=agency",
		},
		"/v1/unmatched-trip-episodes/:episode_id/static-contexts": {
			url: fmt.Sprintf("/v1/unmatched-trip-episodes/%d/static-contexts", f.tripEpisode), list: true, unchanging: true,
			include: []string{"gtfs_static_version"}, repeat: "include=gtfs_static_version",
		},
		"/v1/oba-metrics-responses/:response_id": {
			url: fmt.Sprintf("/v1/oba-metrics-responses/%d", f.stopResponse), unchanging: true,
			include: []string{"server"}, repeat: "include=server",
		},

		"/v1/vehicles": {
			url: fmt.Sprintf("/v1/vehicles?endpoint_id=%d&vehicle_id=%s", f.endpoint, f.vehicleN), list: true,
			include: []string{"endpoint"}, repeat: "include=endpoint",
		},
		"/v1/vehicles/:vehicle_entity_id": {
			url: fmt.Sprintf("/v1/vehicles/%d", f.vehicle), unchanging: true,
			include: []string{"endpoint"}, repeat: "include=endpoint",
		},
		"/v1/vehicles/:vehicle_entity_id/anomaly-episodes": {
			url: fmt.Sprintf("/v1/vehicles/%d/anomaly-episodes", f.vehicle), list: true, paged: true,
			include: []string{"closing_response", "endpoint", "evidence", "opening_evidence", "opening_response", "rule_version", "vehicle"},
			repeat:  "page_size=1",
		},
		"/v1/vehicle-anomaly-episodes": {
			url: "/v1/vehicle-anomaly-episodes", list: true, paged: true,
			include: []string{"closing_response", "endpoint", "evidence", "opening_evidence", "opening_response", "rule_version", "vehicle"},
			repeat:  "page_size=1",
		},
		"/v1/vehicle-anomaly-episodes/:episode_id": {
			url: fmt.Sprintf("/v1/vehicle-anomaly-episodes/%d", f.vehicleEpisode), unchanging: true,
			include: []string{"closing_response", "endpoint", "evidence", "opening_evidence", "opening_response", "rule_version", "vehicle"},
			repeat:  "include=vehicle",
		},
		"/v1/vehicle-anomaly-episodes/:episode_id/evidence": {
			url: fmt.Sprintf("/v1/vehicle-anomaly-episodes/%d/evidence", f.vehicleEpisode), list: true, unchanging: true,
			include: []string{"bounding_box_version", "gtfs_static_version", "response", "vehicle"},
			repeat:  "include=vehicle",
		},
		"/v1/vehicle-position-evidence/:evidence_id": {
			url: fmt.Sprintf("/v1/vehicle-position-evidence/%d", f.evidence), unchanging: true,
			include: []string{"bounding_box_version", "gtfs_static_version", "response", "vehicle"},
			repeat:  "include=vehicle",
		},
		"/v1/vehicle-position-responses/:response_id": {
			url: fmt.Sprintf("/v1/vehicle-position-responses/%d", f.vehicleResponse), unchanging: true,
			include: []string{"endpoint"}, repeat: "include=endpoint",
		},
		"/v1/vehicle-anomaly-types":               {url: "/v1/vehicle-anomaly-types", list: true},
		"/v1/vehicle-anomaly-types/:anomaly_code": {url: "/v1/vehicle-anomaly-types/" + f.anomalyCode},
		"/v1/vehicle-anomaly-types/:anomaly_code/rule-versions": {
			url: "/v1/vehicle-anomaly-types/" + f.anomalyCode + "/rule-versions", list: true,
			include: []string{"anomaly_type"}, repeat: "include=anomaly_type",
		},
		"/v1/vehicle-anomaly-rule-versions/:rule_version_id": {
			url: fmt.Sprintf("/v1/vehicle-anomaly-rule-versions/%d", f.ruleVersion), unchanging: true,
			include: []string{"anomaly_type"}, repeat: "include=anomaly_type",
		},
		"/v1/bounding-box-versions/:bounding_box_version_id": {
			url: fmt.Sprintf("/v1/bounding-box-versions/%d", f.box), unchanging: true,
			include: []string{"agency", "gtfs_static_version", "server"}, repeat: "include=server",
		},

		"/v1/static-gtfs-sources/:source_id": {
			url: fmt.Sprintf("/v1/static-gtfs-sources/%d", f.staticSource), unchanging: true,
			include: []string{"server"}, repeat: "include=server",
		},
		"/v1/static-gtfs-sources/:source_id/versions": {
			url: fmt.Sprintf("/v1/static-gtfs-sources/%d/versions", f.staticSource), list: true, paged: true,
			include: []string{"gtfs_static_version"}, repeat: "page_size=1",
		},
		"/v1/gtfs-static-versions": {
			url: "/v1/gtfs-static-versions", list: true, paged: true,
			include: []string{"server"}, repeat: "page_size=1",
		},
		"/v1/gtfs-static-versions/:gtfs_static_version_id": {
			url: fmt.Sprintf("/v1/gtfs-static-versions/%d", f.staticVersion), unchanging: true,
			include: []string{"server"}, repeat: "include=server",
		},

		"/v1/cluster-schemes":                 {url: "/v1/cluster-schemes", list: true},
		"/v1/cluster-schemes/:scheme_version": {url: "/v1/cluster-schemes/" + f.schemeVersion, unchanging: true},
		"/v1/unmatched-stop-clusters": {
			url:  fmt.Sprintf("/v1/unmatched-stop-clusters?at=2026-11-01T10:30:00Z&server_id=%d", f.server),
			list: true, repeat: "scheme_version=" + f.schemeVersion,
		},
		"/v1/episode-counts": {
			url: "/v1/episode-counts?" + window, list: true,
			include: []string{"agency"}, repeat: "include=agency",
		},
	}
}

// seedRuleFixture stores the data sharedRuleCases asks for.
func seedRuleFixture(t *testing.T, pool *pgxpool.Pool) ruleFixture {
	t.Helper()
	hour := func(h int) time.Time { return time.Date(2026, 11, 1, h, 0, 0, 0, time.UTC) }

	// The vehicle side, on its own server. The full evidence row has every
	// optional value set.
	vc, ef := newEpisodeEvidenceVehicle(t, pool)
	f := ruleFixture{
		server: ef.serverID, agency: ef.agencyID, endpoint: ef.endpointID, vehicle: ef.vehicleEntityID,
		vehicleN: "bus-1", vehicleResponse: ef.responseID, staticVersion: ef.staticVersionID,
		schemeVersion: "v1", anomalyCode: "stale_source_timestamp",
	}
	f.box = insertBoundingBox(t, pool, ef.staticVersionID, f.server, &f.agency, 47, 48, -123, -122)
	f.evidence = insertFullEvidence(t, pool, ef)
	closedAnomalyEpisode(t, vc, hour(2), hour(3), &f.agency)
	f.vehicleEpisode = closedAnomalyEpisode(t, vc, hour(4), hour(5), &f.agency)
	addEpisodeEvidence(t, vc, f.vehicleEpisode, "resolution", hour(5), &f.box)
	mustExec(t, pool, `INSERT INTO vehicle_anomaly_episode_evidence
		(vehicle_anomaly_episode_id, vehicle_position_evidence_id, evidence_role) VALUES ($1, $2, 'meaningful_change')`,
		f.vehicleEpisode, f.evidence)
	f.ruleVersion = dbtest.ID(t, pool,
		"SELECT rule_version_id FROM vehicle_anomaly_episode WHERE vehicle_anomaly_episode_id = $1", f.vehicleEpisode)

	// The unmatched side, on the same server and agency.
	s := addStop(t, pool, f.server, f.agency, "1_75403")
	f.stop = s.reportedStopID
	f.stopEpisode, f.stopResponse, _ = s.episodeWithResponses(t, hour(10), hour(11))
	s.episode(t, hour(12), hour(13))
	_, stopMetadata := s.linkStaticVersion(t, f.stopEpisode, hour(9), true)
	seedScheme(t, pool, f.schemeVersion, hour(0))
	seedCell(t, pool, f.schemeVersion, "54906b")
	assign(t, pool, stopMetadata, f.schemeVersion, "54906b", strPtr("station-1"))

	tr := addTrip(t, pool, f.server, f.agency, "Trip_A")
	f.trip = tr.reportedTripID
	f.tripEpisode, _, _ = tr.episodeWithResponses(t, hour(10), hour(11))
	tr.episode(t, hour(12), hour(13))
	tripVersion, _ := tr.linkStaticWithRoute(t, f.tripEpisode, hour(8), true, strPtr("route-1"))

	f.staticSource = insertStaticSource(t, pool, f.server, "https://example.com/gtfs.zip")
	addVersionSource(t, pool, f.staticVersion, f.staticSource, sha256Hex("a"))
	addVersionSource(t, pool, tripVersion, f.staticSource, sha256Hex("b"))
	return f
}

// newRulesRouter returns every route behind the real pipeline, at ruleNow.
func newRulesRouter(t *testing.T, pool *pgxpool.Pool) (*InvestigationService, *httprouter.Router) {
	t.Helper()
	s, router := newTestService(t)
	s.Pool = pool
	s.now = func() time.Time { return ruleNow }
	s.Servers = func() []models.ObaServer { return []models.ObaServer{{ObaBaseURL: "https://oba.example.org"}} }
	// Not the default, so a handler with a fixed max-age is noticed.
	s.SetFetchInterval(45 * time.Second)
	return s, router
}

// unreachablePool returns a pool whose database refuses connections. It passes
// the pipeline's database check, so a request reaches its handler.
func unreachablePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), "postgres://watchdog@127.0.0.1:1/watchdog?sslmode=disable")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// missingCase tells the author of a new endpoint how to have it checked.
func missingCase(path string) string {
	return fmt.Sprintf("%s has no case, so the shared rules can't check it. In shared_rules_test.go, add one to "+
		"sharedRuleCases: a valid url, plus the routeCase fields that apply to the endpoint. If that url returns no "+
		"data yet, add the rows it needs in seedRuleFixture.", path)
}

// eachRoute runs check as a subtest for every route.
func eachRoute(t *testing.T, s *InvestigationService, f ruleFixture, check func(t *testing.T, path string, c routeCase)) {
	t.Helper()
	cases := sharedRuleCases(f)
	for _, r := range s.routes() {
		t.Run(r.path, func(t *testing.T) {
			c, ok := cases[r.path]
			if !ok {
				t.Fatal(missingCase(r.path))
			}
			check(t, r.path, c)
		})
	}
}

// send makes an authorized request. headers may add to or replace the token.
func send(t *testing.T, router http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// addQuery appends a parameter to target.
func addQuery(target, param string) string {
	if strings.Contains(target, "?") {
		return target + "&" + param
	}
	return target + "?" + param
}

// withPathValue returns target with the value of path's parameter replaced.
// ok is false when path has no parameter.
func withPathValue(path, target, value string) (replaced, name string, ok bool) {
	rawPath, query, hasQuery := strings.Cut(target, "?")
	segments := strings.Split(rawPath, "/")
	for i, part := range strings.Split(path, "/") {
		if strings.HasPrefix(part, ":") {
			segments[i], name, ok = value, part[1:], true
		}
	}
	replaced = strings.Join(segments, "/")
	if hasQuery {
		replaced += "?" + query
	}
	return replaced, name, ok
}

// problemError reports what is wrong with rec as a problem+json error with
// status, or nil.
func problemError(rec *httptest.ResponseRecorder, status int) error {
	if rec.Code != status {
		return fmt.Errorf("status = %d, want %d; body %s", rec.Code, status, rec.Body)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
		return fmt.Errorf("content type = %q, want application/problem+json", got)
	}
	var body problem
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return fmt.Errorf("decode problem: %w", err)
	}
	if body.Type == "" || body.Title == "" || body.Detail == "" || body.Status != status {
		return fmt.Errorf("problem = %+v, want type, title, detail and status %d", body, status)
	}
	return nil
}

func wantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if err := problemError(rec, status); err != nil {
		t.Error(err)
	}
}

// wantKnownFailure records a rule that an open issue says is broken. It fails
// once the rule holds, so the exception is removed along with the fix.
func wantKnownFailure(t *testing.T, issue string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s looks fixed. In the same PR, replace this wantKnownFailure with a direct check of the rule", issue)
	}
}

func TestSharedRules_EveryRouteHasACase(t *testing.T) {
	s, _ := newRulesRouter(t, nil)
	cases := sharedRuleCases(placeholderFixture())
	seen := map[string]bool{}
	for _, r := range s.routes() {
		if seen[r.path] {
			t.Errorf("%s is listed twice in routes", r.path)
		}
		seen[r.path] = true
		if _, ok := cases[r.path]; !ok {
			t.Error(missingCase(r.path))
		}
	}
	for path := range cases {
		if !seen[path] {
			t.Errorf("sharedRuleCases has %s, which is not in routes", path)
		}
	}
}

func TestSharedRules_Names(t *testing.T) {
	s, _ := newRulesRouter(t, nil)
	fixed := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	param := regexp.MustCompile(`^:[a-z]+(_[a-z]+)*$`)
	for _, r := range s.routes() {
		for _, segment := range strings.Split(strings.TrimPrefix(r.path, "/"), "/") {
			if !fixed.MatchString(segment) && !param.MatchString(segment) {
				t.Errorf("%s: segment %q must be lowercase words joined by hyphens, or a snake_case parameter", r.path, segment)
			}
		}
		full := strings.TrimSuffix(runtime.FuncForPC(reflect.ValueOf(r.handler).Pointer()).Name(), "-fm")
		name := full[strings.LastIndex(full, ".")+1:]
		if !strings.HasPrefix(name, "get") && !strings.HasPrefix(name, "list") {
			t.Errorf("%s: handler %s must start with get or list", r.path, name)
		}
	}
}

func TestSharedRules_Methods(t *testing.T) {
	s, router := newRulesRouter(t, unreachablePool(t))
	eachRoute(t, s, placeholderFixture(), func(t *testing.T, path string, c routeCase) {
		wantAllow := func(rec *httptest.ResponseRecorder) {
			t.Helper()
			allowed := strings.Split(rec.Header().Get("Allow"), ", ")
			slices.Sort(allowed)
			if !slices.Equal(allowed, []string{"GET", "HEAD", "OPTIONS"}) {
				t.Errorf("Allow = %q, want GET, HEAD and OPTIONS", rec.Header().Get("Allow"))
			}
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if h, _, _ := router.Lookup(method, strings.Split(c.url, "?")[0]); h == nil {
				t.Errorf("%s is not registered", method)
			}
		}
		options := send(t, router, http.MethodOptions, c.url, nil)
		if options.Code != http.StatusOK {
			t.Errorf("OPTIONS status = %d, want 200", options.Code)
		}
		wantAllow(options)
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			rec := send(t, router, method, c.url, nil)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s status = %d, want 405", method, rec.Code)
			}
			wantAllow(rec)
			wantKnownFailure(t, "#687", problemError(rec, http.StatusMethodNotAllowed))
		}
	})
	t.Run("unknown path", func(t *testing.T) {
		rec := send(t, router, http.MethodGet, "/v1/no-such-path", nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
		wantKnownFailure(t, "#687", problemError(rec, http.StatusNotFound))
	})
}

// TestSharedRules_Pipeline checks the order of the pipeline: each request also
// breaks every later check, so a check that runs too late is noticed.
func TestSharedRules_Pipeline(t *testing.T) {
	withoutDatabase, disabled := newRulesRouter(t, nil)
	_, enabled := newRulesRouter(t, unreachablePool(t))
	eachRoute(t, withoutDatabase, placeholderFixture(), func(t *testing.T, path string, c routeCase) {
		bad := addQuery(c.url, "no_such_parameter=1")
		html := map[string]string{"Accept": "text/html"}

		for _, authorization := range []string{"", "Bearer wrong", "Basic " + testToken} {
			counter := metrics.InvestigationAPIRequests.WithLabelValues(path, "401")
			before := counterValue(t, counter)
			rec := send(t, disabled, http.MethodGet, bad, map[string]string{"Accept": "text/html", "Authorization": authorization})
			wantProblem(t, rec, http.StatusUnauthorized)
			if got, want := rec.Header().Get("WWW-Authenticate"), `Bearer realm="watchdog-investigation"`; got != want {
				t.Errorf("WWW-Authenticate = %q, want %q", got, want)
			}
			if got := counterValue(t, counter) - before; got != 1 {
				t.Errorf("requests counted for route %s = %v, want 1", path, got)
			}
		}
		wantProblem(t, send(t, disabled, http.MethodGet, bad, html), http.StatusServiceUnavailable)
		wantProblem(t, send(t, enabled, http.MethodGet, bad, html), http.StatusNotAcceptable)
		wantProblem(t, send(t, enabled, http.MethodGet, bad, map[string]string{"Accept": "application/json;q=0, */*"}), http.StatusNotAcceptable)
		wantProblem(t, send(t, enabled, http.MethodGet, bad, map[string]string{"Accept": ""}), http.StatusBadRequest)
	})
}

func TestSharedRules_Parameters(t *testing.T) {
	s, router := newRulesRouter(t, unreachablePool(t))
	eachRoute(t, s, placeholderFixture(), func(t *testing.T, path string, c routeCase) {
		reject := func(param, name string) {
			t.Helper()
			wantInvalidParam(t, send(t, router, http.MethodGet, addQuery(c.url, param), nil), name)
		}
		reject("no_such_parameter=1", "no_such_parameter")
		if c.repeat != "" {
			name, _, _ := strings.Cut(c.repeat, "=")
			reject(c.repeat+"&"+c.repeat, name)
		}
		if c.paged {
			for _, size := range []string{"0", "201", "-1", "ten", ""} {
				reject("page_size="+size, "page_size")
			}
			reject("cursor=not-a-cursor", "cursor")
		} else {
			reject("page_size=1", "page_size")
			reject("cursor="+encodeCursor(1), "cursor")
		}
		reject("include=no_such_link", "include")
		reject("include=self", "include")
		if len(c.include) > 0 {
			reject("include="+c.include[0]+","+c.include[0], "include")
			reject("include="+c.include[0]+",", "include")
			reject("include=", "include")
		}
	})
}

// TestSharedRules_DependentParameters checks the filters whose value only
// means something within an agency, a server or an endpoint.
func TestSharedRules_DependentParameters(t *testing.T) {
	_, router := newRulesRouter(t, unreachablePool(t))
	for target, name := range map[string]string{
		"/v1/reported-stops?stop_id=1":               "agency_id",
		"/v1/reported-trips?trip_id=1":               "agency_id",
		"/v1/unmatched-stop-episodes?stop_id=1":      "stop_id",
		"/v1/unmatched-trip-episodes?trip_id=1":      "trip_id",
		"/v1/vehicle-anomaly-episodes?vehicle_id=v1": "vehicle_id",
	} {
		t.Run(target, func(t *testing.T) {
			wantInvalidParam(t, send(t, router, http.MethodGet, target, nil), name)
		})
	}
	wantProblem(t, send(t, router, http.MethodGet, "/v1/vehicles?vehicle_id=v1", nil), http.StatusBadRequest)

	// Accepted requests go on to the database, which is unreachable here.
	both := "?vehicle_id=v1&endpoint_id=1&server_id=1"
	wantProblem(t, send(t, router, http.MethodGet, "/v1/vehicle-anomaly-episodes"+both, nil), http.StatusServiceUnavailable)
	rec := send(t, router, http.MethodGet, "/v1/vehicles"+both, nil)
	err := problemError(rec, http.StatusServiceUnavailable)
	wantKnownFailure(t, "#691", err)
	if err != nil {
		wantProblem(t, rec, http.StatusBadRequest)
	}
}

func TestSharedRules_PathIDs(t *testing.T) {
	s, router := newRulesRouter(t, unreachablePool(t))
	eachRoute(t, s, placeholderFixture(), func(t *testing.T, path string, c routeCase) {
		_, name, ok := withPathValue(path, c.url, "")
		if !ok || name == "anomaly_code" || name == "scheme_version" {
			return
		}
		for _, value := range []string{"0", "-1", "01", "+1", "abc", "99999999999999999999"} {
			target, _, _ := withPathValue(path, c.url, value)
			wantProblem(t, send(t, router, http.MethodGet, target, nil), http.StatusNotFound)
		}
	})
}

func TestSharedRules_DatabaseUnavailable(t *testing.T) {
	s, router := newRulesRouter(t, unreachablePool(t))
	eachRoute(t, s, placeholderFixture(), func(t *testing.T, path string, c routeCase) {
		rec := send(t, router, http.MethodGet, c.url, nil)
		if path == "/v1/investigation" {
			// The root reads nothing.
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d, want 200", rec.Code)
			}
			return
		}
		wantProblem(t, rec, http.StatusServiceUnavailable)
	})
}

// TestSharedRules_NoOmittedFields checks the response structs: a field without
// a value is null, so no field may be dropped from a response. Only these two
// are: included without include, and invalid_params on errors other than 400.
func TestSharedRules_NoOmittedFields(t *testing.T) {
	allowed := map[string]bool{"included": true, "invalid_params": true}
	known := map[string]bool{"episode_type": true, "group_by": true, "groups_truncated": true} // #689
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, entry := range entries {
		file := entry.Name()
		if !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			field, ok := n.(*ast.Field)
			if !ok || field.Tag == nil {
				return true
			}
			tag := reflect.StructTag(strings.Trim(field.Tag.Value, "`")).Get("json")
			name, options, _ := strings.Cut(tag, ",")
			if !strings.Contains(options, "omit") || allowed[name] {
				return true
			}
			found[name] = true
			if !known[name] {
				t.Errorf("%s: %s is dropped when empty; it must be null", fset.Position(field.Pos()), name)
			}
			return true
		})
	}
	for name := range known {
		if !found[name] {
			t.Errorf("%s is no longer dropped: #689 looks fixed, so remove it from known", name)
		}
	}
}

// statementLog records the SQL a pool runs, and the connection that ran each
// statement.
type statementLog struct {
	statements []string
	conns      []*pgx.Conn
}

func (l *statementLog) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	l.statements = append(l.statements, data.SQL)
	l.conns = append(l.conns, conn)
	return ctx
}

func (l *statementLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// newSeededRules returns every route over stored data, and the log of the SQL
// its requests run.
func newSeededRules(t *testing.T) (*InvestigationService, *httprouter.Router, ruleFixture, *statementLog) {
	t.Helper()
	pool := dbtest.NewMigratedPool(t)
	f := seedRuleFixture(t, pool)
	log := &statementLog{}
	config := pool.Config()
	config.ConnConfig.Tracer = log
	traced, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(traced.Close)
	s, router := newRulesRouter(t, traced)
	return s, router, f, log
}

// getBody returns the decoded body of a 200 response.
func getBody(t *testing.T, router http.Handler, target string) (map[string]any, http.Header) {
	t.Helper()
	rec := send(t, router, http.MethodGet, target, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status = %d, want 200; body %s", target, rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: decode body: %v", target, err)
	}
	return body, rec.Header()
}

// itemsOf returns body's items, which must be an array and not null.
func itemsOf(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("items = %v, want an array", body["items"])
	}
	items := make([]map[string]any, len(raw))
	for i, item := range raw {
		items[i] = item.(map[string]any)
	}
	return items
}

// linksOf returns the links object of a resource.
func linksOf(resource map[string]any) map[string]string {
	out := map[string]string{}
	raw, _ := resource["links"].(map[string]any)
	for name, value := range raw {
		out[name], _ = value.(string)
	}
	return out
}

// resourceLinks returns every link the resources in body carry, by name. For a
// list these are its items' links, and otherwise the body's own.
func resourceLinks(t *testing.T, body map[string]any, list bool) map[string][]string {
	t.Helper()
	resources := []map[string]any{body}
	if list {
		resources = itemsOf(t, body)
	}
	out := map[string][]string{}
	for _, resource := range resources {
		for name, target := range linksOf(resource) {
			out[name] = append(out[name], target)
		}
	}
	return out
}

func includeAll(c routeCase) string {
	return addQuery(c.url, "include="+strings.Join(c.include, ","))
}

func TestSharedRules_Success(t *testing.T) {
	s, router, f, _ := newSeededRules(t)
	server := httptest.NewServer(router)
	defer server.Close()

	eachRoute(t, s, f, func(t *testing.T, path string, c routeCase) {
		body, header := getBody(t, router, c.url)
		if got := header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := linksOf(body)["self"]; got != c.url {
			t.Errorf("links.self = %q, want %q", got, c.url)
		}
		if c.list {
			if len(itemsOf(t, body)) == 0 {
				t.Error("items is empty; add rows for this list in seedRuleFixture")
			}
			for _, name := range []string{"count", "total", "total_count"} {
				if _, ok := body[name]; ok {
					t.Errorf("list has %s; collections carry no total", name)
				}
			}
		} else if _, ok := body["items"]; ok {
			t.Error("body has items, but its case says it is not a list")
		}
		if _, ok := body["included"]; ok {
			t.Error("included is present without include")
		}

		tag := header.Get("ETag")
		if !regexp.MustCompile(`^"[^"]+"$`).MatchString(tag) {
			t.Errorf("ETag = %q, want a strong validator", tag)
		}
		cached := send(t, router, http.MethodGet, c.url, map[string]string{"If-None-Match": tag})
		if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 {
			t.Errorf("matching If-None-Match: status = %d with %d bytes, want an empty 304", cached.Code, cached.Body.Len())
		}
		if rec := send(t, router, http.MethodGet, c.url, map[string]string{"If-None-Match": `"other"`}); rec.Code != http.StatusOK {
			t.Errorf("other If-None-Match: status = %d, want 200", rec.Code)
		}

		want := "private, max-age=45"
		if c.unchanging {
			want = "private, max-age=86400"
		}
		if got := header.Get("Cache-Control"); got != want {
			t.Errorf("Cache-Control = %q, want %q", got, want)
		}

		auth := map[string]string{"Authorization": "Bearer " + testToken}
		get, _ := sendRequestWithHeaders(t, http.MethodGet, server.URL+c.url, auth)
		head, headBody := sendRequestWithHeaders(t, http.MethodHead, server.URL+c.url, auth)
		get.Header.Del("Date")
		head.Header.Del("Date")
		if head.StatusCode != http.StatusOK || len(headBody) != 0 || !reflect.DeepEqual(head.Header, get.Header) {
			t.Errorf("HEAD: status %d, %d bytes, headers %v; want 200, no body and GET's headers %v",
				head.StatusCode, len(headBody), head.Header, get.Header)
		}
	})
}

func TestSharedRules_NotFound(t *testing.T) {
	s, router, f, _ := newSeededRules(t)
	eachRoute(t, s, f, func(t *testing.T, path string, c routeCase) {
		_, name, ok := withPathValue(path, c.url, "")
		if !ok {
			return
		}
		value := "999999999"
		if name == "anomaly_code" || name == "scheme_version" {
			value = "no-such-value"
		}
		target, _, _ := withPathValue(path, c.url, value)
		wantProblem(t, send(t, router, http.MethodGet, target, nil), http.StatusNotFound)
	})
}

// forbiddenNames claim more than Watchdog knows: OBA reports what it could not
// match, never why, or that it was fixed.
var forbiddenNames = []string{"resolved", "fixed", "matched", "new", "first_time"}

// checkFields checks the names and times in a decoded value.
func checkFields(t *testing.T, at string, value any) {
	t.Helper()
	snake := regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	timeLike := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[T ]`)
	switch v := value.(type) {
	case map[string]any:
		for name, child := range v {
			where := at + "." + name
			if name == "included" {
				// Its keys are URLs, and TestSharedRules_Include checks that
				// its values are the same as the resources themselves.
				continue
			}
			if !snake.MatchString(name) {
				t.Errorf("%s is not snake_case", where)
			}
			if slices.Contains(forbiddenNames, name) {
				t.Errorf("%s uses a name the API never uses", where)
			}
			if text, ok := child.(string); ok {
				if strings.HasSuffix(name, "_date") {
					if _, err := time.Parse(time.DateOnly, text); err != nil {
						t.Errorf("%s = %q, want YYYY-MM-DD", where, text)
					}
				} else if strings.HasSuffix(name, "_at") || timeLike.MatchString(text) {
					if _, err := time.Parse(time.RFC3339Nano, text); err != nil || !strings.HasSuffix(text, "Z") {
						t.Errorf("%s = %q, want an RFC 3339 time in UTC", where, text)
					}
				}
			}
			checkFields(t, where, child)
		}
	case []any:
		for i, child := range v {
			checkFields(t, fmt.Sprintf("%s[%d]", at, i), child)
		}
	}
}

func TestSharedRules_Fields(t *testing.T) {
	s, router, f, _ := newSeededRules(t)
	eachRoute(t, s, f, func(t *testing.T, path string, c routeCase) {
		body, _ := getBody(t, router, c.url)
		checkFields(t, "body", body)
	})
}

// TestSharedRules_Links follows every link, so a link to a resource or a
// filter that doesn't exist is noticed.
func TestSharedRules_Links(t *testing.T) {
	s, router, f, _ := newSeededRules(t)
	// The items of these lists are not resources: no route serves one alone.
	withoutSelf := map[string]bool{
		"/v1/episode-counts":                                      true,
		"/v1/unmatched-stop-clusters":                             true,
		"/v1/unmatched-stop-episodes/:episode_id/static-contexts": true,
		"/v1/unmatched-trip-episodes/:episode_id/static-contexts": true,
		"/v1/static-gtfs-sources/:source_id/versions":             true,
	}
	eachRoute(t, s, f, func(t *testing.T, path string, c routeCase) {
		body, _ := getBody(t, router, c.url)
		targets := resourceLinks(t, body, c.list)
		if c.list && !withoutSelf[path] {
			for i, item := range itemsOf(t, body) {
				if linksOf(item)["self"] == "" {
					t.Errorf("items[%d] has no links.self", i)
				}
			}
		}
		for name, target := range linksOf(body) {
			targets[name] = append(targets[name], target)
		}
		for name, urls := range targets {
			for _, target := range urls {
				rec := send(t, router, http.MethodGet, target, nil)
				// The root links to collections that need a parameter, which
				// the client adds.
				if path == "/v1/investigation" && rec.Code == http.StatusBadRequest {
					continue
				}
				if rec.Code != http.StatusOK {
					t.Errorf("links.%s = %s: status = %d, want 200", name, target, rec.Code)
				}
			}
		}
	})
}

// singleResource reports whether target is the URL of one resource, and not of
// a collection.
func singleResource(s *InvestigationService, target string) bool {
	got := strings.Split(strings.Split(target, "?")[0], "/")
	for _, r := range s.routes() {
		parts := strings.Split(r.path, "/")
		if len(parts) != len(got) || !strings.HasPrefix(parts[len(parts)-1], ":") {
			continue
		}
		if slices.EqualFunc(parts, got, func(part, value string) bool {
			return part == value || strings.HasPrefix(part, ":")
		}) {
			return true
		}
	}
	return false
}

func TestSharedRules_Include(t *testing.T) {
	s, router, f, _ := newSeededRules(t)
	eachRoute(t, s, f, func(t *testing.T, path string, c routeCase) {
		plain, _ := getBody(t, router, c.url)
		targets := resourceLinks(t, plain, c.list)

		// Which names are accepted follows from the links: every link to one
		// resource, and the two collections that belong to one episode.
		want := []string{}
		for name, urls := range targets {
			if name == "self" {
				continue
			}
			if name == "static_contexts" || name == "evidence" || singleResource(s, urls[0]) {
				want = append(want, name)
				continue
			}
			wantInvalidParam(t, send(t, router, http.MethodGet, addQuery(c.url, "include="+name), nil), "include")
		}
		slices.Sort(want)
		if !slices.Equal(want, slices.Sorted(slices.Values(c.include))) {
			t.Errorf("the links that can be included are %v, but the case lists %v", want, c.include)
		}

		for _, name := range c.include {
			body, header := getBody(t, router, addQuery(c.url, "include="+name))
			if got, want := header.Get("Cache-Control"), "private, max-age=45"; got != want {
				t.Errorf("include=%s: Cache-Control = %q, want %q", name, got, want)
			}
			included, ok := body["included"].(map[string]any)
			if !ok {
				t.Errorf("include=%s: included = %v, want an object", name, body["included"])
				continue
			}
			if got, want := slices.Sorted(maps.Keys(included)), distinct(targets[name]); !slices.Equal(got, want) {
				t.Errorf("include=%s: included has %v, want %v", name, got, want)
			}
			for target, resource := range included {
				if direct, _ := getBody(t, router, target); !reflect.DeepEqual(resource, direct) {
					t.Errorf("include=%s: %s = %v, want the same as GET returns: %v", name, target, resource, direct)
				}
			}
			// include must not change the resource itself.
			delete(body, "included")
			delete(body["links"].(map[string]any), "self")
			without, _ := getBody(t, router, c.url)
			delete(without["links"].(map[string]any), "self")
			if !reflect.DeepEqual(body, without) {
				t.Errorf("include=%s changed the resource:\n%v\nwant\n%v", name, body, without)
			}
		}
	})
}

func distinct(values []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(values)))
}

func TestSharedRules_Paging(t *testing.T) {
	s, router, f, _ := newSeededRules(t)
	eachRoute(t, s, f, func(t *testing.T, path string, c routeCase) {
		if !c.paged {
			return
		}
		all, _ := getBody(t, router, addQuery(c.url, "page_size=200"))
		if next, ok := linksOf(all)["next"]; ok {
			t.Errorf("links.next = %q on the last page, want none", next)
		}
		want := itemsOf(t, all)
		if len(want) < 2 {
			t.Fatalf("the fixture has %d items, want at least 2", len(want))
		}

		var got []map[string]any
		target := addQuery(c.url, "page_size=1")
		for i := range want {
			page, _ := getBody(t, router, target)
			items := itemsOf(t, page)
			if len(items) != 1 {
				t.Fatalf("page %d has %d items, want page_size=1 to give 1", i+1, len(items))
			}
			got = append(got, items...)
			next, ok := linksOf(page)["next"]
			if last := i == len(want)-1; ok == last {
				t.Fatalf("page %d of %d: links.next = %q, want it on every page but the last", i+1, len(want), next)
			}
			if !ok {
				break
			}
			if u, err := url.Parse(next); err != nil || u.Query().Get("page_size") != "1" {
				t.Fatalf("links.next = %q, want it to keep page_size", next)
			}
			target = next
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("following links.next gave %v, want %v", got, want)
		}
	})
}

// TestSharedRules_Transaction checks that a request reads everything, included
// resources too, in one read-only transaction.
func TestSharedRules_Transaction(t *testing.T) {
	s, router, f, log := newSeededRules(t)
	eachRoute(t, s, f, func(t *testing.T, path string, c routeCase) {
		target := c.url
		if len(c.include) > 0 {
			target = includeAll(c)
		}
		log.statements, log.conns = nil, nil
		getBody(t, router, target)
		if path == "/v1/investigation" {
			if len(log.statements) != 0 {
				t.Errorf("the root ran %q, want no SQL", log.statements)
			}
			return
		}
		if len(log.statements) < 3 {
			t.Fatalf("statements = %q, want a transaction with at least one query", log.statements)
		}
		first, last := log.statements[0], log.statements[len(log.statements)-1]
		if first != "begin isolation level repeatable read read only" || last != "commit" {
			t.Errorf("the request ran from %q to %q, want one read-only repeatable read transaction", first, last)
		}
		for _, statement := range log.statements[1 : len(log.statements)-1] {
			if strings.HasPrefix(statement, "begin") || statement == "commit" || statement == "rollback" {
				t.Errorf("%q inside the request's transaction, want only queries", statement)
			}
		}
		for i, conn := range log.conns {
			if conn != log.conns[0] {
				t.Errorf("%q ran on another connection, outside the request's transaction", log.statements[i])
			}
		}
	})
}
