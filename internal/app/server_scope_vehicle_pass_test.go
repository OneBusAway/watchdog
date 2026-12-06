package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// routedVehicle names a vehicle and the route it is running, which is what the
// route -> agency index needs in order to attribute it.
type routedVehicle struct{ vehicleID, routeID string }

// buildRoutedVehicleFeedProtobuf builds a GTFS-RT feed whose vehicles carry
// trip descriptors, so server-mode attribution has something to resolve.
func buildRoutedVehicleFeedProtobuf(t *testing.T, vehicles []routedVehicle) []byte {
	t.Helper()

	entities := make([]*gtfsrt.FeedEntity, 0, len(vehicles))
	for i, v := range vehicles {
		entities = append(entities, &gtfsrt.FeedEntity{
			Id: proto.String(v.vehicleID),
			Vehicle: &gtfsrt.VehiclePosition{
				Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String(v.vehicleID)},
				Trip:      &gtfsrt.TripDescriptor{RouteId: proto.String(v.routeID)},
				Position:  &gtfsrt.Position{Latitude: proto.Float32(float32(1 + i)), Longitude: proto.Float32(2.0)},
				Timestamp: proto.Uint64(uint64(time.Now().Unix())),
			},
		})
	}

	data, err := proto.Marshal(&gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{
			GtfsRealtimeVersion: proto.String("2.0"),
			Incrementality:      gtfsrt.FeedHeader_FULL_DATASET.Enum(),
			Timestamp:           proto.Uint64(uint64(time.Now().Unix())),
		},
		Entity: entities,
	})
	if err != nil {
		t.Fatalf("marshal GTFS-RT feed: %v", err)
	}
	return data
}

// newConfigurableServerScope stands up an Application and a stub OBA server for a
// server-scoped entry serving agency-a and agency-b, whose merged GTFS-RT feed
// carries one vehicle per agency. If reportedAgencies is provided, its return value
// overrides the agency IDs returned by /api/where/metrics.json.
func newConfigurableServerScope(t *testing.T, reportedAgencies func() []string) (*Application, models.ObaServer, config.Scope, *atomic.Bool) {
	t.Helper()

	rtBody := buildRoutedVehicleFeedProtobuf(t, []routedVehicle{
		{vehicleID: "va", routeID: "route-a"},
		{vehicleID: "vb", routeID: "route-b"},
	})
	var failRT atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vehicles.pb":
			if failRT.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(rtBody)
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			agencyIDs := []string{"agency-a", "agency-b"}
			if reportedAgencies != nil {
				agencyIDs = reportedAgencies()
			}
			data, _ := json.Marshal(map[string]any{
				"code": 200,
				"data": map[string]any{
					"entry": map[string]any{
						"agencyIDs": agencyIDs,
					},
				},
			})
			// #nosec G104
			w.Write(data)
		default:
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	baseURL := ts.URL

	server := models.ObaServer{
		ServerName: "multi",
		ObaBaseURL: baseURL,
		ObaApiKey:  "test-key",
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: baseURL + "/vehicles.pb",
		}},
	}

	wholeWorld := geo.BoundingBox{MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180}
	for _, agencyID := range []string{"agency-a", "agency-b"} {
		key := models.ServerKey(baseURL, agencyID)
		app.GtfsService.StaticStore.Set(key, &models.StaticData{})
		app.GtfsService.BoundingBoxStore.Set(key, wholeWorld)
	}
	// The vehicle pass runs once for the whole server, so it reads the
	// server-scoped bounding box rather than any single agency's.
	app.GtfsService.BoundingBoxStore.Set(server.ServerKey(), wholeWorld)

	app.GtfsService.RouteAgencyIndex.Replace(models.ServerKey(baseURL, ""), map[string]string{
		"route-a": "agency-a",
		"route-b": "agency-b",
	}, nil, map[string]string{"agency-a": "Agency A", "agency-b": "Agency B"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	if _, ok := scope.(config.ServerScope); !ok {
		t.Fatalf("expected a ServerScope for an entry without agency_id, got %T", scope)
	}
	return app, server, scope, &failRT
}

func newTwoAgencyServerScope(t *testing.T) (*Application, models.ObaServer, config.Scope, *atomic.Bool) {
	return newConfigurableServerScope(t, nil)
}

// TestServerScopeTracksEachVehicleOncePerTick verifies the once-per-server
// vehicle pass by checking each attributed vehicle has one state slot.
func TestServerScopeTracksEachVehicleOncePerTick(t *testing.T) {
	app, server, scope, _ := newTwoAgencyServerScope(t)

	app.collectForScope(context.Background(), context.Background(), server, scope)

	if got := app.MetricsService.VehicleLastSeen.Count(models.ServerKey(server.ObaBaseURL, "agency-a")); got != 1 {
		t.Fatalf("expected one tracked agency-a vehicle, got %d", got)
	}
}

// TestServerScopeAttributesVehiclesToOwningAgency checks the per-agency
// last-seen slots: each vehicle belongs to the agency that owns its route,
// not to every agency on the server.
func TestServerScopeAttributesVehiclesToOwningAgency(t *testing.T) {
	app, server, scope, _ := newTwoAgencyServerScope(t)

	app.collectForScope(context.Background(), context.Background(), server, scope)

	lastSeen := app.MetricsService.VehicleLastSeen
	for agencyID, vehicleID := range map[string]string{"agency-a": "va", "agency-b": "vb"} {
		key := models.ServerKey(server.ObaBaseURL, agencyID)
		if got := lastSeen.Count(key); got != 1 {
			t.Fatalf("expected exactly 1 tracked vehicle for %s, got %d", agencyID, got)
		}
		if _, ok := lastSeen.Get(key, "0", vehicleID); !ok {
			t.Fatalf("expected %s to be tracked under %s", vehicleID, agencyID)
		}
	}
}

// TestServerScopeIdenticalTicksDoNotCreateStateChanges verifies repeated
// identical snapshots do not inflate the aggregate transition counter.
func TestServerScopeIdenticalTicksDoNotCreateStateChanges(t *testing.T) {
	app, server, scope, _ := newTwoAgencyServerScope(t)

	const ticks = 3
	for i := 0; i < ticks; i++ {
		app.collectForScope(context.Background(), context.Background(), server, scope)
	}

	got := readCounter(t, metrics.GtfsRtVehicleStateChanges, map[string]string{
		"agency_id":   "agency-a",
		"agency_name": "Agency A",
		"server_name": "multi",
		"server_url":  server.ObaBaseURL,
		"feed":        "0",
	})
	if got != 0 {
		t.Fatalf("expected identical ticks not to increment state changes, got %v", got)
	}
}

func TestServerScopeFailedFetchDoesNotProcessCachedSnapshot(t *testing.T) {
	app, server, scope, failRT := newTwoAgencyServerScope(t)
	app.collectForScope(context.Background(), context.Background(), server, scope)

	// If the cached snapshot were processed again, this edited FULL_DATASET
	// value would retire every tracked vehicle. The failed fetch must gate the
	// pass before it can observe cached data.
	cached := app.GtfsService.RealtimeStore.Get(server.ServerKey())
	cached.Vehicles = nil
	app.GtfsService.RealtimeStore.Set(server.ServerKey(), cached)
	failRT.Store(true)
	app.collectForScope(context.Background(), context.Background(), server, scope)

	if got := app.MetricsService.VehicleLastSeen.Count(models.ServerKey(server.ObaBaseURL, "agency-a")); got != 1 {
		t.Fatalf("failed fetch processed cached snapshot; tracked count = %d, want 1", got)
	}
	serverURL := server.ObaBaseURL
	if value, found := gaugeValueFor(metrics.GtfsRtFeedFetchSuccess, map[string]string{"server_url": serverURL, "feed": "0"}); !found || value != 0 {
		t.Fatalf("failed fetch success metric = %v, found=%v", value, found)
	}
}

func TestServerScopeRetiresCatchAllDataQualityWhenNoAgenciesReported(t *testing.T) {
	var reported atomic.Pointer[[]string]
	initial := []string{"agency-a", "agency-b"}
	reported.Store(&initial)

	app, server, scope, _ := newConfigurableServerScope(t, func() []string {
		if p := reported.Load(); p != nil {
			return *p
		}
		return nil
	})

	app.collectForScope(context.Background(), context.Background(), server, scope)

	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	metrics.InvalidVehicleCoordinatesGauge.WithLabelValues("", "", server.ServerName, serverURL).Set(2)
	metrics.StoppedOutOfBoundsVehiclesGauge.WithLabelValues("", "", server.ServerName, serverURL).Set(1)
	metrics.InvalidVehicleTimestampsGauge.WithLabelValues("", "", server.ServerName, serverURL).Set(3)

	if _, found := gaugeValueFor(metrics.InvalidVehicleCoordinatesGauge, map[string]string{"server_url": serverURL, "agency_id": ""}); !found {
		t.Fatal("expected catch-all InvalidVehicleCoordinatesGauge to be present")
	}

	empty := []string{}
	reported.Store(&empty)

	app.collectForScope(context.Background(), context.Background(), server, scope)

	for _, vec := range []*prometheus.GaugeVec{
		metrics.InvalidVehicleCoordinatesGauge,
		metrics.StoppedOutOfBoundsVehiclesGauge,
		metrics.InvalidVehicleTimestampsGauge,
	} {
		if val, found := gaugeValueFor(vec, map[string]string{"server_url": serverURL, "agency_id": ""}); found {
			t.Errorf("gauge %v still has catch-all series with value %v after 0 reported agencies", vec, val)
		}
	}
}

func TestServerScopeRetiresCatchAllDataQualityWhenAllAgenciesWithheld(t *testing.T) {
	app, server, scope, _ := newTwoAgencyServerScope(t)

	app.collectForScope(context.Background(), context.Background(), server, scope)

	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	metrics.InvalidVehicleCoordinatesGauge.WithLabelValues("", "", server.ServerName, serverURL).Set(2)
	metrics.StoppedOutOfBoundsVehiclesGauge.WithLabelValues("", "", server.ServerName, serverURL).Set(1)
	metrics.InvalidVehicleTimestampsGauge.WithLabelValues("", "", server.ServerName, serverURL).Set(3)
	metrics.GtfsRtUnattributedVehicles.WithLabelValues(server.ServerName, serverURL).Set(1)

	if _, found := gaugeValueFor(metrics.InvalidVehicleCoordinatesGauge, map[string]string{"server_url": serverURL, "agency_id": ""}); !found {
		t.Fatal("expected catch-all InvalidVehicleCoordinatesGauge to be present")
	}

	// Mark both agencies' schedules as expired so all reported agencies are withheld.
	app.GtfsService.StaticStore.ScheduleStore().SetExpiredForTest(models.ServerKey(server.ObaBaseURL, "agency-a"))
	app.GtfsService.StaticStore.ScheduleStore().SetExpiredForTest(models.ServerKey(server.ObaBaseURL, "agency-b"))

	app.collectForScope(context.Background(), context.Background(), server, scope)

	for _, vec := range []*prometheus.GaugeVec{
		metrics.InvalidVehicleCoordinatesGauge,
		metrics.StoppedOutOfBoundsVehiclesGauge,
		metrics.InvalidVehicleTimestampsGauge,
	} {
		if val, found := gaugeValueFor(vec, map[string]string{"server_url": serverURL, "agency_id": ""}); found {
			t.Errorf("gauge %v still has catch-all series with value %v after all agencies withheld", vec, val)
		}
	}

	if val, found := gaugeValueFor(metrics.GtfsRtUnattributedVehicles, map[string]string{"server_url": serverURL}); found {
		t.Errorf("GtfsRtUnattributedVehicles still present with value %v after all agencies withheld", val)
	}
}

func TestServerScopePreservesCatchAllDataQualityWhenOnlyOneAgencyWithheld(t *testing.T) {
	app, server, scope, _ := newTwoAgencyServerScope(t)

	// Mark only agency-a as expired; agency-b remains active.
	app.GtfsService.StaticStore.ScheduleStore().SetExpiredForTest(models.ServerKey(server.ObaBaseURL, "agency-a"))

	app.collectForScope(context.Background(), context.Background(), server, scope)

	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)

	// Because agency-b is active, the vehicle pass runs and emits the catch-all series.
	if _, found := gaugeValueFor(metrics.InvalidVehicleCoordinatesGauge, map[string]string{"server_url": serverURL, "agency_id": ""}); !found {
		t.Errorf("expected catch-all InvalidVehicleCoordinatesGauge to be emitted when only one agency is withheld")
	}
}
