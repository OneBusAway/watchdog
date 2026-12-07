package metrics

import (
	"testing"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

// separateRouteResolver marks one route as belonging to a separately
// configured agency.
type separateRouteResolver struct {
	gtfs.VehicleAttributionResolver
	routeID string
}

func (r separateRouteResolver) ResolveVehicleAttribution(serverKey, routeID, tripID string) gtfs.AttributionResult {
	if routeID == r.routeID {
		return gtfs.AttributionResult{AgencyID: "solo", Candidates: []string{"solo"}, Reason: gtfs.AttributionSeparatelyConfigured}
	}
	return r.VehicleAttributionResolver.ResolveVehicleAttribution(serverKey, routeID, tripID)
}

// A vehicle that moves to a separately configured agency leaves the agency it
// had, even in a differential feed, which has no absence cleanup. The separate
// entry's own record of the vehicle stays.
func TestTrackVehicleTelemetryVehicleMovesToSeparateAgency(t *testing.T) {
	const baseURL = "https://moves-to-separate.example.com"
	server, agencies, store, index := serverModeFixture(t, baseURL)
	soloKey := models.ServerKey(baseURL, "solo")
	lastSeen := NewVehicleLastSeen()
	lastSeen.preserve = func(serverKey string) bool { return serverKey == soloKey }
	lastSeen.Set(soloKey, "0", "va", LastSeen{VehicleID: "va", FeedID: "0", AgencyID: "solo"})

	if err := trackVehicleTelemetry(server, agencies, lastSeen, store, index); err != nil {
		t.Fatal(err)
	}
	agencyAKey := models.ServerKey(baseURL, "agency-a")
	if _, ok := lastSeen.Get(agencyAKey, "0", "va"); !ok {
		t.Fatal("setup: va is not tracked under agency-a")
	}

	// The fixture's snapshot lists no full-dataset feed, as a differential one.
	if err := trackVehicleTelemetry(server, agencies, lastSeen, store, separateRouteResolver{index, "route-a"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := lastSeen.Get(agencyAKey, "0", "va"); ok {
		t.Error("va is still tracked under agency-a")
	}
	if _, ok := lastSeen.Get(soloKey, "0", "va"); !ok {
		t.Error("the separate entry's own record of va was removed")
	}
}

// A separate entry also collects its agency's vehicles that carry no ID, so
// the server-scoped entry must not count them as missing_vehicle_id.
func TestAttributeVehicleSeparateAgencyWithoutVehicleID(t *testing.T) {
	server, agencies, _, index := serverModeFixture(t, "https://separate-no-id.example.com")
	vehicle := remoteGtfs.Vehicle{Trip: &remoteGtfs.Trip{ID: remoteGtfs.TripID{RouteID: "route-solo"}}}
	got := attributeVehicle(server, agencyIndex(agencies), separateRouteResolver{index, "route-solo"}, vehicle)
	if !got.separate() {
		t.Fatalf("reason = %q, want %q", got.reason, gtfs.AttributionSeparatelyConfigured)
	}
}
