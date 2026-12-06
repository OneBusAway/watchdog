package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/models"
)

// gatherSeries returns the value of the first series in family whose labels
// include all of want, and whether one exists.
func gatherSeries(t *testing.T, family string, want map[string]string) (float64, bool) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != family {
			continue
		}
		for _, m := range mf.Metric {
			got := make(map[string]string, len(m.Label))
			for _, l := range m.Label {
				got[l.GetName()] = l.GetValue()
			}
			if matchesLabels(got, want) {
				return gaugeValue(m), true
			}
		}
	}
	return 0, false
}

func matchesLabels(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

func gaugeValue(m *dto.Metric) float64 {
	if g := m.GetGauge(); g != nil {
		return g.GetValue()
	}
	return 0
}

// sharedURLFixture is one server-scoped entry and, when withSolo is set, a
// separately configured agency entry "solo" on the same base URL. The merged
// static bundle covers agency-a, agency-b and solo; OBA reports all three.
// feedHits counts downloads of the static feed URL, which a mismatch-triggered
// refresh would make.
type sharedURLFixture struct {
	app      *Application
	baseURL  string
	server   models.ObaServer
	solo     models.ObaServer
	feedHits *atomic.Int32
}

func newSharedURLFixture(t *testing.T) sharedURLFixture {
	t.Helper()
	mergedRT := buildRoutedVehicleFeedProtobuf(t, []routedVehicle{
		{vehicleID: "va", routeID: "route-a"},
		{vehicleID: "vsolo", routeID: "route-solo"},
	})
	var feedHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/metadata.json":
			http.NotFound(w, r)
		case "/merged.zip":
			feedHits.Add(1)
			http.NotFound(w, r)
		case "/vehicles-merged.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(mergedRT)
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a","agency-b","solo"]}}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 30
	baseURL := ts.URL
	feeds := []string{baseURL + "/merged.zip"}
	rt := []models.GtfsRTFeed{{VehiclePositionURL: baseURL + "/vehicles-merged.pb"}}
	server := models.ObaServer{ServerName: "shared-server", ObaBaseURL: baseURL, ObaApiKey: "k", GtfsStaticFeeds: feeds, GtfsRTFeeds: rt}
	solo := models.ObaServer{ServerName: "shared-solo", AgencyID: "solo", AgencyName: "Solo Agency", ObaBaseURL: baseURL, ObaApiKey: "k", GtfsStaticFeeds: feeds, GtfsRTFeeds: rt}

	world := geo.BoundingBox{MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180}
	for _, id := range []string{"agency-a", "agency-b", "solo"} {
		app.GtfsService.StaticStore.Set(models.ServerKey(baseURL, id), &models.StaticData{})
		app.GtfsService.BoundingBoxStore.Set(models.ServerKey(baseURL, id), world)
	}
	app.GtfsService.BoundingBoxStore.Set(server.ServerKey(), world)
	app.GtfsService.RouteAgencyIndex.Replace(server.ServerKey(), map[string]string{
		"route-a": "agency-a", "route-b": "agency-b", "route-solo": "solo",
	}, nil, map[string]string{"agency-a": "Agency A", "agency-b": "Agency B", "solo": "Solo Agency"})

	return sharedURLFixture{app: app, baseURL: baseURL, server: server, solo: solo, feedHits: &feedHits}
}

// configure sets the configured entries, with solo as its own entry or not.
func (f sharedURLFixture) configure(withSolo bool) {
	entries := []models.ObaServer{f.server}
	if withSolo {
		entries = append(entries, f.solo)
	}
	f.app.ConfigService.Config.UpdateConfig(entries)
	f.app.GtfsService.StaticStore.SetConfiguredServers(entries)
}

// A vehicle of the separately configured agency on the shared URL must not be
// counted as unattributed by the server-scoped entry.
func TestCollectOnceSeparateAgencyVehiclesNotUnattributed(t *testing.T) {
	f := newSharedURLFixture(t)
	f.configure(true)
	f.app.collectOnce(context.Background())

	labels := map[string]string{"server_name": f.server.ServerName, "server_url": f.baseURL}
	if v, _ := gatherSeries(t, "gtfs_rt_unattributed_vehicles_count", labels); v != 0 {
		t.Errorf("gtfs_rt_unattributed_vehicles_count = %v, want 0: solo's vehicle is collected by solo's entry", v)
	}
	withReason := map[string]string{"reason": "agency_not_reported_by_oba", "server_name": f.server.ServerName, "server_url": f.baseURL}
	if v, _ := gatherSeries(t, "gtfs_rt_unattributed_vehicles_by_reason_count", withReason); v != 0 {
		t.Errorf("reason agency_not_reported_by_oba = %v, want 0", v)
	}
}

// A separately configured agency that OBA reports must not cause a permanent
// agency mismatch, and so no mismatch-triggered static download.
func TestCollectOnceSeparateAgencyCausesNoMismatchRefresh(t *testing.T) {
	f := newSharedURLFixture(t)
	f.configure(true)
	f.app.collectOnce(context.Background())
	f.app.collectOnce(context.Background())
	if hits := f.feedHits.Load(); hits != 0 {
		t.Errorf("static feed downloaded %d times; a separately configured agency must not trigger an agency-mismatch refresh", hits)
	}
}

// Series the server-scoped entry wrote for an agency that is then configured
// separately are retired, and the separate entry's own series stay.
func TestCollectOnceRetiresSeriesWhenAgencyLeavesServerScope(t *testing.T) {
	f := newSharedURLFixture(t)
	f.configure(false)
	f.app.collectOnce(context.Background())

	ownedByServer := map[string]string{"agency_id": "solo", "server_name": f.server.ServerName, "server_url": f.baseURL}
	if _, ok := gatherSeries(t, "gtfs_static_agency_reported_by_oba", ownedByServer); !ok {
		t.Fatal("setup: server-scoped entry should write its solo series while solo is in its scope")
	}

	f.configure(true)
	f.app.collectOnce(context.Background())

	if _, ok := gatherSeries(t, "gtfs_static_agency_reported_by_oba", ownedByServer); ok {
		t.Errorf("series gtfs_static_agency_reported_by_oba{agency_id=solo,server_name=%s} still present after solo was configured separately", f.server.ServerName)
	}
	if _, ok := gatherSeries(t, "realtime_vehicle_positions_count_gtfs_rt", map[string]string{"agency_id": "solo", "server_name": f.solo.ServerName, "server_url": f.baseURL}); !ok {
		t.Errorf("the separately configured solo entry's own series were removed; they must stay")
	}
}

func TestSeparateAgencyIDsAndDiffSetFilter(t *testing.T) {
	configured := []models.ObaServer{
		{ServerName: "s", ObaBaseURL: "https://oba.example"},
		{ServerName: "a", AgencyID: "solo", AgencyName: "Solo", ObaBaseURL: "https://oba.example"},
		{ServerName: "other", AgencyID: "x", AgencyName: "X", ObaBaseURL: "https://elsewhere.example"},
	}
	separate := separateAgencyIDs(configured, "https://oba.example")
	if !separate["solo"] || separate["x"] || len(separate) != 1 {
		t.Fatalf("separateAgencyIDs = %v, want only solo", separate)
	}
	reported := map[string]bool{"agency-a": true, "solo": true}
	got := withoutSeparateAgencies(reported, separate)
	if got["solo"] || !got["agency-a"] {
		t.Fatalf("withoutSeparateAgencies = %v, want agency-a only", got)
	}
}

var _ = geo.BoundingBox{}
