package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/prometheus/client_golang/prometheus"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/db/dbtest"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
)

// refreshConfig applies a configuration the way the refresh loop does. The
// context is already canceled so no test starts a real static download.
func refreshConfig(app *Application, servers ...models.ObaServer) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	app.OnConfigUpdated(ctx, servers)
}

func wantSeries(t *testing.T, what string, collector prometheus.Collector, labels prometheus.Labels, want int) {
	t.Helper()
	if got := seriesCount(collector, labels); got != want {
		t.Errorf("%s: got %d series matching %v, want %d", what, got, labels, want)
	}
}

// writeEntrySeries emits a server-level gauge, an agency gauge and an agency
// counter under the entry's current names.
func writeEntrySeries(server models.ObaServer) {
	metrics.ObaApiStatus.WithLabelValues(server.ServerName, server.ObaBaseURL).Set(0)
	metrics.TrackedVehiclesGauge.WithLabelValues(server.AgencyID, server.AgencyName, server.ServerName, server.ObaBaseURL).Set(5)
	metrics.GtfsRtVehicleStateChanges.WithLabelValues(server.AgencyID, server.AgencyName, server.ServerName, server.ObaBaseURL, "0").Add(3)
}

func TestOnConfigUpdatedRetiresSeriesOfARenamedServer(t *testing.T) {
	for _, agencyID := range []string{"1", ""} {
		t.Run("agency_id="+agencyID, func(t *testing.T) {
			app := newTestApplication(t)
			url := "https://renamed-server-" + agencyID + ".example.com"
			before := models.ObaServer{ServerName: "old", ObaBaseURL: url, AgencyID: agencyID}
			after := before
			after.ServerName = "new"
			old := prometheus.Labels{"server_url": url, "server_name": "old"}

			refreshConfig(app, before)
			app.GtfsService.StaticStore.Set(before.ServerKey(), &models.StaticData{})
			writeEntrySeries(before)

			refreshConfig(app, after)
			wantSeries(t, "api status", metrics.ObaApiStatus, old, 0)
			wantSeries(t, "tracked vehicles", metrics.TrackedVehiclesGauge, old, 0)
			wantSeries(t, "state changes", metrics.GtfsRtVehicleStateChanges, old, 0)
			if _, ok := app.GtfsService.StaticStore.Get(after.ServerKey()); !ok {
				t.Error("a rename must keep the stored bundle")
			}

			// A tick that started before the refresh writes the old name again.
			writeEntrySeries(before)
			writeEntrySeries(after)
			refreshConfig(app, after)
			wantSeries(t, "resurrected api status", metrics.ObaApiStatus, old, 0)
			wantSeries(t, "new api status", metrics.ObaApiStatus, prometheus.Labels{"server_url": url, "server_name": "new"}, 1)

			// Renaming back makes the old name current again.
			refreshConfig(app, before)
			writeEntrySeries(before)
			refreshConfig(app, before)
			wantSeries(t, "restored api status", metrics.ObaApiStatus, old, 1)
			wantSeries(t, "restored tracked vehicles", metrics.TrackedVehiclesGauge, old, 1)
			wantSeries(t, "abandoned api status", metrics.ObaApiStatus, prometheus.Labels{"server_url": url, "server_name": "new"}, 0)
		})
	}
}

func TestOnConfigUpdatedRetiresSeriesOfARenamedAgency(t *testing.T) {
	app := newTestApplication(t)
	const url = "https://renamed-agency.example.com"
	before := models.ObaServer{ServerName: "server", ObaBaseURL: url, AgencyID: "1", AgencyName: "old"}
	sibling := models.ObaServer{ServerName: "server", ObaBaseURL: url, AgencyID: "2", AgencyName: "old"}
	after := before
	after.AgencyName = "new"

	refreshConfig(app, before, sibling)
	writeEntrySeries(before)
	writeEntrySeries(sibling)
	// agency.txt still calls the agency by the name the config dropped.
	metrics.GtfsStaticStopsCount.WithLabelValues("1", "old", "server", url).Set(10)

	refreshConfig(app, after, sibling)
	wantSeries(t, "renamed agency", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "1"}, 0)
	wantSeries(t, "sibling agency", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "2"}, 1)
	wantSeries(t, "server status", metrics.ObaApiStatus, prometheus.Labels{"server_url": url}, 1)
	wantSeries(t, "bundle-named stops", metrics.GtfsStaticStopsCount, prometheus.Labels{"server_url": url}, 1)
}

func TestOnConfigUpdatedKeepsSiblingSeriesWhenAnEntryIsRenamed(t *testing.T) {
	t.Run("agency-scoped entry", func(t *testing.T) {
		app := newTestApplication(t)
		const url = "https://renamed-with-sibling.example.com"
		before := models.ObaServer{ServerName: "shared", ObaBaseURL: url, AgencyID: "1"}
		sibling := models.ObaServer{ServerName: "shared", ObaBaseURL: url, AgencyID: "2"}
		after := before
		after.ServerName = "new"

		refreshConfig(app, before, sibling)
		writeEntrySeries(before)
		writeEntrySeries(sibling)
		refreshConfig(app, after, sibling)

		wantSeries(t, "renamed entry", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "1"}, 0)
		wantSeries(t, "sibling", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "2"}, 1)
		wantSeries(t, "shared status", metrics.ObaApiStatus, prometheus.Labels{"server_url": url, "server_name": "shared"}, 1)
	})

	t.Run("entries swap names", func(t *testing.T) {
		app := newTestApplication(t)
		const url = "https://swapped-names.example.com"
		a := models.ObaServer{ServerName: "x", ObaBaseURL: url, AgencyID: "1"}
		b := models.ObaServer{ServerName: "y", ObaBaseURL: url, AgencyID: "2"}
		refreshConfig(app, a, b)
		writeEntrySeries(a)
		writeEntrySeries(b)
		a.ServerName, b.ServerName = b.ServerName, a.ServerName
		writeEntrySeries(a)
		writeEntrySeries(b)
		refreshConfig(app, a, b)

		wantSeries(t, "all tracked vehicles", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url}, 2)
		wantSeries(t, "first entry", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "1", "server_name": "y"}, 1)
		wantSeries(t, "second entry", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "2", "server_name": "x"}, 1)
	})

	t.Run("server-scoped entry", func(t *testing.T) {
		app := newTestApplication(t)
		const url = "https://renamed-server-scope.example.com"
		before := models.ObaServer{ServerName: "shared", ObaBaseURL: url}
		sibling := models.ObaServer{ServerName: "shared", ObaBaseURL: url, AgencyID: "2"}
		after := before
		after.ServerName = "new"

		refreshConfig(app, before, sibling)
		for _, agencyID := range []string{"1", "2"} {
			app.GtfsService.StaticStore.Set(models.ServerKey(url, agencyID), &models.StaticData{})
		}
		discovered := before
		discovered.AgencyID = "1"
		writeEntrySeries(discovered)
		writeEntrySeries(sibling)
		metrics.GtfsRtUnattributedVehicles.WithLabelValues("shared", url).Set(7)
		metrics.InvalidVehicleCoordinatesGauge.WithLabelValues("", "", "shared", url).Set(1)
		refreshConfig(app, after, sibling)

		wantSeries(t, "discovered agency", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "1"}, 0)
		wantSeries(t, "unattributed", metrics.GtfsRtUnattributedVehicles, prometheus.Labels{"server_url": url}, 0)
		wantSeries(t, "catch-all", metrics.InvalidVehicleCoordinatesGauge, prometheus.Labels{"server_url": url}, 0)
		wantSeries(t, "sibling", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url, "agency_id": "2"}, 1)
		wantSeries(t, "shared status", metrics.ObaApiStatus, prometheus.Labels{"server_url": url, "server_name": "shared"}, 1)
	})
}

// Switching an entry between scopes can change server_name at the same time.
// The old key is then owned by the new entry, so only the name gives it away.
func TestOnConfigUpdatedRetiresTheOldNameOnAScopeChange(t *testing.T) {
	app := newTestApplication(t)
	const url = "https://scope-change-rename.example.com"
	before := models.ObaServer{ServerName: "old", ObaBaseURL: url, AgencyID: "1"}
	refreshConfig(app, before)
	writeEntrySeries(before)
	refreshConfig(app, models.ObaServer{ServerName: "new", ObaBaseURL: url})
	wantSeries(t, "api status", metrics.ObaApiStatus, prometheus.Labels{"server_url": url}, 0)
	wantSeries(t, "tracked vehicles", metrics.TrackedVehiclesGauge, prometheus.Labels{"server_url": url}, 0)
}

// Series written only on a static publication have to come back under the new
// name from the refresh the rename itself starts.
func TestOnConfigUpdatedRepublishesStaticSeriesAfterARename(t *testing.T) {
	app := newTestApplication(t)
	feed := readTestFixture(t, "../../testdata/gtfs.zip")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feed.zip" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(feed)
	}))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	app.GtfsService.SetBundleObserver(app.MetricsService.StaticBundleObserver())

	server := models.ObaServer{ServerName: "old", ObaBaseURL: ts.URL, GtfsStaticFeeds: []string{ts.URL + "/feed.zip"}}
	waitForStops := func(name string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for seriesCount(metrics.GtfsStaticStopsCount, prometheus.Labels{"server_url": ts.URL, "server_name": name}) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("no static series published under %q", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	app.OnConfigUpdated(ctx, []models.ObaServer{server})
	waitForStops("old")
	server.ServerName = "new"
	app.OnConfigUpdated(ctx, []models.ObaServer{server})
	waitForStops("new")
	wantSeries(t, "old static series", metrics.GtfsStaticStopsCount, prometheus.Labels{"server_url": ts.URL, "server_name": "old"}, 0)
}

// Names are not part of a server's or an agency's identity in the history, so
// a rename must neither close an open episode nor start a second one for the
// same problem.
func TestOnConfigUpdatedKeepsHistoryEpisodesOpenAfterARename(t *testing.T) {
	for _, agencyID := range []string{"1", ""} {
		t.Run("agency_id="+agencyID, func(t *testing.T) {
			pool := dbtest.NewMigratedPool(t)
			ctx := context.Background()
			const url = "https://renamed-history.example.org"
			const feedURL = url + "/vehicles.pb"
			before := models.ObaServer{
				ServerName: "old", ObaBaseURL: url, AgencyID: agencyID, AgencyName: "Old Agency",
				GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: feedURL}},
			}
			after := before
			after.ServerName, after.AgencyName = "new", "New Agency"

			cfg := config.NewConfig(4000, "testing", []models.ObaServer{before})
			app := New(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), &http.Client{}, "test", nil, pool, nil, nil)
			boxes := geo.NewBoundingBoxStore()
			boxes.Set(before.ServerKey(), geo.BoundingBox{MinLat: 47, MaxLat: 48, MinLon: -123, MaxLon: -122})

			record := func(server models.ObaServer, at time.Time, unmatchedStops ...string) {
				agency := server
				agency.AgencyID = "1"
				response := &metrics.OBAMetrics{}
				response.Data.Entry.AgencyIDs = []string{"1"}
				response.Data.Entry.StopIDsUnmatched = map[string][]string{"1": unmatchedStops}
				app.HistoryService.RecordOBAMetrics(ctx, server, []models.ObaServer{agency}, response, at)

				lat, lon := float32(0), float32(0)
				sourceTime := at.Add(-10 * time.Second)
				status := gtfsrt.VehiclePosition_IN_TRANSIT_TO
				app.HistoryService.RecordVehiclePositions(ctx, server, &models.RealtimeData{
					ObservationAt: at,
					Vehicles: []models.RealtimeVehicle{{FeedID: "0", Vehicle: remoteGtfs.Vehicle{
						ID:                &remoteGtfs.VehicleID{ID: "bus-1"},
						Position:          &remoteGtfs.Position{Latitude: &lat, Longitude: &lon},
						Timestamp:         &sourceTime,
						CurrentStatus:     &status,
						IsEntityInMessage: true,
					}}},
					Feeds: []models.RealtimeFeed{{
						FeedID: "0", FeedURL: feedURL, FullDataset: true, SourceKey: models.FeedSourceKey(feedURL),
						ReportedVehicleIDs: map[string]struct{}{"bus-1": {}},
					}},
				}, metrics.NewVehicleAttributor(server, nil, nil), boxes, nil)
			}
			wantRows := func(when, query string, want int64) {
				t.Helper()
				if got := dbtest.ID(t, pool, query); got != want {
					t.Errorf("%s: %s = %d, want %d", when, query, got, want)
				}
			}
			const (
				stopEpisodes        = `SELECT count(*) FROM unmatched_stop_episode`
				openStopEpisodes    = stopEpisodes + ` WHERE close_reason IS NULL`
				vehicleEpisodes     = `SELECT count(*) FROM vehicle_anomaly_episode`
				openVehicleEpisodes = vehicleEpisodes + ` WHERE close_reason IS NULL`
			)

			start := time.Now().UTC().Add(-2 * time.Minute)
			record(before, start, "s1")
			wantRows("before the rename", openStopEpisodes, 1)
			wantRows("before the rename", openVehicleEpisodes, 1)

			cfg.UpdateConfig([]models.ObaServer{after})
			app.OnConfigUpdated(ctx, []models.ObaServer{after})
			wantRows("after the rename", openStopEpisodes, 1)
			wantRows("after the rename", openVehicleEpisodes, 1)

			// The next tick continues the same episodes, and a new problem is
			// filed under the same server, which takes the new name.
			record(after, start.Add(time.Minute), "s1", "s2")
			wantRows("after the next tick", stopEpisodes, 2)
			wantRows("after the next tick", openStopEpisodes, 2)
			wantRows("after the next tick", vehicleEpisodes, 1)
			wantRows("after the next tick", openVehicleEpisodes, 1)
			wantRows("after the next tick", `SELECT count(*) FROM onebusaway_server`, 1)
			wantRows("after the next tick", `SELECT count(*) FROM onebusaway_server WHERE display_name = 'new'`, 1)
		})
	}
}
