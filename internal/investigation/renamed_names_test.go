package investigation

import (
	"net/http"
	"testing"

	"watchdog.onebusaway.org/internal/db/dbtest"
)

// The names that used "endpoint" for a vehicle-position URL were removed, not
// kept as aliases (#688).
func TestRemovedVehiclePositionURLNames(t *testing.T) {
	s, router := newTestService(t)
	s.Pool = dbtest.NewMigratedPool(t)
	auth := map[string]string{"Authorization": "Bearer " + testToken}
	const window = "from=2026-10-17T00:00:00Z&to=2026-10-24T00:00:00Z"

	for _, path := range []string{
		"/v1/vehicle-position-endpoints/1",
		"/v1/servers/1/vehicle-position-endpoints",
	} {
		t.Run(path, func(t *testing.T) {
			if rec := doGet(t, router, path, auth); rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404", rec.Code)
			}
		})
	}

	for _, tc := range []struct{ path, param string }{
		{"/v1/vehicles?server_id=1&vehicle_id=1&endpoint_id=1", "endpoint_id"},
		{"/v1/vehicle-anomaly-episodes?endpoint_id=1", "endpoint_id"},
		{"/v1/vehicles/1?include=endpoint", "include"},
		{"/v1/vehicle-anomaly-episodes?include=endpoint", "include"},
		{"/v1/vehicle-position-responses/1?include=endpoint", "include"},
		{"/v1/episode-counts?" + window + "&episode_type=stopped_out_of_bounds&group_by=endpoint", "group_by"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			wantInvalidParam(t, doGet(t, router, tc.path, auth), tc.param)
		})
	}
}
