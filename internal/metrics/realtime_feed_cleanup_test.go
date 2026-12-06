package metrics

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

func TestRealtimeFeedRemovalDeletesTransitionCounters(t *testing.T) {
	server := models.ObaServer{
		ServerName: "counter-cleanup", AgencyID: "a", AgencyName: "Agency A", ObaBaseURL: "https://counter-cleanup.example",
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: "https://feeds.example/rt.pb"}},
	}
	realtime := gtfs.NewRealtimeStore()
	service := NewMetricsService(gtfs.NewStaticStore(), realtime, geo.NewBoundingBoxStore(), gtfs.NewRouteAgencyIndex(), NewVehicleLastSeen(), NewUnmatchedStopTracker(), slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	service.FeedFreshness.Observe(server, gtfs.FeedObservation{FeedID: "0", FeedURL: server.GtfsRTFeeds[0].VehiclePositionURL, Success: true, ObservedAt: time.Now(), PayloadHash: "hash"})
	labels := []string{server.AgencyID, server.AgencyName, server.ServerName, server.ObaBaseURL, "0"}
	GtfsRtVehicleSourceTimestampAdvances.WithLabelValues(labels...).Inc()
	GtfsRtVehicleStateChanges.WithLabelValues(labels...).Inc()

	server.GtfsRTFeeds = nil
	realtime.ReconcileConfiguration(server)

	if got := seriesMatching(GtfsRtVehicleSourceTimestampAdvances, map[string]string{"server_url": server.ObaBaseURL, "feed": "0"}); len(got) != 0 {
		t.Fatalf("source timestamp counter retained %d removed-feed series", len(got))
	}
	if got := seriesMatching(GtfsRtVehicleStateChanges, map[string]string{"server_url": server.ObaBaseURL, "feed": "0"}); len(got) != 0 {
		t.Fatalf("state counter retained %d removed-feed series", len(got))
	}
}

func TestServerScopedFeedRemovalPreservesConfiguredAgencyCountersAndVehicles(t *testing.T) {
	const baseURL = "https://shared-cleanup.example"
	serverScoped := models.ObaServer{
		ServerName:  "shared-server",
		ObaBaseURL:  baseURL,
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: "https://feeds.example/merged-a.pb"}},
	}
	agencyScoped := models.ObaServer{
		ServerName:  "shared-solo",
		AgencyID:    "solo",
		AgencyName:  "Solo Agency",
		ObaBaseURL:  baseURL,
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: "https://feeds.example/solo.pb"}},
	}

	staticStore := gtfs.NewStaticStore()
	staticStore.SetConfiguredServers([]models.ObaServer{serverScoped, agencyScoped})
	realtime := gtfs.NewRealtimeStore()
	lastSeen := NewVehicleLastSeen()
	service := NewMetricsService(staticStore, realtime, geo.NewBoundingBoxStore(), gtfs.NewRouteAgencyIndex(), lastSeen, NewUnmatchedStopTracker(), slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)

	now := time.Now().UTC()
	service.FeedFreshness.Observe(serverScoped, gtfs.FeedObservation{FeedID: "0", FeedURL: serverScoped.GtfsRTFeeds[0].VehiclePositionURL, Success: true, ObservedAt: now, PayloadHash: "h-server"})
	service.FeedFreshness.Observe(agencyScoped, gtfs.FeedObservation{FeedID: "0", FeedURL: agencyScoped.GtfsRTFeeds[0].VehiclePositionURL, Success: true, ObservedAt: now, PayloadHash: "h-solo"})

	discoveredKey := models.ServerKey(baseURL, "discovered")
	lastSeen.Set(discoveredKey, "0", "v-discovered", LastSeen{
		VehicleID: "v-discovered", FeedID: "0", AgencyID: "discovered", AgencyName: "Discovered", ServerName: serverScoped.ServerName, ServerURL: baseURL,
	})
	lastSeen.Set(agencyScoped.ServerKey(), "0", "v-solo", LastSeen{
		VehicleID: "v-solo", FeedID: "0", AgencyID: agencyScoped.AgencyID, AgencyName: agencyScoped.AgencyName, ServerName: agencyScoped.ServerName, ServerURL: baseURL,
	})

	discoveredLabels := []string{"discovered", "Discovered", serverScoped.ServerName, baseURL, "0"}
	soloLabels := []string{agencyScoped.AgencyID, agencyScoped.AgencyName, agencyScoped.ServerName, baseURL, "0"}
	GtfsRtVehicleSourceTimestampAdvances.WithLabelValues(discoveredLabels...).Inc()
	GtfsRtVehicleStateChanges.WithLabelValues(discoveredLabels...).Inc()
	GtfsRtVehicleSourceTimestampAdvances.WithLabelValues(soloLabels...).Inc()
	GtfsRtVehicleStateChanges.WithLabelValues(soloLabels...).Inc()

	serverScoped.GtfsRTFeeds = []models.GtfsRTFeed{{VehiclePositionURL: "https://feeds.example/merged-b.pb"}}
	realtime.ReconcileConfiguration(serverScoped)

	if lastSeen.Count(discoveredKey) != 0 {
		t.Fatal("expected server-owned vehicle history to be removed on feed replacement")
	}
	if lastSeen.Count(agencyScoped.ServerKey()) != 1 {
		t.Fatal("server-scoped feed replacement removed separately configured agency vehicles")
	}
	if got := seriesMatching(GtfsRtVehicleSourceTimestampAdvances, map[string]string{"server_url": baseURL, "agency_id": "discovered", "feed": "0"}); len(got) != 0 {
		t.Fatalf("discovered source counter survived feed replacement: %d", len(got))
	}
	if got := seriesMatching(GtfsRtVehicleStateChanges, map[string]string{"server_url": baseURL, "agency_id": "discovered", "feed": "0"}); len(got) != 0 {
		t.Fatalf("discovered state counter survived feed replacement: %d", len(got))
	}
	if got := seriesMatching(GtfsRtVehicleSourceTimestampAdvances, map[string]string{"server_url": baseURL, "agency_id": "solo", "feed": "0"}); len(got) != 1 {
		t.Fatalf("server-scoped feed replacement cleared configured agency source counter: %d", len(got))
	}
	if got := seriesMatching(GtfsRtVehicleStateChanges, map[string]string{"server_url": baseURL, "agency_id": "solo", "feed": "0"}); len(got) != 1 {
		t.Fatalf("server-scoped feed replacement cleared configured agency state counter: %d", len(got))
	}
}
