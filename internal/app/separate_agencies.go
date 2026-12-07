package app

import (
	"maps"

	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// The functions here take the separately configured agencies of a
// server-scoped entry: config.ServerScope.SeparateAgencies, agency_id →
// server_name of the agency's own entry.

// withoutSeparateAgencies returns the OBA-reported agency set with the
// separately configured agencies removed. OBA reports those agencies on the
// same base URL, but the server-scoped entry does not cover them, so comparing
// them with its local set would report a permanent mismatch.
func withoutSeparateAgencies(reported map[string]bool, separate map[string]string) map[string]bool {
	out := maps.Clone(reported)
	for agencyID := range separate {
		delete(out, agencyID)
	}
	return out
}

// separateAgencyResolver answers vehicle attribution for a server-scoped entry
// and marks any route or trip that resolves to a separately configured agency.
// Those vehicles are collected by that agency's entry, so the server-scoped
// entry must neither count them as unattributed nor record them in history.
type separateAgencyResolver struct {
	gtfs.VehicleAttributionResolver
	separate map[string]string
}

func (r separateAgencyResolver) ResolveVehicleAttribution(serverKey, routeID, tripID string) gtfs.AttributionResult {
	result := r.VehicleAttributionResolver.ResolveVehicleAttribution(serverKey, routeID, tripID)
	if _, separate := r.separate[result.AgencyID]; separate && result.Resolved() {
		result.Reason = gtfs.AttributionSeparatelyConfigured
	}
	return result
}

// AgencyNames leaves out the separately configured agencies, so the vehicle
// pass does not write a potential-association series for them again after
// retireSeparateAgencySeries deleted it.
func (r separateAgencyResolver) AgencyNames(serverKey string) map[string]string {
	names := maps.Clone(r.VehicleAttributionResolver.AgencyNames(serverKey))
	for agencyID := range r.separate {
		delete(names, agencyID)
	}
	return names
}

// retireSeparateAgencySeries deletes the series this server-scoped entry wrote
// for agencies that now have their own entry. Nothing else removes them: the
// base URL stays configured, so the server never counts as departed.
//
// server_name is the only label that tells the two entries' series apart, and
// configuration does not require it to be unique. When both entries use the
// same name, the series belong to the separate entry, which keeps writing
// them, so they are left alone.
func retireSeparateAgencySeries(server models.ObaServer, separate map[string]string) {
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	for agencyID, serverName := range separate {
		if serverName == server.ServerName {
			continue
		}
		metrics.DeleteSeriesForServerAgency(server.ServerName, serverURL, agencyID)
	}
}
