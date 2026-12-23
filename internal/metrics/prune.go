package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

// vectorDeleter is the slice of the prometheus *MetricVec API this package
// needs in order to retire series: every Vec type (Gauge, Counter, Histogram)
// implements DeletePartialMatch.
type vectorDeleter interface {
	DeletePartialMatch(prometheus.Labels) int
}

// trackedVectors holds every metric vector declared in this package.
//
// Pruning the in-memory stores when a server leaves the config is only half
// the job: the Prometheus series themselves would otherwise sit at their last
// value forever, so /metrics keeps advertising servers Watchdog no longer
// monitors. DeleteSeriesForServer walks this slice to retire them.
//
// The slice is populated by tracked() at package-variable initialization, so
// there is no second list of vector names to keep in sync. Coverage is not
// automatic, though: a new vector declared WITHOUT the tracked(...) wrapper is
// silently never retired, which would quietly undo the pruning this file
// exists to provide. TestEveryMetricVectorIsTracked guards that.
var trackedVectors []vectorDeleter

// tracked registers a metric vector for pruning and returns it unchanged, so
// declarations read as `X = tracked(promauto.NewGaugeVec(...))`.
func tracked[T vectorDeleter](vec T) T {
	trackedVectors = append(trackedVectors, vec)
	return vec
}

// DeleteSeriesForServer retires every series labelled with the given
// (sanitized) server_url, across every metric this package declares. Call it
// when a server is removed from the configuration.
//
// Vectors that carry no server_url label simply match nothing. Returns the
// number of series deleted.
func DeleteSeriesForServer(serverURL string) int {
	return deleteMatching(prometheus.Labels{"server_url": serverURL})
}

// DeleteSeriesForAgency retires the series belonging to a single agency on a
// server that is itself still configured — the case where an agency-scoped
// entry disappears but other entries keep the same oba_base_url.
//
// Series that carry a server_url but no agency_id (the server-scoped ones,
// e.g. oba_api_status) are deliberately left alone: the server is still being
// monitored. Returns the number of series deleted.
func DeleteSeriesForAgency(serverURL, agencyID string) int {
	return deleteMatching(prometheus.Labels{"server_url": serverURL, "agency_id": agencyID})
}

// DeleteSeriesForServerAgency retires the series one server-scoped entry wrote
// for an agency it no longer covers. The server_name match is what keeps the
// separately configured agency's own series, which carry its own server_name,
// on /metrics: they share the base URL and agency_id with the series removed.
//
// Two vectors are left alone because their series stay true and are written
// only on a config refresh or a static publication, so a deletion would not be
// repaired on the next tick: oba_tracked_agencies_info is the inventory of the
// whole base URL, filed under its first entry's name, and
// gtfs_static_feed_agency_mapping_info states what the entry's own static feed
// declares.
func DeleteSeriesForServerAgency(serverName, serverURL, agencyID string) int {
	labels := prometheus.Labels{"server_name": serverName, "server_url": serverURL, "agency_id": agencyID}
	deleted := 0
	for _, vec := range trackedVectors {
		if vec == vectorDeleter(AgenciesTrackedInfo) || vec == vectorDeleter(GtfsStaticFeedAgencyMappingInfo) {
			continue
		}
		deleted += vec.DeletePartialMatch(labels)
	}
	return deleted
}

// DeleteSeriesForServerScope retires the series a server-scoped entry emits
// that belong to no agency: the agency_id="" catch-all that carries vehicles
// the route index could not attribute, plus the server-scoped
// gtfs_rt_unattributed_vehicles_count, which has no agency_id label at all and
// so cannot be reached by a match on that label.
//
// This is the conversion case: an operator replaces a server-scoped entry with
// agency-scoped entries on the same oba_base_url. The URL is still configured,
// so the server never counts as departed, but nothing writes those series any
// more and they would otherwise sit frozen at their final server-mode values —
// including gtfs_rt_unattributed_vehicles_count, the gauge operators are told
// to alert on for static-feed coverage.
func DeleteSeriesForServerScope(serverURL string) int {
	deleted := deleteMatching(prometheus.Labels{"server_url": serverURL, "agency_id": ""})
	deleted += GtfsRtUnattributedVehicles.DeletePartialMatch(prometheus.Labels{"server_url": serverURL})
	deleted += GtfsRtUnattributedVehiclesByReason.DeletePartialMatch(prometheus.Labels{"server_url": serverURL})
	deleted += GtfsRtUnattributedVehicleCandidateAssociations.DeletePartialMatch(prometheus.Labels{"server_url": serverURL})
	return deleted
}

// obaAPIMetricsVectors are the series fetchObaAPIMetrics writes from a single
// /api/where/metrics.json response. They are listed explicitly rather than
// pruned by label match because the agency keeps being monitored: a match on
// agency_id would also take the vehicle gauges and the bundle metrics, which
// other code paths still write and which stay true.
func obaAPIMetricsVectors() []vectorDeleter {
	return []vectorDeleter{
		ObaRealtimeRecords,
		ObaRealtimeTripsMatched,
		ObaRealtimeTripsUnmatched,
		ObaScheduledTrips,
		ObaStopsMatched,
		ObaStopsUnmatched,
		TripMatchRatio,
		StopMatchRatio,
		BusesInServicePercent,
		ObaTimeSinceUpdate,
		ObaUnmatchedStopUnresolved,
	}
}

// RetireDelistedAgencyAPIMetrics retires the metrics.json series for an agency
// the OBA server has stopped listing in its response's agencyIDs.
//
// Without this the gauges sit on /metrics at whatever value they held on the
// last tick the agency was still listed, for as long as Watchdog runs: nothing
// writes them again, and nothing deletes them. That is not merely untidy.
// LowTripMatchRatio and LowStopMatchRatio alert on a value below 0.8, so a
// final bad ratio keeps paging for an agency the server no longer serves, and
// FeedStale needs oba_time_since_last_update_seconds above 900, which a frozen
// gauge can never reach — so a delisted agency's feed reads as permanently
// healthy.
//
// oba_metrics_last_successful_fetch_timestamp_seconds is deliberately kept:
// its age growing is the signal that the agency is no longer being reported.
// oba_unmatched_stop_info and oba_unmatched_stop_cluster_count are left to the
// UnmatchedStopTracker's 24h TTL, which already retires them and is what their
// "unmatched at some point in the last day" meaning depends on. The vehicle
// gauges are left to RetireInactiveVehicleAgency, and the bundle metrics stay
// true regardless of what metrics.json lists.
//
// Call this only when the response parsed and genuinely omits the agency. A
// failed request means "unknown", not "delisted", and must leave the series
// alone so a transient outage does not blank the dashboard. Returns the number
// of series deleted.
func RetireDelistedAgencyAPIMetrics(serverName, serverURL, agencyID string) int {
	labels := prometheus.Labels{
		"server_name": serverName,
		"server_url":  serverURL,
		"agency_id":   agencyID,
	}
	deleted := 0
	for _, vec := range obaAPIMetricsVectors() {
		deleted += vec.DeletePartialMatch(labels)
	}
	return deleted
}

func deleteMatching(labels prometheus.Labels) int {
	deleted := 0
	for _, vec := range trackedVectors {
		deleted += vec.DeletePartialMatch(labels)
	}
	return deleted
}
