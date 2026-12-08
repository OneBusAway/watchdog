package metrics

import (
	"context"
	"sort"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"watchdog.onebusaway.org/internal/geo"
)

func TestUnmatchedStopTrackerTracksByAgency(t *testing.T) {
	tracker := NewUnmatchedStopTracker()
	tracker.RecordLastSeen("agency-a", "agency-a", "Agency A", "test-server", "https://agency-a.example.com", "stop-1", "Stop One", "1.100000", "2.200000")
	tracker.RecordClusterSeen("agency-a", "agency-a", "Agency A", "test-server", "https://agency-a.example.com", "station-1", "s2_111", "1.100000", "2.200000")
	tracker.RecordLastSeen("agency-b", "agency-b", "Agency B", "test-server", "https://agency-b.example.com", "stop-1", "Stop One", "1.100000", "2.200000")

	if len(tracker.Entries) != 2 || len(tracker.Entries["agency-a"]) != 1 {
		t.Fatalf("tracker did not isolate agencies: %+v", tracker.Entries)
	}
	if len(tracker.Clusters["agency-a"]) != 1 {
		t.Fatalf("expected one cluster: %+v", tracker.Clusters)
	}
}

func TestUnmatchedStopTrackerClearRoutineCancels(t *testing.T) {
	tracker := NewUnmatchedStopTracker()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { tracker.ClearRoutine(ctx, time.Millisecond, time.Hour); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ClearRoutine did not stop on context cancellation")
	}
}

// collectStopSeries gathers the label sets currently exposed by
// ObaUnmatchedStopInfo, sorted for stable comparison.
func collectStopSeries(t *testing.T) []map[string]string {
	t.Helper()
	var series []map[string]string
	for _, pb := range seriesMatching(ObaUnmatchedStopInfo, nil) {
		series = append(series, labelsOf(pb))
	}

	sort.Slice(series, func(i, j int) bool {
		return stopSeriesKey(series[i]) < stopSeriesKey(series[j])
	})
	return series
}

func stopSeriesKey(labels map[string]string) string {
	return labels["agency_id"] + "|" + labels["stop_id"] + "|" + labels["stop_name"] + "|" + labels["lat"] + "|" + labels["lon"]
}

func findStopSeries(series []map[string]string, agencyID, stopID, stopName, lat, lon string) map[string]string {
	for _, labels := range series {
		if labels["agency_id"] == agencyID && labels["stop_id"] == stopID &&
			labels["stop_name"] == stopName && labels["lat"] == lat && labels["lon"] == lon {
			return labels
		}
	}
	return nil
}

func TestRecordLastSeenUpdatesLabelsOnRename(t *testing.T) {
	const (
		agencyID = "rename-test-agency"
		stopID   = "stop-moving"
	)
	tracker := NewUnmatchedStopTracker()

	ObaUnmatchedStopInfo.WithLabelValues(agencyID, "Rename Agency", "test-server", "https://rename.example.com", stopID, "Old Name", "1.100000", "2.200000").Set(1)
	tracker.RecordLastSeen(agencyID, agencyID, "Rename Agency", "test-server", "https://rename.example.com", stopID, "Old Name", "1.100000", "2.200000")

	ObaUnmatchedStopInfo.WithLabelValues(agencyID, "Rename Agency", "test-server", "https://rename.example.com", stopID, "New Name", "1.100000", "2.200000").Set(1)
	tracker.RecordLastSeen(agencyID, agencyID, "Rename Agency", "test-server", "https://rename.example.com", stopID, "New Name", "1.100000", "2.200000")

	entry := tracker.Entries[agencyID][stopID]
	if entry.StopName != "New Name" || entry.Lat != "1.100000" || entry.Lon != "2.200000" {
		t.Fatalf("tracker froze first-seen labels, got %+v", entry)
	}

	series := collectStopSeries(t)
	if findStopSeries(series, agencyID, stopID, "Old Name", "1.100000", "2.200000") != nil {
		t.Fatalf("old name series was not pruned on rename: %+v", series)
	}
	if findStopSeries(series, agencyID, stopID, "New Name", "1.100000", "2.200000") == nil {
		t.Fatalf("new name series not present after rename: %+v", series)
	}
}

func TestClearStopsPrunesRenamedStopOnStale(t *testing.T) {
	const (
		agencyID = "rename-clear-test-agency"
		stopID   = "stop-renamed"
	)
	tracker := NewUnmatchedStopTracker()

	ObaUnmatchedStopInfo.WithLabelValues(agencyID, "Rename Clear Agency", "test-server", "https://clear.example.com", stopID, "Very Old Name", "1.100000", "2.200000").Set(1)
	tracker.RecordLastSeen(agencyID, agencyID, "Rename Clear Agency", "test-server", "https://clear.example.com", stopID, "Very Old Name", "1.100000", "2.200000")

	ObaUnmatchedStopInfo.WithLabelValues(agencyID, "Rename Clear Agency", "test-server", "https://clear.example.com", stopID, "Latest Name", "9.900000", "8.800000").Set(1)
	tracker.RecordLastSeen(agencyID, agencyID, "Rename Clear Agency", "test-server", "https://clear.example.com", stopID, "Latest Name", "9.900000", "8.800000")

	entry := tracker.Entries[agencyID][stopID]
	entry.LastSeen = time.Now().UTC().Add(-48 * time.Hour)
	tracker.Entries[agencyID][stopID] = entry

	tracker.clear(24 * time.Hour)

	series := collectStopSeries(t)
	if findStopSeries(series, agencyID, stopID, "Very Old Name", "1.100000", "2.200000") != nil {
		t.Fatalf("old name series survived after stale clear: %+v", series)
	}
	if findStopSeries(series, agencyID, stopID, "Latest Name", "9.900000", "8.800000") != nil {
		t.Fatalf("latest name series survived after stale clear: %+v", series)
	}
}

func TestRecordClusterSeenRetiresSeriesOnRename(t *testing.T) {
	const (
		agencyID  = "cluster-rename-agency"
		serverKey = "https://cluster-rename.example.com|cluster-rename-agency"
		serverURL = "https://cluster-rename.example.com"
	)
	tracker := NewUnmatchedStopTracker()
	defer UnmatchedStopClusterCount.DeletePartialMatch(map[string]string{"agency_id": agencyID})

	tracker.RecordClusterSeen(serverKey, agencyID, "Old Agency", "Old Server", serverURL, "station-1", "s2_111", "1.100000", "2.200000")
	UnmatchedStopClusterCount.WithLabelValues(agencyID, "Old Agency", "Old Server", serverURL, "station-1", "s2_111", "1.100000", "2.200000").Set(2)

	tracker.RecordClusterSeen(serverKey, agencyID, "New Agency", "New Server", serverURL, "station-1", "s2_111", "1.100000", "2.200000")
	UnmatchedStopClusterCount.WithLabelValues(agencyID, "New Agency", "New Server", serverURL, "station-1", "s2_111", "1.100000", "2.200000").Set(2)

	if n := len(seriesMatching(UnmatchedStopClusterCount, map[string]string{"agency_id": agencyID, "agency_name": "Old Agency"})); n != 0 {
		t.Fatalf("old-name cluster series was not retired on rename: %d series", n)
	}
	if n := len(seriesMatching(UnmatchedStopClusterCount, map[string]string{"agency_id": agencyID, "agency_name": "New Agency"})); n != 1 {
		t.Fatalf("got %d new-name cluster series, want 1", n)
	}

	entry := tracker.Clusters[serverKey][clusterKey{StationID: "station-1", ClusterID: "s2_111", Lat: "1.100000", Lon: "2.200000"}]
	if entry.AgencyName != "New Agency" || entry.ServerName != "New Server" {
		t.Fatalf("tracker froze first-seen labels, got %+v", entry)
	}

	// Once the cluster stops being reported, the TTL sweep must retire the
	// series that is actually exported.
	tracker.clear(-time.Hour)
	if n := len(seriesMatching(UnmatchedStopClusterCount, map[string]string{"agency_id": agencyID})); n != 0 {
		t.Fatalf("%d cluster series survived the stale sweep after a rename", n)
	}
}

func TestReportUnmatchedStopClusters_ParsedPlatformAndBoardingArea(t *testing.T) {
	const (
		agencyID   = "cluster-platform-agency"
		agencyName = "Platform Agency"
		serverName = "Platform Server"
		serverURL  = "https://cluster-platform.example.com"
		serverKey  = "https://cluster-platform.example.com|cluster-platform-agency"
	)
	tracker := NewUnmatchedStopTracker()
	defer UnmatchedStopClusterCount.DeletePartialMatch(map[string]string{"agency_id": agencyID})

	lat, lon := 38.8895, -77.0352
	station := remoteGtfs.Stop{Id: "station-union", Name: "Union Station", Type: remoteGtfs.StopType_Station}
	platform := remoteGtfs.Stop{
		Id:        "plat-1",
		Name:      "Platform 1",
		Type:      remoteGtfs.StopType_Platform,
		Parent:    &station,
		Latitude:  &lat,
		Longitude: &lon,
	}
	boarding := remoteGtfs.Stop{
		Id:        "board-1",
		Name:      "Boarding Area 1",
		Type:      remoteGtfs.StopType_BoardingArea,
		Parent:    &platform,
		Latitude:  &lat,
		Longitude: &lon,
	}

	reportUnmatchedStopClusters(serverKey, agencyID, agencyName, serverName, serverURL, map[string]remoteGtfs.Stop{
		platform.Id: platform,
		boarding.Id: boarding,
	}, tracker)

	wantCluster, ok := geo.GetClusterID(platform)
	if !ok {
		t.Fatal("geo.GetClusterID returned false for StopType_Platform")
	}
	series := seriesMatching(UnmatchedStopClusterCount, map[string]string{
		"agency_id":  agencyID,
		"station_id": "station-union",
		"cluster_id": wantCluster.ID,
	})
	if len(series) != 1 {
		t.Fatalf("got %d cluster series for parsed platform+boarding area, want 1", len(series))
	}
	if got := series[0].Gauge.GetValue(); got != 2 {
		t.Fatalf("UnmatchedStopClusterCount = %v, want 2 (platform + boarding area)", got)
	}
}
