package metrics

import (
	"strings"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/models"
)

// Without a bounding box only the stopped-out-of-bounds check cannot run. The
// coordinate and timestamp checks must still count their vehicles, the missing
// box must still be returned, and the out-of-bounds gauge must have no series
// rather than a 0 that claims the check passed.
func TestTrackInvalidVehiclesRunsIndependentChecksWithoutBoundingBox(t *testing.T) {
	const baseURL = "https://nobox.example.com"
	server, agencies, store, index := serverModeFixture(t, baseURL)

	data := store.Get(server.ServerKey())
	data.Vehicles[0].Vehicle.Position = nil // agency-a: invalid coordinates
	future := time.Now().UTC().Add(48 * time.Hour)
	data.Vehicles[1].Vehicle.Timestamp = &future // agency-b: invalid timestamp
	stopped := remoteGtfs.CurrentStatus(VehicleStatusStoppedAtStop)
	data.Vehicles[1].Vehicle.CurrentStatus = &stopped
	store.Set(server.ServerKey(), data)

	err := trackInvalidVehiclesAndStoppedOutOfBounds(server, agencies, geo.NewBoundingBoxStore(), store, index)
	if err == nil || !strings.Contains(err.Error(), "no bounding box found") {
		t.Fatalf("expected the missing bounding box to be returned, got %v", err)
	}

	coords := map[string]float64{}
	for _, m := range seriesMatching(InvalidVehicleCoordinatesGauge, map[string]string{"server_url": baseURL}) {
		coords[labelsOf(m)["agency_id"]] = m.GetGauge().GetValue()
	}
	if len(coords) != 3 || coords["agency-a"] != 1 || coords["agency-b"] != 0 {
		t.Fatalf("coordinate check did not run without a bounding box: %v", coords)
	}

	stamps := map[string]float64{}
	for _, m := range seriesMatching(InvalidVehicleTimestampsGauge, map[string]string{"server_url": baseURL}) {
		stamps[labelsOf(m)["agency_id"]] = m.GetGauge().GetValue()
	}
	if len(stamps) != 3 || stamps["agency-b"] != 1 || stamps["agency-a"] != 0 {
		t.Fatalf("timestamp check did not run without a bounding box: %v", stamps)
	}

	if got := len(gaugeSeriesForServer(t, StoppedOutOfBoundsVehiclesGauge, baseURL)); got != 0 {
		t.Fatalf("out-of-bounds check was skipped but %d series are exposed", got)
	}
}

// A series written while a bounding box existed must not stay frozen once the
// box is gone.
func TestTrackInvalidVehiclesRetiresOutOfBoundsSeriesWhenBoundingBoxDisappears(t *testing.T) {
	const baseURL = "https://nobox-retire.example.com"
	server, agencies, store, index := serverModeFixture(t, baseURL)

	data := store.Get(server.ServerKey())
	stopped := remoteGtfs.CurrentStatus(VehicleStatusStoppedAtStop)
	data.Vehicles[0].Vehicle.CurrentStatus = &stopped
	store.Set(server.ServerKey(), data)

	tight := geo.NewBoundingBoxStore()
	tight.Set(server.ServerKey(), geo.BoundingBox{MinLat: 0, MaxLat: 1, MinLon: 0, MaxLon: 1})
	if err := trackInvalidVehiclesAndStoppedOutOfBounds(server, agencies, tight, store, index); err != nil {
		t.Fatalf("track with box: %v", err)
	}
	if got := sumFloats(gaugeSeriesForServer(t, StoppedOutOfBoundsVehiclesGauge, baseURL)); got != 1 {
		t.Fatalf("expected 1 stopped vehicle out of bounds with a box, got %v", got)
	}

	if err := trackInvalidVehiclesAndStoppedOutOfBounds(server, agencies, geo.NewBoundingBoxStore(), store, index); err == nil {
		t.Fatal("expected the missing bounding box to be returned")
	}
	if got := len(gaugeSeriesForServer(t, StoppedOutOfBoundsVehiclesGauge, baseURL)); got != 0 {
		t.Fatalf("stale out-of-bounds series survived the missing box: %d", got)
	}
}

// A per-agency box still lets that agency's check run even with no server-wide
// box. Agencies without one lose their series.
func TestTrackInvalidVehiclesKeepsOutOfBoundsForAgenciesWithTheirOwnBox(t *testing.T) {
	const baseURL = "https://nobox-agency.example.com"
	server, agencies, store, index := serverModeFixture(t, baseURL)

	data := store.Get(server.ServerKey())
	stopped := remoteGtfs.CurrentStatus(VehicleStatusStoppedAtStop)
	data.Vehicles[0].Vehicle.CurrentStatus = &stopped
	store.Set(server.ServerKey(), data)

	bounds := geo.NewBoundingBoxStore()
	bounds.Set(models.ServerKey(baseURL, "agency-a"), geo.BoundingBox{MinLat: 0, MaxLat: 1, MinLon: 0, MaxLon: 1})
	if err := trackInvalidVehiclesAndStoppedOutOfBounds(server, agencies, bounds, store, index); err == nil {
		t.Fatal("expected the missing server-wide box to be returned")
	}

	got := map[string]float64{}
	for _, m := range seriesMatching(StoppedOutOfBoundsVehiclesGauge, map[string]string{"server_url": baseURL}) {
		got[labelsOf(m)["agency_id"]] = m.GetGauge().GetValue()
	}
	if len(got) != 1 || got["agency-a"] != 1 {
		t.Fatalf("expected only agency-a's out-of-bounds series (=1), got %v", got)
	}
}
