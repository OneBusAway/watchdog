package config

import (
	"fmt"
	"net/url"
	"strings"

	"watchdog.onebusaway.org/internal/models"
)

// ValidateServer checks that an ObaServer has all the fields Watchdog requires
// to monitor it. A common production failure mode is a service-discovery file
// that emits JSON null for feed URLs; null unmarshals to the empty string, which
// then produces cryptic `unsupported protocol scheme ""` errors on every fetch
// cycle. Validating up front turns that into a single actionable error.
//
// Server-scoping rules (added with the server-scope redesign):
//   - server_name is always required; it identifies the OBA deployment and is
//     emitted as a label on every per-agency metric so dashboards can group
//     observations by server without parsing URLs.
//   - agency_id, when present, requires agency_name (paired). agency_name
//     without agency_id is ignored.
//   - agency_id is OPTIONAL. When it is absent the entry is server-scoped and
//     Watchdog discovers the agencies it serves from /api/where/metrics.json
//     cross-referenced with each static feed's agency.txt.
//   - Both gtfs_static_feeds and gtfs_rt_feeds are required. The static feed is
//     the validation source for RT data; the RT feed is the live signal. We
//     cannot monitor without either.
//
// The GTFS-RT auth header fields (gtfs_rt_api_key / gtfs_rt_api_value) are
// optional, but when either is set the other must be set as well. trip_update_url
// is optional and not validated here.
//
// It returns an error naming every missing field, or nil if the server is valid.
func ValidateServer(server models.ObaServer) error {
	var missing []string

	requiredStrings := []struct {
		name  string
		value string
	}{
		{"server_name", server.ServerName},
		{"oba_base_url", server.ObaBaseURL},
		{"oba_api_key", server.ObaApiKey},
	}
	if strings.TrimSpace(server.AgencyID) != "" && strings.TrimSpace(server.AgencyName) == "" {
		missing = append(missing, "agency_name")
	}
	if len(server.GtfsStaticFeeds) == 0 {
		missing = append(missing, "gtfs_static_feeds")
	}
	for i, gtfsStaticFeed := range server.GtfsStaticFeeds {
		if strings.TrimSpace(gtfsStaticFeed) == "" {
			missing = append(missing, fmt.Sprintf("gtfs_static_feeds[%d]", i))
		}
	}
	if len(server.GtfsRTFeeds) == 0 {
		missing = append(missing, "gtfs_rt_feeds")
	}
	for i, feed := range server.GtfsRTFeeds {
		if strings.TrimSpace(feed.VehiclePositionURL) == "" {
			missing = append(missing, fmt.Sprintf("gtfs_rt_feeds[%d].vehicle_position_url", i))
		}
		if (strings.TrimSpace(feed.GtfsRTAPIKey) == "") != (strings.TrimSpace(feed.GtfsRTAPIValue) == "") {
			missing = append(missing, fmt.Sprintf("gtfs_rt_feeds[%d].gtfs_rt_api_key/value", i))
		}
	}
	for _, field := range requiredStrings {
		if strings.TrimSpace(field.value) == "" {
			missing = append(missing, field.name)
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("server %q is missing required fields: %s", server.ServerName, strings.Join(missing, ", "))
	}
	if err := validateBaseURL(server.ServerName, server.ObaBaseURL); err != nil {
		return err
	}
	if len(server.GtfsStaticFeeds) != 1 || len(server.GtfsRTFeeds) != 1 {
		return fmt.Errorf("server %q requires exactly one gtfs_static_feeds entry and one gtfs_rt_feeds entry; merge feeds upstream and configure the same merged artifacts loaded by the OBA backend", server.ServerName)
	}
	return nil
}

// validateBaseURL rejects an oba_base_url that net/url cannot parse. The OBA
// SDK's option.WithBaseURL calls log.Fatalf on a parse error, so such an entry
// would otherwise stop the whole process on its first collection tick. The
// parse error is not wrapped: it repeats the raw URL, which may carry
// credentials.
func validateBaseURL(serverName, baseURL string) error {
	if _, err := url.Parse(baseURL); err != nil {
		return fmt.Errorf("server %q has an invalid oba_base_url", serverName)
	}
	return nil
}

// ShouldExitOnStartupLoad reports whether a failed or empty initial load must
// stop the process. A local --config-file will not change underneath us, so
// failing fast is right. A remote --config-url can be temporarily empty,
// unreachable, or invalid; the RefreshConfig loop recovers once it is valid,
// and exiting instead crash-loops the service into suspension.
func ShouldExitOnStartupLoad(remote bool, servers []models.ObaServer, err error) bool {
	if remote {
		return false
	}
	return err != nil || len(servers) == 0
}
