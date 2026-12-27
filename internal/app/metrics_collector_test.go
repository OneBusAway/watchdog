package app

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

func TestMetricsEndpoint(t *testing.T) {
	// Create a new instance of our application
	app := newTestApplication(t)

	// Register the metric without starting the collection routine
	metrics.ObaApiStatus.WithLabelValues("Test Server", "https://test.example.com/current-time.json").Set(1)
	// Create a test server
	ctx := context.Background()
	ts := httptest.NewServer(app.Routes(ctx))
	defer ts.Close()
	// Make a request to the metrics endpoint
	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Check status code
	if resp.StatusCode != http.StatusOK {
		t.Errorf("want %d; got %d", http.StatusOK, resp.StatusCode)
	}
	// Check that the response contains our metric
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(body), "oba_api_status") {
		t.Error("metrics response doesn't contain oba_api_status metric")
	}
}

func TestCollectMetricsForServer(t *testing.T) {
	app := newTestApplication(t)

	prometheus.DefaultRegisterer = prometheus.NewRegistry()

	testServer := app.ConfigService.Config.Servers[0]

	app.CollectMetricsForServer(context.Background(), testServer)

	getMetricsForTesting(t, metrics.ObaApiStatus)
}

// A freshness timestamp should not be emitted when no GTFS-RT feeds are configured.
func TestAgencyScopeGtfsRtFreshnessNotSetWithoutFeeds(t *testing.T) {
	app := newTestApplication(t)

	obaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "current-time") {
			_, _ = w.Write([]byte(`{"code":200,"currentTime":1234567890000,"text":"OK","version":2,"data":{"entry":{"readableTime":"Test Time"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":[]}}}`))
	}))
	defer obaServer.Close()

	server := models.ObaServer{
		ServerName: "empty-feeds",
		AgencyName: "Empty Feeds",
		AgencyID:   "agency-empty-feeds",
		ObaBaseURL: obaServer.URL,
		ObaApiKey:  "test-key",
	}

	app.CollectMetricsForServer(context.Background(), server)

	serverURL := utils.SanitizeServerURL(obaServer.URL)
	if got := seriesCount(metrics.GtfsRtLastSuccessfulFetch, prometheus.Labels{
		"agency_id":  server.AgencyID,
		"server_url": serverURL,
	}); got != 0 {
		t.Fatalf("expected no GTFS-RT freshness series for a server with no feeds, got %d", got)
	}
}

func TestCollectVehicleMetricsIsStandalone(t *testing.T) {
	// collectVehicleMetrics should be safe to invoke independently of the
	// pre-RT steps (server-ping, FetchObaAPIMetrics, etc.). This is the
	// shared helper server-mode calls once per tick, after the RT feed has
	// been fetched for the whole server.
	app := newTestApplication(t)
	testServer := app.ConfigService.Config.Servers[0]

	// No panic, no error path requiring GTFS-RT data we haven't fetched.
	app.collectVehicleMetrics(context.Background(), testServer, nil, app.MetricsService.RouteAgencyIndex)
}

// Agency-scoped entries must fetch their own GTFS-RT feed as part of the
// pipeline. Regression test: when the RT fetch was dropped from the
// agency-mode path, nothing populated the realtime store, so every RT-derived
// metric silently errored on every tick with "no GTFS-RT data available".
func TestAgencyScopeFetchesRealtimeFeed(t *testing.T) {
	app := newTestApplication(t)

	rtData := readTestFixture(t, "../../testdata/gtfs_rt_feed_vehicles.pb")
	var hits int32
	rtServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		// #nosec G104
		w.Write(rtData)
	}))
	defer rtServer.Close()

	// The pipeline gates on a successful server ping, so stand up a stub OBA
	// server that answers current-time.json (and metrics.json) before the RT
	// step is reached.
	obaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "current-time") {
			// #nosec G104
			w.Write([]byte(`{"code":200,"currentTime":1234567890000,"text":"OK","version":2,"data":{"entry":{"readableTime":"Test Time"}}}`))
			return
		}
		// #nosec G104
		w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["test-agency"]}}}`))
	}))
	defer obaServer.Close()

	server := app.ConfigService.Config.Servers[0]
	server.ObaBaseURL = obaServer.URL
	server.GtfsRTFeeds = []models.GtfsRTFeed{{VehiclePositionURL: rtServer.URL}}
	// A scoped RT fetch requires an attribution snapshot. This empty snapshot is
	// enough to verify that an empty filtered result is still published.
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), nil, nil, map[string]string{"test-agency": "Test Agency"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	if _, ok := scope.(config.AgencyScope); !ok {
		t.Fatalf("expected an AgencyScope for an entry with agency_id, got %T", scope)
	}

	app.collectForScope(context.Background(), context.Background(), server, scope)

	if atomic.LoadInt32(&hits) == 0 {
		t.Fatal("agency-mode collection never fetched the GTFS-RT feed")
	}
	if app.GtfsService.RealtimeStore.Get(server.ServerKey()) == nil {
		t.Fatalf("expected realtime data to be stored under %s", server.ServerKey())
	}
}

// Agency-scoped freshness must be tracked independently when multiple
// agencies share the same OBA server URL.
func TestAgencyScopeGtfsRtFreshnessIsPerAgency(t *testing.T) {
	app := newTestApplication(t)

	rtData := readTestFixture(t, "../../testdata/gtfs_rt_feed_vehicles.pb")
	rtServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(rtData)
	}))
	defer rtServer.Close()

	obaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "current-time") {
			_, _ = w.Write([]byte(`{"code":200,"currentTime":1234567890000,"text":"OK","version":2,"data":{"entry":{"readableTime":"Test Time"}}}`))
			return
		}

		_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":[]}}}`))
	}))
	defer obaServer.Close()

	servers := []models.ObaServer{
		{
			ServerName: "multi",
			AgencyName: "Agency A",
			AgencyID:   "agency-a",
			ObaBaseURL: obaServer.URL,
			GtfsRTFeeds: []models.GtfsRTFeed{
				{VehiclePositionURL: rtServer.URL},
			},
		},
		{
			ServerName: "multi",
			AgencyName: "Agency B",
			AgencyID:   "agency-b",
			ObaBaseURL: obaServer.URL,
			GtfsRTFeeds: []models.GtfsRTFeed{
				{VehiclePositionURL: rtServer.URL},
			},
		},
	}

	for _, server := range servers {
		app.CollectMetricsForServer(context.Background(), server)
	}

	serverURL := utils.SanitizeServerURL(obaServer.URL)

	if got := seriesCount(metrics.GtfsRtLastSuccessfulFetch, prometheus.Labels{
		"server_url": serverURL,
	}); got != 2 {
		t.Fatalf("expected 2 GTFS-RT freshness series, got %d", got)
	}

	for _, agency := range servers {
		if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, map[string]string{
			"agency_id":   agency.AgencyID,
			"agency_name": agency.AgencyName,
			"server_name": agency.ServerName,
			"server_url":  serverURL,
		}); !found {
			t.Fatalf("missing GTFS-RT freshness series for %s", agency.AgencyID)
		}
	}
}

// A successful fetch for one agency must not refresh freshness for another
// agency sharing the same OBA server URL.
func TestAgencyScopeGtfsRtFreshnessNotRefreshedByAnotherAgency(t *testing.T) {
	app := newTestApplication(t)

	rtData := readTestFixture(t, "../../testdata/gtfs_rt_feed_vehicles.pb")

	var rtCalls atomic.Int32
	rtServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rtCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(rtData)
			return
		}

		http.Error(w, "GTFS-RT fetch failed", http.StatusInternalServerError)
	}))
	defer rtServer.Close()

	obaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if strings.Contains(r.URL.Path, "current-time") {
			_, _ = w.Write([]byte(`{"code":200,"currentTime":1234567890000,"text":"OK","version":2,"data":{"entry":{"readableTime":"Test Time"}}}`))
			return
		}

		_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":[]}}}`))
	}))
	defer obaServer.Close()

	servers := []models.ObaServer{
		{
			ServerName: "multi",
			AgencyName: "Agency A",
			AgencyID:   "agency-a",
			ObaBaseURL: obaServer.URL,
			GtfsRTFeeds: []models.GtfsRTFeed{
				{VehiclePositionURL: rtServer.URL},
			},
		},
		{
			ServerName: "multi",
			AgencyName: "Agency B",
			AgencyID:   "agency-b",
			ObaBaseURL: obaServer.URL,
			GtfsRTFeeds: []models.GtfsRTFeed{
				{VehiclePositionURL: rtServer.URL},
			},
		},
	}

	for _, server := range servers {
		app.CollectMetricsForServer(context.Background(), server)
	}

	serverURL := utils.SanitizeServerURL(obaServer.URL)

	if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, map[string]string{
		"agency_id":   "agency-a",
		"agency_name": "Agency A",
		"server_name": "multi",
		"server_url":  serverURL,
	}); !found {
		t.Fatal("expected freshness series for successfully fetched agency")
	}

	if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, map[string]string{
		"agency_id":   "agency-b",
		"agency_name": "Agency B",
		"server_name": "multi",
		"server_url":  serverURL,
	}); found {
		t.Fatal("expected no freshness series for failed agency fetch")
	}
}

// Server mode should fetch /api/where/metrics.json once per tick.
// The parsed response is reused by each OBA-reported agency's
// FetchObaAPIMetrics call.
func TestServerScopeFetchesMetricsOncePerTick(t *testing.T) {
	rtData := readTestFixture(t, "../../testdata/gtfs_rt_feed_vehicles.pb")
	var mu sync.Mutex
	metricsCalls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vehicles.pb":
			w.Header().Set("Content-Type", "application/octet-stream")

			w.Write(rtData)
		case "/api/where/metrics.json":
			mu.Lock()
			metricsCalls++
			n := metricsCalls
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			// Only the first response carries real data. If any agency
			// refetched instead of reading the threaded response, it would see
			// an empty agencyIDs list and record nothing, failing the gauge
			// assertions below.
			if n > 1 {
				w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":[],"realtimeRecordsTotal":{}}}}`))
				return
			}
			w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a","agency-b"],"realtimeRecordsTotal":{"agency-a":1,"agency-b":2}}}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	baseURL := ts.URL

	server := models.ObaServer{
		ServerName:  "multi",
		ObaBaseURL:  baseURL,
		ObaApiKey:   "test-key",
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: baseURL + "/vehicles.pb"}},
	}

	wholeWorld := geo.BoundingBox{MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180}
	for _, agencyID := range []string{"agency-a", "agency-b"} {
		key := models.ServerKey(baseURL, agencyID)
		app.GtfsService.StaticStore.Set(key, &models.StaticData{})
		app.GtfsService.BoundingBoxStore.Set(key, wholeWorld)
	}
	app.GtfsService.BoundingBoxStore.Set(server.ServerKey(), wholeWorld)

	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{
		"route-a": "agency-a",
		"route-b": "agency-b",
	}, nil, nil)

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	if _, ok := scope.(config.ServerScope); !ok {
		t.Fatalf("expected a ServerScope for an entry without agency_id, got %T", scope)
	}

	app.collectForScope(context.Background(), context.Background(), server, scope)

	mu.Lock()
	got := metricsCalls
	mu.Unlock()
	if got != 1 {
		t.Fatalf("expected exactly 1 request to /api/where/metrics.json per tick, got %d", got)
	}
	serverURL := utils.SanitizeServerURL(baseURL)
	for agencyID, want := range map[string]float64{"agency-a": 1, "agency-b": 2} {
		value, found := gaugeValueFor(metrics.ObaRealtimeRecords, map[string]string{
			"agency_id":  agencyID,
			"server_url": serverURL,
		})
		if !found {
			t.Fatalf("no oba_realtime_records_count series for %s; the threaded response was not used", agencyID)
		}
		if value != want {
			t.Fatalf("%s: expected %v from the threaded response, got %v", agencyID, want, value)
		}
	}
}

func TestServerScopeGtfsRtFreshnessNotSetWithoutFeeds(t *testing.T) {
	app := newTestApplication(t)

	obasServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if strings.Contains(r.URL.Path, "metrics.json") {
			_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a"]}}}`))
			return
		}
		if strings.Contains(r.URL.Path, "current-time") {
			_, _ = w.Write([]byte(`{"code":200,"currentTime":1234567890000,"text":"OK","version":2,"data":{"entry":{"readableTime":"Test Time"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a"]}}}`))
	}))
	defer obasServer.Close()

	server := models.ObaServer{
		ServerName: "empty-feeds",
		ObaBaseURL: obasServer.URL,
		ObaApiKey:  "test-key",
	}

	key := models.ServerKey(server.ObaBaseURL, "agency-a")

	app.GtfsService.StaticStore.Set(key, &models.StaticData{})
	app.GtfsService.RouteAgencyIndex.Replace(models.ServerKey(server.ObaBaseURL, ""), nil, nil, map[string]string{"agency-a": "Agency A"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	if _, ok := scope.(config.ServerScope); !ok {
		t.Fatalf("expected a ServerScope for an entry without agency_id, got %T", scope)
	}

	app.collectForScope(context.Background(), context.Background(), server, scope)

	serverURL := utils.SanitizeServerURL(obasServer.URL)

	if got := seriesCount(metrics.GtfsRtLastSuccessfulFetch, prometheus.Labels{
		"agency_id":  "",
		"server_url": serverURL,
	}); got != 0 {
		t.Fatalf("expected no GTFS-RT freshness series for a server with no feeds, got %d", got)
	}
}

// Removing all GTFS-RT feeds should retire the existing freshness series.
func TestAgencyScopeGtfsRtFreshnessRemovedWhenFeedsRemoved(t *testing.T) {
	rtData := readTestFixture(t, "../../testdata/gtfs_rt_feed_vehicles.pb")
	obasServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vehicles.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(rtData)
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a"]}}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(obasServer.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)

	server := models.ObaServer{
		ServerName:  "agency-a",
		AgencyID:    "agency-a",
		AgencyName:  "Agency A",
		ObaBaseURL:  obasServer.URL,
		ObaApiKey:   "test-key",
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: obasServer.URL + "/vehicles.pb"}},
	}

	key := server.ServerKey()
	app.GtfsService.StaticStore.Set(key, &models.StaticData{})
	app.GtfsService.BoundingBoxStore.Set(key, geo.BoundingBox{
		MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180,
	})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	if _, ok := scope.(config.AgencyScope); !ok {
		t.Fatalf("expected an AgencyScope, got %T", scope)
	}

	app.collectForScope(context.Background(), context.Background(), server, scope)

	serverURL := utils.SanitizeServerURL(obasServer.URL)
	labels := map[string]string{
		"agency_id":   "agency-a",
		"agency_name": "Agency A",
		"server_name": "agency-a",
		"server_url":  serverURL,
	}

	if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, labels); !found {
		t.Fatal("expected freshness series after successful GTFS-RT fetch")
	}

	server.GtfsRTFeeds = nil
	app.collectForScope(context.Background(), context.Background(), server, scope)

	if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, labels); found {
		t.Fatal("expected freshness series to be removed after GTFS-RT feeds were removed")
	}
}

// Removing all GTFS-RT feeds should retire the existing server-scoped freshness series.
func TestServerScopeGtfsRtFreshnessRemovedWhenFeedsRemoved(t *testing.T) {
	rtData := readTestFixture(t, "../../testdata/gtfs_rt_feed_vehicles.pb")
	obasServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vehicles.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(rtData)
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a"]}}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(obasServer.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)

	server := models.ObaServer{
		ServerName:  "server-scope",
		ObaBaseURL:  obasServer.URL,
		ObaApiKey:   "test-key",
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: obasServer.URL + "/vehicles.pb"}},
	}

	wholeWorld := geo.BoundingBox{
		MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180,
	}
	key := models.ServerKey(obasServer.URL, "agency-a")
	app.GtfsService.StaticStore.Set(key, &models.StaticData{})
	app.GtfsService.BoundingBoxStore.Set(key, wholeWorld)
	app.GtfsService.BoundingBoxStore.Set(server.ServerKey(), wholeWorld)
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{
		"route-a": "agency-a",
	}, nil, nil)

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	if _, ok := scope.(config.ServerScope); !ok {
		t.Fatalf("expected a ServerScope, got %T", scope)
	}

	app.collectForScope(context.Background(), context.Background(), server, scope)

	serverURL := utils.SanitizeServerURL(obasServer.URL)
	labels := map[string]string{
		"agency_id":   "",
		"agency_name": "",
		"server_name": "server-scope",
		"server_url":  serverURL,
	}

	if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, labels); !found {
		t.Fatal("expected freshness series after successful GTFS-RT fetch")
	}

	server.GtfsRTFeeds = nil
	app.collectForScope(context.Background(), context.Background(), server, scope)

	if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, labels); found {
		t.Fatal("expected freshness series to be removed after GTFS-RT feeds were removed")
	}
}

func TestServerScopeRetiresVehicleStateWhenNoAgencyIsReported(t *testing.T) {
	var rtCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/vehicles.pb":
			rtCalls.Add(1)
		case "/api/where/metrics.json":
			_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":[],"realtimeRecordsTotal":{}}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)

	app := newTestApplication(t)
	server := models.ObaServer{
		ServerName: "multi", ObaBaseURL: ts.URL,
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: ts.URL + "/vehicles.pb"}},
	}
	agency := serverForAgency(server, "agency-a", "Agency A")
	app.GtfsService.StaticStore.Set(agency.ServerKey(), &models.StaticData{})
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{"route-a": agency.AgencyID}, nil, map[string]string{agency.AgencyID: agency.AgencyName})

	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	// The metric vectors are process-global and httptest ports can be reused,
	// so an earlier test may have left series under this server_url. Clear
	// them first so the assertions below only see what this test seeded.
	for _, vec := range []*prometheus.GaugeVec{
		metrics.RealtimeVehiclePositions, metrics.TrackedVehiclesGauge,
		metrics.AgencyActiveVehiclesGauge, metrics.ObaVehiclesLastSuccessfulFetch,
		metrics.GtfsRtUnattributedVehicles, metrics.GtfsRtUnattributedVehiclesByReason,
		metrics.GtfsRtUnattributedVehicleCandidateAssociations,
	} {
		vec.DeletePartialMatch(prometheus.Labels{"server_url": serverURL})
	}
	metrics.RealtimeVehiclePositions.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(4)
	metrics.TrackedVehiclesGauge.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(4)
	metrics.AgencyActiveVehiclesGauge.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(4)
	metrics.ObaVehiclesLastSuccessfulFetch.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(123)
	metrics.GtfsRtUnattributedVehicles.WithLabelValues(server.ServerName, serverURL).Set(2)
	metrics.GtfsRtUnattributedVehiclesByReason.WithLabelValues(server.ServerName, serverURL, string(gtfs.AttributionAmbiguousIdentifier)).Set(2)
	metrics.GtfsRtUnattributedVehicleCandidateAssociations.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(2)
	app.MetricsService.VehicleLastSeen.Set(agency.ServerKey(), "0", "vehicle-a", metrics.LastSeen{
		VehicleID: "vehicle-a", FeedID: "0", AgencyID: agency.AgencyID, AgencyName: agency.AgencyName,
		ServerName: server.ServerName, ServerURL: serverURL,
	})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	app.collectForScope(context.Background(), context.Background(), server, scope)

	if rtCalls.Load() != 0 {
		t.Fatalf("GTFS-RT fetched with no reported agencies: %d", rtCalls.Load())
	}
	if got := app.MetricsService.VehicleLastSeen.Count(agency.ServerKey()); got != 0 {
		t.Fatalf("inactive agency retained %d vehicles", got)
	}
	for _, vec := range []*prometheus.GaugeVec{metrics.RealtimeVehiclePositions, metrics.TrackedVehiclesGauge} {
		if value, found := gaugeValueFor(vec, map[string]string{"agency_id": agency.AgencyID, "server_url": serverURL}); !found || value != 0 {
			t.Fatalf("inactive agency gauge = %v, found=%t", value, found)
		}
	}
	for _, vec := range []prometheus.Collector{metrics.AgencyActiveVehiclesGauge, metrics.ObaVehiclesLastSuccessfulFetch} {
		if got := seriesCount(vec, prometheus.Labels{"agency_id": agency.AgencyID, "server_url": serverURL}); got != 0 {
			t.Fatalf("inactive agency retained stale OBA vehicle series: %d", got)
		}
	}
	for _, vec := range []prometheus.Collector{
		metrics.GtfsRtUnattributedVehicles,
		metrics.GtfsRtUnattributedVehiclesByReason,
		metrics.GtfsRtUnattributedVehicleCandidateAssociations,
	} {
		if got := seriesCount(vec, prometheus.Labels{"server_url": serverURL}); got != 0 {
			t.Fatalf("stale attribution diagnostics survived: %d", got)
		}
	}
}

func TestServerScopePreservesVehicleStateWhenCoverageProbeFails(t *testing.T) {
	var rtCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/vehicles.pb":
			rtCalls.Add(1)
		case "/api/where/metrics.json":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)

	app := newTestApplication(t)
	server := models.ObaServer{
		ServerName:  "multi",
		ObaBaseURL:  ts.URL,
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: ts.URL + "/vehicles.pb"}},
	}
	agency := serverForAgency(server, "agency-a", "Agency A")
	app.GtfsService.StaticStore.Set(agency.ServerKey(), &models.StaticData{})
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{"route-a": agency.AgencyID}, nil, map[string]string{agency.AgencyID: agency.AgencyName})
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	metrics.RealtimeVehiclePositions.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(4)
	app.MetricsService.VehicleLastSeen.Set(agency.ServerKey(), "0", "vehicle-a", metrics.LastSeen{VehicleID: "vehicle-a", FeedID: "0"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	app.collectForScope(context.Background(), context.Background(), server, scope)

	if rtCalls.Load() != 0 {
		t.Fatalf("GTFS-RT fetched after failed coverage probe: %d", rtCalls.Load())
	}
	if got := app.MetricsService.VehicleLastSeen.Count(agency.ServerKey()); got != 1 {
		t.Fatalf("failed coverage probe retired vehicle state: %d", got)
	}
	if value, found := gaugeValueFor(metrics.RealtimeVehiclePositions, map[string]string{"agency_id": agency.AgencyID, "server_url": serverURL}); !found || value != 4 {
		t.Fatalf("failed coverage probe changed vehicle gauge: %v, found=%t", value, found)
	}
}

func TestServerScopePreservesVehicleStateWhenCoverageResponseIsIncomplete(t *testing.T) {
	var rtCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/vehicles.pb":
			rtCalls.Add(1)
		case "/api/where/metrics.json":
			// HTTP and application status are successful, but the agency list
			// is absent. This must not be interpreted as an empty agency set.
			_, _ = w.Write([]byte(`{"code":200,"data":{"entry":{}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)

	app := newTestApplication(t)
	server := models.ObaServer{
		ServerName:  "multi",
		ObaBaseURL:  ts.URL,
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: ts.URL + "/vehicles.pb"}},
	}
	agency := serverForAgency(server, "agency-a", "Agency A")
	app.GtfsService.StaticStore.Set(agency.ServerKey(), &models.StaticData{})
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{"route-a": agency.AgencyID}, nil, map[string]string{agency.AgencyID: agency.AgencyName})
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	metrics.RealtimeVehiclePositions.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(4)
	metrics.GtfsStaticAgencyReportedByOBA.WithLabelValues(agency.AgencyID, agency.AgencyName, server.ServerName, serverURL).Set(1)
	app.MetricsService.VehicleLastSeen.Set(agency.ServerKey(), "0", "vehicle-a", metrics.LastSeen{VehicleID: "vehicle-a", FeedID: "0"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	app.collectForScope(context.Background(), context.Background(), server, scope)

	if rtCalls.Load() != 0 {
		t.Fatalf("GTFS-RT fetched after incomplete coverage response: %d", rtCalls.Load())
	}
	if got := app.MetricsService.VehicleLastSeen.Count(agency.ServerKey()); got != 1 {
		t.Fatalf("incomplete coverage response retired vehicle state: %d", got)
	}
	if value, found := gaugeValueFor(metrics.RealtimeVehiclePositions, map[string]string{"agency_id": agency.AgencyID, "server_url": serverURL}); !found || value != 4 {
		t.Fatalf("incomplete coverage response changed vehicle gauge: %v, found=%t", value, found)
	}
	if value, found := gaugeValueFor(metrics.GtfsStaticAgencyReportedByOBA, map[string]string{"agency_id": agency.AgencyID, "server_url": serverURL}); !found || value != 1 {
		t.Fatalf("incomplete coverage response changed reported-agency gauge: %v, found=%t", value, found)
	}
}

// A failed /metrics.json probe means coverage is unknown, not empty. Treating
// it as an empty backend set would read every local agency as Watchdog-only and
// start a static refresh campaign on each probe outage.
func TestServerScopeFailedCoverageProbeDoesNotRefreshStatic(t *testing.T) {
	var probeUp atomic.Bool
	var staticCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/static.zip":
			staticCalls.Add(1)
			http.NotFound(w, r)
		case "/api/where/metrics.json":
			if !probeUp.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-b"],"realtimeRecordsTotal":{}}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	app := newTestApplication(t)
	server := models.ObaServer{ServerName: "multi", ObaBaseURL: ts.URL, GtfsStaticFeeds: []string{ts.URL + "/static.zip"}}
	agency := serverForAgency(server, "agency-a", "Agency A")
	snapshot := &models.StaticData{}
	app.GtfsService.StaticStore.Set(agency.ServerKey(), snapshot)
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{"route-a": agency.AgencyID}, nil, map[string]string{agency.AgencyID: agency.AgencyName})
	app.MetricsService.VehicleLastSeen.Set(agency.ServerKey(), "0", "vehicle-a", metrics.LastSeen{VehicleID: "vehicle-a", FeedID: "0"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	app.collectForScope(ctx, ctx, server, scope)

	// A started campaign downloads its feed right away; give it a moment.
	time.Sleep(200 * time.Millisecond)
	if got := staticCalls.Load(); got != 0 {
		t.Fatalf("failed coverage probe started a static refresh: %d feed downloads", got)
	}
	if got, ok := app.GtfsService.StaticStore.Get(agency.ServerKey()); !ok || got != snapshot {
		t.Fatal("failed coverage probe changed the agency's static snapshot")
	}
	if _, ok := app.GtfsService.StaticStore.GetRefreshState(server); ok {
		t.Fatal("failed coverage probe recorded a static refresh attempt")
	}
	if got := app.MetricsService.VehicleLastSeen.Count(agency.ServerKey()); got != 1 {
		t.Fatalf("failed coverage probe retired vehicle state: %d", got)
	}

	// Control: the same setup with a successful, disagreeing probe does start a
	// refresh, so the assertions above are not vacuous.
	probeUp.Store(true)
	app.collectForScope(ctx, ctx, server, scope)
	deadline := time.Now().Add(5 * time.Second)
	for staticCalls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a successful probe reporting a different agency set did not start a static refresh")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestServerScopeMismatchRefreshOutlivesCycle pins that a static refresh
// started by an agency-set mismatch runs under the long-lived campaign
// context, not the per-cycle context collectOnce cancels when it returns.
func TestServerScopeMismatchRefreshOutlivesCycle(t *testing.T) {
	// A minimal feed: parsing the full testdata bundle takes seconds under
	// -race, which is too close to the deadline below on a busy machine.
	zip := backendHashTestFeed(t)
	release := make(chan struct{})
	downloadStarted := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/static.zip":
			select {
			case downloadStarted <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zip)
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-b"],"realtimeRecordsTotal":{}}}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		ts.Close()
	})

	campaignCtx, cancelCampaign := context.WithCancel(context.Background())
	t.Cleanup(cancelCampaign)
	cycleCtx, cancelCycle := context.WithCancel(campaignCtx)
	defer cancelCycle()

	app := newTestApplication(t)
	server := models.ObaServer{ServerName: "multi", ObaBaseURL: ts.URL, GtfsStaticFeeds: []string{ts.URL + "/static.zip"}}
	agency := serverForAgency(server, "agency-a", "Agency A")
	app.GtfsService.StaticStore.Set(agency.ServerKey(), &models.StaticData{})
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{"route-a": agency.AgencyID}, nil, map[string]string{agency.AgencyID: agency.AgencyName})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	app.collectForScope(cycleCtx, campaignCtx, server, scope)
	// collectOnce cancels its cycle context as soon as the cycle returns.
	cancelCycle()

	select {
	case <-downloadStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("agency mismatch did not start a static refresh download")
	}
	releaseOnce.Do(func() { close(release) })

	deadline := time.Now().Add(10 * time.Second)
	for {
		if state, ok := app.GtfsService.StaticStore.GetRefreshState(server); ok && state.Success {
			return
		}
		if time.Now().After(deadline) {
			state, ok := app.GtfsService.StaticStore.GetRefreshState(server)
			t.Fatalf("mismatch refresh did not succeed after the cycle ended: state=%+v attempted=%v", state, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProbeReportedAgenciesValidatesAgencyCoverage(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantErr   string
		wantEmpty bool
	}{
		{
			name:    "missing agencyIDs",
			body:    `{"code":200,"data":{"entry":{}}}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "null agencyIDs",
			body:    `{"code":200,"data":{"entry":{"agencyIDs":null}}}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "non-success application code",
			body:    `{"code":500,"data":{"entry":{"agencyIDs":[]}}}`,
			wantErr: "unexpected OBA metrics response code: 500",
		},
		{
			name:      "explicit empty agencyIDs",
			body:      `{"code":200,"data":{"entry":{"agencyIDs":[]}}}`,
			wantEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer stub.Close()

			app := &Application{MetricsService: &metrics.MetricsService{Client: &http.Client{Timeout: 5 * time.Second}}}
			reported, decoded, _, err := app.probeReportedAgencies(context.Background(), models.ObaServer{
				ObaBaseURL: stub.URL,
				ObaApiKey:  "test-key",
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("probe error = %v, want error containing %q", err, tt.wantErr)
				}
				if reported != nil || decoded != nil {
					t.Fatalf("invalid response returned agency data: reported=%v decoded=%v", reported, decoded)
				}
				return
			}
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if tt.wantEmpty && (reported == nil || len(reported) != 0 || decoded == nil || decoded.Data.Entry.AgencyIDs == nil) {
				t.Fatalf("explicit empty agency list was not preserved: reported=%v decoded=%#v", reported, decoded)
			}
		})
	}
}

func TestProbeReportedAgencies_RedirectDoesNotForwardAPIKey(t *testing.T) {
	const apiKey = "SUPERSECRETOBAKEY"
	var gotReferer, gotRawQuery string
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Referer()
		gotRawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		_, _ = w.Write([]byte(`{"code":200,"data":{"entry":{"agencyIDs":["test-agency"]}}}`))
	}))
	defer destination.Close()

	var sourceSawKey bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceSawKey = r.URL.Query().Get("key") == apiKey
		http.Redirect(w, r, destination.URL+"/api/where/metrics.json", http.StatusFound)
	}))
	defer source.Close()

	app := &Application{
		MetricsService: &metrics.MetricsService{Client: &http.Client{Timeout: 5 * time.Second}},
	}
	reported, decoded, _, err := app.probeReportedAgencies(context.Background(), models.ObaServer{
		ObaBaseURL: source.URL,
		ObaApiKey:  apiKey,
		AgencyID:   "test-agency",
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !sourceSawKey {
		t.Fatal("first request did not receive the API key")
	}
	if !reported["test-agency"] || decoded == nil {
		t.Fatalf("reported agencies = %v, decoded nil = %v", reported, decoded == nil)
	}
	if strings.Contains(gotReferer, apiKey) || strings.Contains(gotReferer, "key=") {
		t.Fatalf("cross-origin Referer %q contains the API key", gotReferer)
	}
	if strings.Contains(gotRawQuery, apiKey) || strings.Contains(gotRawQuery, "key=") {
		t.Fatalf("cross-origin URL query %q contains the API key", gotRawQuery)
	}
}

func TestProbeReportedAgencies_TrimsTrailingSlashFromBaseURL(t *testing.T) {
	for _, suffix := range []string{"/", "/oba/"} {
		t.Run(suffix, func(t *testing.T) {
			var gotPath string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				if strings.Contains(gotPath, "//") {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				// #nosec G104
				_, _ = w.Write([]byte(`{"code":200,"data":{"entry":{"agencyIDs":["test-agency"]}}}`))
			}))
			defer ts.Close()

			app := &Application{
				MetricsService: &metrics.MetricsService{Client: ts.Client()},
			}
			reported, decoded, _, err := app.probeReportedAgencies(context.Background(), models.ObaServer{
				ObaBaseURL: ts.URL + suffix,
				ObaApiKey:  "k",
			})
			if err != nil {
				t.Fatalf("probe failed (requested path %q): %v", gotPath, err)
			}
			if !reported["test-agency"] || decoded == nil {
				t.Fatalf("reported = %v, decoded = %v", reported, decoded)
			}
			wantPath := strings.TrimRight(suffix, "/") + "/api/where/metrics.json"
			if gotPath != wantPath {
				t.Fatalf("request path = %q, want %q", gotPath, wantPath)
			}
		})
	}
}

func TestServerScopedBundleRemovalRetiresTelemetryAndMetrics(t *testing.T) {
	buildBundle := func(includeGone bool) []byte {
		agencies := "agency_id,agency_name,agency_url,agency_timezone\nkept,Kept Agency,https://kept.example,UTC\n"
		routes := "route_id,agency_id,route_short_name,route_type\nRKEPT,kept,K,3\n"
		trips := "route_id,service_id,trip_id\nRKEPT,WK,TKEPT\n"
		stopTimes := "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nTKEPT,08:00:00,08:00:00,S1,1\n"
		if includeGone {
			agencies += "gone,Gone Agency,https://gone.example,UTC\n"
			routes += "RGONE,gone,G,3\n"
			trips += "RGONE,WK,TGONE\n"
			stopTimes += "TGONE,08:00:00,08:00:00,S1,1\n"
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for name, content := range map[string]string{
			"agency.txt":     agencies,
			"routes.txt":     routes,
			"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nWK,1,1,1,1,1,1,1,20260101,20261231\n",
			"trips.txt":      trips,
			"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nS1,One,1,2\n",
			"stop_times.txt": stopTimes,
		} {
			f, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(f, content); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	var current atomic.Value
	current.Store(buildBundle(true))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(current.Load().([]byte))
	}))
	t.Cleanup(ts.Close)

	app := newEmptyApplication(t)
	server := models.ObaServer{
		ServerName:      "bundle-drop-server",
		ObaBaseURL:      ts.URL,
		GtfsStaticFeeds: []string{ts.URL + "/static.zip"},
	}
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{server})
	app.GtfsService.StaticStore.SetConfiguredServers([]models.ObaServer{server})

	app.GtfsService.DownloadGTFSBundles(context.Background(), []models.ObaServer{server}, 0)

	goneKey := models.ServerKey(ts.URL, "gone")
	keptKey := models.ServerKey(ts.URL, "kept")
	app.MetricsService.VehicleLastSeen.Set(goneKey, "0", "v-gone", metrics.LastSeen{
		VehicleID: "v-gone", FeedID: "0", AgencyID: "gone", AgencyName: "Gone Agency", ServerName: server.ServerName, ServerURL: ts.URL,
	})
	app.MetricsService.VehicleLastSeen.Set(keptKey, "0", "v-kept", metrics.LastSeen{
		VehicleID: "v-kept", FeedID: "0", AgencyID: "kept", AgencyName: "Kept Agency", ServerName: server.ServerName, ServerURL: ts.URL,
	})
	app.MetricsService.UnmatchedStopTracker.RecordLastSeen(goneKey, "gone", "Gone Agency", server.ServerName, ts.URL, "stop-gone", "Gone Stop", "1.000000", "2.000000")
	app.MetricsService.UnmatchedStopTracker.RecordClusterSeen(goneKey, "gone", "Gone Agency", server.ServerName, ts.URL, "station-gone", "cluster-gone", "1.000000", "2.000000")

	// Republish static bundle without "gone".
	current.Store(buildBundle(false))
	app.GtfsService.DownloadGTFSBundles(context.Background(), []models.ObaServer{server}, 0)

	if got := app.MetricsService.VehicleLastSeen.Count(goneKey); got != 0 {
		t.Fatalf("removed agency retained %d VehicleLastSeen entries", got)
	}
	if got := app.MetricsService.VehicleLastSeen.Count(keptKey); got != 1 {
		t.Fatalf("kept agency VehicleLastSeen count = %d, want 1", got)
	}
	app.MetricsService.UnmatchedStopTracker.Mu.RLock()
	_, hasGoneStops := app.MetricsService.UnmatchedStopTracker.Entries[goneKey]
	_, hasGoneClusters := app.MetricsService.UnmatchedStopTracker.Clusters[goneKey]
	app.MetricsService.UnmatchedStopTracker.Mu.RUnlock()
	if hasGoneStops || hasGoneClusters {
		t.Fatalf("removed agency retained UnmatchedStopTracker entries: stops=%v clusters=%v", hasGoneStops, hasGoneClusters)
	}
	if got := seriesCount(metrics.GtfsStaticStopsCount, prometheus.Labels{"server_url": ts.URL, "agency_id": "gone"}); got != 0 {
		t.Fatalf("removed agency retained GtfsStaticStopsCount series: %d", got)
	}
	if got := seriesCount(metrics.GtfsStaticStopsCount, prometheus.Labels{"server_url": ts.URL, "agency_id": "kept"}); got != 1 {
		t.Fatalf("kept agency GtfsStaticStopsCount series = %d, want 1", got)
	}
}
