package metrics

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

func TestSemanticVehicleHashNonFinitePositions(t *testing.T) {
	build := func(speed float32) remoteGtfs.Vehicle {
		return remoteGtfs.Vehicle{
			ID:       &remoteGtfs.VehicleID{ID: "v1"},
			Position: &remoteGtfs.Position{Latitude: float32Ptr(47.6), Longitude: float32Ptr(-122.3), Speed: float32Ptr(speed)},
		}
	}
	nan := float32(math.NaN())
	posInf := float32(math.Inf(1))
	negInf := float32(math.Inf(-1))

	hashes := map[string]string{}
	for name, speed := range map[string]float32{"nan": nan, "+inf": posInf, "-inf": negInf, "finite": 5} {
		hashes[name] = semanticVehicleHash(build(speed))
	}
	seen := map[string]string{}
	for name, h := range hashes {
		if other, dup := seen[h]; dup {
			t.Fatalf("%s and %s produced the same hash", name, other)
		}
		seen[h] = name
	}
	empty := sha256.Sum256(nil)
	if hashes["nan"] == hex.EncodeToString(empty[:]) || hashes["+inf"] == hex.EncodeToString(empty[:]) {
		t.Fatal("a non-finite vehicle collapsed to the hash of empty input")
	}
	if again := semanticVehicleHash(build(posInf)); again != hashes["+inf"] {
		t.Fatalf("hash is not deterministic: %s vs %s", again, hashes["+inf"])
	}
}

func TestSemanticVehicleHashDoesNotMutateCaller(t *testing.T) {
	vehicle := remoteGtfs.Vehicle{
		Position: &remoteGtfs.Position{Latitude: float32Ptr(47.6), Longitude: float32Ptr(-122.3), Speed: float32Ptr(float32(math.Inf(1)))},
	}
	semanticVehicleHash(vehicle)
	if vehicle.Position.Speed == nil || !math.IsInf(float64(*vehicle.Position.Speed), 1) {
		t.Fatalf("caller's Position.Speed was modified: %v", vehicle.Position.Speed)
	}
}

func TestSemanticVehicleHashFinitePayloadUnchanged(t *testing.T) {
	now := time.Now().UTC()
	vehicle := remoteGtfs.Vehicle{
		ID:        &remoteGtfs.VehicleID{ID: "v1"},
		Position:  &remoteGtfs.Position{Latitude: float32Ptr(47.6), Longitude: float32Ptr(-122.3), Speed: float32Ptr(5)},
		Timestamp: &now,
	}
	want := vehicle
	want.Timestamp = nil
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got := semanticVehicleHash(vehicle); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("finite vehicle hash changed: %s", got)
	}
}

func TestTrackVehicleTelemetryIgnoresNonFiniteReportedSpeed(t *testing.T) {
	server := models.ObaServer{AgencyID: "agency-nf", ObaBaseURL: "https://nf.example.com", AgencyName: "NF"}
	store := gtfs.NewRealtimeStore()
	lastSeen := NewVehicleLastSeen()

	t0 := time.Now().UTC().Add(-time.Minute)
	t1 := t0.Add(30 * time.Second)
	tick := func(lat float32, ts time.Time, speed *float32) {
		v := remoteGtfs.Vehicle{
			ID:        &remoteGtfs.VehicleID{ID: "nf1"},
			Position:  &remoteGtfs.Position{Latitude: float32Ptr(lat), Longitude: float32Ptr(-122.30), Speed: speed},
			Timestamp: &ts,
		}
		store.Set(server.ServerKey(), &models.RealtimeData{Vehicles: []models.RealtimeVehicle{{Vehicle: v, FeedID: "0"}}})
		if err := trackVehicleTelemetry(server, nil, lastSeen, store, gtfs.NewRouteAgencyIndex()); err != nil {
			t.Fatalf("track: %v", err)
		}
	}
	tick(47.600, t0, nil)
	tick(47.601, t1, float32Ptr(float32(math.Inf(1))))

	seen, ok := lastSeen.Get(server.ServerKey(), "0", "nf1")
	if !ok {
		t.Fatal("vehicle not tracked")
	}
	if seen.ComputedSpeedMps == nil {
		t.Fatal("expected a computed speed from two advancing positions")
	}
	if seen.SpeedDiscrepancyRatio != nil {
		t.Fatalf("a +Inf reported speed produced a discrepancy ratio: %v", *seen.SpeedDiscrepancyRatio)
	}
}
