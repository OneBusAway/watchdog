package metrics

import (
	"io"
	"log/slog"
	"testing"

	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

func TestStaticBundleObserverRetiresRemovedAgencyStores(t *testing.T) {
	const baseURL = "https://bundle-cleanup.example"
	server := models.ObaServer{
		ServerName: "shared-server",
		ObaBaseURL: baseURL,
	}
	removedKey := models.ServerKey(baseURL, "gone")
	keptKey := models.ServerKey(baseURL, "kept")

	staticStore := gtfs.NewStaticStore()
	staticStore.SetConfiguredServers([]models.ObaServer{server})
	lastSeen := NewVehicleLastSeen()
	tracker := NewUnmatchedStopTracker()
	service := NewMetricsService(
		staticStore,
		gtfs.NewRealtimeStore(),
		geo.NewBoundingBoxStore(),
		gtfs.NewRouteAgencyIndex(),
		lastSeen,
		tracker,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		nil,
		nil,
	)

	lastSeen.Set(removedKey, "0", "v-gone", LastSeen{
		VehicleID: "v-gone", FeedID: "0", AgencyID: "gone", AgencyName: "Gone Agency", ServerName: server.ServerName, ServerURL: baseURL,
	})
	lastSeen.Set(keptKey, "0", "v-kept", LastSeen{
		VehicleID: "v-kept", FeedID: "0", AgencyID: "kept", AgencyName: "Kept Agency", ServerName: server.ServerName, ServerURL: baseURL,
	})
	tracker.RecordLastSeen(removedKey, "gone", "Gone Agency", server.ServerName, baseURL, "stop-1", "Stop 1", "1.000000", "2.000000")
	tracker.RecordClusterSeen(removedKey, "gone", "Gone Agency", server.ServerName, baseURL, "station-1", "cluster-1", "1.000000", "2.000000")
	tracker.RecordLastSeen(keptKey, "kept", "Kept Agency", server.ServerName, baseURL, "stop-2", "Stop 2", "3.000000", "4.000000")
	tracker.RecordClusterSeen(keptKey, "kept", "Kept Agency", server.ServerName, baseURL, "station-2", "cluster-2", "3.000000", "4.000000")

	service.StaticBundleObserver()(server, "gone", "", nil)

	if got := lastSeen.Count(removedKey); got != 0 {
		t.Fatalf("removed agency retained %d VehicleLastSeen entries", got)
	}
	if got := lastSeen.Count(keptKey); got != 1 {
		t.Fatalf("kept agency lost VehicleLastSeen entries: %d", got)
	}

	tracker.Mu.RLock()
	_, hasRemovedStops := tracker.Entries[removedKey]
	_, hasRemovedClusters := tracker.Clusters[removedKey]
	_, hasKeptStops := tracker.Entries[keptKey]
	_, hasKeptClusters := tracker.Clusters[keptKey]
	tracker.Mu.RUnlock()

	if hasRemovedStops || hasRemovedClusters {
		t.Fatalf("removed agency retained UnmatchedStopTracker state: stops=%v clusters=%v", hasRemovedStops, hasRemovedClusters)
	}
	if !hasKeptStops || !hasKeptClusters {
		t.Fatalf("kept agency lost UnmatchedStopTracker state: stops=%v clusters=%v", hasKeptStops, hasKeptClusters)
	}

	// Nil stores (e.g., partial test fixtures) must not panic when retiring an agency.
	(&MetricsService{StaticStore: staticStore}).StaticBundleObserver()(server, "kept", "", nil)
}
