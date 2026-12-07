package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/metrics"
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

// lockedLog is a log buffer that a background campaign may write to while the
// test reads it.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// sharedURLFixture is a server-scoped entry and an agency entry "solo" on the
// same base URL. The merged static bundle covers agency-a, agency-b and solo,
// and OBA reports all three unless the test changes reported.
type sharedURLFixture struct {
	app      *Application
	ctx      context.Context
	baseURL  string
	server   models.ObaServer
	solo     models.ObaServer
	reported *atomic.Value // []string
	pingDown *atomic.Bool
	gtfsLogs *lockedLog
}

func newSharedURLFixture(t *testing.T) *sharedURLFixture {
	t.Helper()
	mergedRT := buildRoutedVehicleFeedProtobuf(t, []routedVehicle{
		{vehicleID: "va", routeID: "route-a"},
		{vehicleID: "vsolo", routeID: "route-solo"},
	})
	var reported atomic.Value
	reported.Store([]string{"agency-a", "agency-b", "solo"})
	var pingDown atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/metadata.json", "/merged.zip":
			http.NotFound(w, r)
		case "/vehicles-merged.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(mergedRT)
		case "/api/where/metrics.json":
			ids, err := json.Marshal(reported.Load().([]string))
			if err != nil {
				t.Error(err)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":200,"version":2,"data":{"entry":{"agencyIDs":%s}}}`, ids)
		default:
			if pingDown.Load() {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	// Registered after ts.Close, so it runs first and stops any campaign.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 30
	logs := &lockedLog{}
	app.GtfsService.Logger = slog.New(slog.NewTextHandler(logs, nil))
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

	return &sharedURLFixture{app: app, ctx: ctx, baseURL: baseURL, server: server, solo: solo, reported: &reported, pingDown: &pingDown, gtfsLogs: logs}
}

// configure sets the configured entries, with solo as its own entry or not.
func (f *sharedURLFixture) configure(withSolo bool) {
	entries := []models.ObaServer{f.server}
	if withSolo {
		entries = append(entries, f.solo)
	}
	f.app.ConfigService.Config.UpdateConfig(entries)
	f.app.GtfsService.StaticStore.SetConfiguredServers(entries)
}

// scope resolves the server-scoped entry's scope from the current configuration.
func (f *sharedURLFixture) scope(t *testing.T) config.ServerScope {
	t.Helper()
	scope, ok := config.ResolveScope(f.server, f.app.GtfsService.StaticStore, f.app.GtfsService.RouteAgencyIndex).(config.ServerScope)
	if !ok {
		t.Fatal("the shared entry did not resolve to a server scope")
	}
	return scope
}

// mismatchCampaigns counts the agency-mismatch campaigns admitted so far.
// RefreshOnAgencyMismatch logs the admission before it returns, so the count
// does not depend on how far the background download got.
func (f *sharedURLFixture) mismatchCampaigns() int {
	return strings.Count(f.gtfsLogs.String(), "Backend static agency coverage differs from Watchdog snapshot")
}

// soloSeries are the labels of a series entry serverName wrote for solo.
func (f *sharedURLFixture) soloSeries(serverName string) map[string]string {
	return map[string]string{"agency_id": "solo", "server_name": serverName, "server_url": f.baseURL}
}

// A vehicle of the separately configured agency on the shared URL must not be
// counted as unattributed by the server-scoped entry.
func TestCollectOnceSeparateAgencyVehiclesNotUnattributed(t *testing.T) {
	f := newSharedURLFixture(t)
	f.configure(true)
	f.app.collectOnce(f.ctx)

	for family, labels := range map[string]map[string]string{
		"gtfs_rt_unattributed_vehicles_count":           {"server_name": f.server.ServerName, "server_url": f.baseURL},
		"gtfs_rt_unattributed_vehicles_by_reason_count": {"server_name": f.server.ServerName, "server_url": f.baseURL, "reason": "agency_not_reported_by_oba"},
	} {
		v, ok := gatherSeries(t, family, labels)
		if !ok {
			t.Errorf("%s was not written, so the test proves nothing", family)
		} else if v != 0 {
			t.Errorf("%s = %v, want 0: solo's entry collects solo's vehicle", family, v)
		}
	}
}

// A separately configured agency that OBA reports must not start an
// agency-mismatch refresh. An agency no entry covers still must.
func TestCollectOnceSeparateAgencyCausesNoMismatchRefresh(t *testing.T) {
	f := newSharedURLFixture(t)
	f.configure(true)
	f.app.collectOnce(f.ctx)
	if n := f.mismatchCampaigns(); n != 0 {
		t.Fatalf("a separately configured agency started %d agency-mismatch campaigns:\n%s", n, f.gtfsLogs)
	}

	f.reported.Store([]string{"agency-a", "agency-b", "solo", "agency-new"})
	f.app.collectOnce(f.ctx)
	if n := f.mismatchCampaigns(); n != 1 {
		t.Fatalf("a real mismatch started %d campaigns, want 1:\n%s", n, f.gtfsLogs)
	}
}

// The tick uses the separate agencies its scope was resolved with. Reading the
// live configuration instead would drop solo from OBA's set while the scope
// still has it locally, and start a redundant refresh.
func TestServerScopeIgnoresAgencyConfiguredMidTick(t *testing.T) {
	f := newSharedURLFixture(t)
	f.configure(false)
	scope := f.scope(t)
	f.configure(true)

	f.app.collectForServerScope(f.ctx, f.ctx, f.server, scope)

	if n := f.mismatchCampaigns(); n != 0 {
		t.Fatalf("a config refresh in the middle of the tick started %d agency-mismatch campaigns:\n%s", n, f.gtfsLogs)
	}
}

// Series the server-scoped entry wrote for an agency that is then configured
// separately are retired, and stay retired after the vehicle pass. The
// separate entry's own series stay.
func TestCollectOnceRetiresSeriesWhenAgencyLeavesServerScope(t *testing.T) {
	families := []string{
		"gtfs_static_agency_reported_by_oba",
		"realtime_vehicle_positions_count_gtfs_rt",
		"gtfs_rt_unattributed_vehicle_potential_agency_associations_count",
	}
	f := newSharedURLFixture(t)
	f.configure(false)
	f.app.collectOnce(f.ctx)
	for _, family := range families {
		if _, ok := gatherSeries(t, family, f.soloSeries(f.server.ServerName)); !ok {
			t.Fatalf("setup: the server-scoped entry did not write %s for solo", family)
		}
	}

	f.configure(true)
	f.app.collectOnce(f.ctx)

	for _, family := range families {
		if _, ok := gatherSeries(t, family, f.soloSeries(f.server.ServerName)); ok {
			t.Errorf("%s for solo is still present under the server-scoped entry", family)
		}
	}
	if _, ok := gatherSeries(t, "realtime_vehicle_positions_count_gtfs_rt", f.soloSeries(f.solo.ServerName)); !ok {
		t.Error("the separate entry's own series was removed")
	}
	associations := map[string]string{"agency_id": "agency-a", "server_name": f.server.ServerName, "server_url": f.baseURL}
	if _, ok := gatherSeries(t, "gtfs_rt_unattributed_vehicle_potential_agency_associations_count", associations); !ok {
		t.Error("the potential-association series of an agency still in scope was removed")
	}
}

// Retirement follows from the configuration alone, so neither an empty scope
// nor an unavailable server may postpone it.
func TestServerScopeRetiresSeparateAgencySeriesBeforeEveryGate(t *testing.T) {
	gates := map[string]func(f *sharedURLFixture, scope *config.ServerScope){
		"empty scope": func(_ *sharedURLFixture, scope *config.ServerScope) { scope.StaticAgencies = nil },
		"backoff": func(f *sharedURLFixture, _ *config.ServerScope) {
			f.app.ConfigService.BackoffStore.UpdateBackoff(f.server.ServerKey())
		},
		"ping failure": func(f *sharedURLFixture, _ *config.ServerScope) { f.pingDown.Store(true) },
	}
	for name, closeGate := range gates {
		t.Run(name, func(t *testing.T) {
			f := newSharedURLFixture(t)
			f.configure(false)
			f.app.collectOnce(f.ctx)
			stale := f.soloSeries(f.server.ServerName)
			if _, ok := gatherSeries(t, "gtfs_static_agency_reported_by_oba", stale); !ok {
				t.Fatal("setup: the server-scoped entry did not write its solo series")
			}

			f.configure(true)
			scope := f.scope(t)
			closeGate(f, &scope)
			f.app.collectForServerScope(f.ctx, f.ctx, f.server, scope)

			if _, ok := gatherSeries(t, "gtfs_static_agency_reported_by_oba", stale); ok {
				t.Error("the stale solo series survived the tick")
			}
		})
	}
}

// server_name need not be unique. When both entries share one, nothing tells
// their series apart, so the separate entry's series must not be deleted.
func TestServerScopeKeepsSeparateAgencySeriesWhenNamesMatch(t *testing.T) {
	f := newSharedURLFixture(t)
	f.solo.ServerName = f.server.ServerName
	f.configure(true)
	f.app.CollectMetricsForServer(f.ctx, f.solo)
	own := f.soloSeries(f.solo.ServerName)
	if _, ok := gatherSeries(t, "realtime_vehicle_positions_count_gtfs_rt", own); !ok {
		t.Fatal("setup: the solo entry did not write its own series")
	}

	f.app.collectForServerScope(f.ctx, f.ctx, f.server, f.scope(t))

	if _, ok := gatherSeries(t, "realtime_vehicle_positions_count_gtfs_rt", own); !ok {
		t.Error("the server-scoped tick deleted the separate entry's own series")
	}
}

// oba_tracked_agencies_info and gtfs_static_feed_agency_mapping_info describe
// the base URL and the merged feed, not the server-scoped entry's coverage.
// The collection tick does not write them, so it must not delete them either.
func TestServerScopeKeepsInventorySeriesOfSeparateAgency(t *testing.T) {
	f := newSharedURLFixture(t)
	f.configure(true)
	metrics.AgenciesTrackedInfo.WithLabelValues("solo", "Solo Agency", f.server.ServerName, f.baseURL).Set(1)
	metrics.GtfsStaticFeedAgencyMappingInfo.WithLabelValues(f.baseURL+"/merged.zip", "solo", "Solo Agency", f.server.ServerName, f.baseURL).Set(1)

	f.app.collectOnce(f.ctx)

	for _, family := range []string{"oba_tracked_agencies_info", "gtfs_static_feed_agency_mapping_info"} {
		if _, ok := gatherSeries(t, family, f.soloSeries(f.server.ServerName)); !ok {
			t.Errorf("the tick deleted %s for solo", family)
		}
	}
}
