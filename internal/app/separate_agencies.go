package app

import (
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// separateAgencyIDs returns the agency IDs that have their own configured
// entry on serverURL. A server-scoped entry on the same base URL must leave
// them out of its own agency set: their own entries collect them.
func separateAgencyIDs(configured []models.ObaServer, serverURL string) map[string]bool {
	separate := make(map[string]bool)
	for _, entry := range configured {
		if entry.AgencyID != "" && utils.SanitizeServerURL(entry.ObaBaseURL) == serverURL {
			separate[entry.AgencyID] = true
		}
	}
	return separate
}

// withoutSeparateAgencies returns the OBA-reported agency set with the
// separately configured agencies removed. OBA reports those agencies on the
// same base URL, but the server-scoped entry does not cover them, so comparing
// them with its local set would report a permanent mismatch.
func withoutSeparateAgencies(reported map[string]bool, separate map[string]bool) map[string]bool {
	out := make(map[string]bool, len(reported))
	for id, ok := range reported {
		if !separate[id] {
			out[id] = ok
		}
	}
	return out
}

// separateAgencyResolver answers vehicle attribution for a server-scoped entry
// and marks any route or trip that resolves to a separately configured agency.
// Those vehicles are collected by that agency's entry, so the server-scoped
// pass must not count them as unattributed.
type separateAgencyResolver struct {
	gtfs.VehicleAttributionResolver
	separate map[string]bool
}

func (r separateAgencyResolver) ResolveVehicleAttribution(serverKey, routeID, tripID string) gtfs.AttributionResult {
	result := r.VehicleAttributionResolver.ResolveVehicleAttribution(serverKey, routeID, tripID)
	if result.Resolved() && r.separate[result.AgencyID] {
		return gtfs.AttributionResult{AgencyID: result.AgencyID, Candidates: result.Candidates, Reason: gtfs.AttributionSeparatelyConfigured}
	}
	return result
}

// retireSeparateAgencySeries deletes the series this server-scoped entry wrote
// for agencies that now have their own entry. Nothing else removes them: the
// base URL stays configured, so the server never counts as departed.
func retireSeparateAgencySeries(server models.ObaServer, separate map[string]bool) {
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	for agencyID := range separate {
		metrics.DeleteSeriesForServerAgency(server.ServerName, serverURL, agencyID)
	}
}
