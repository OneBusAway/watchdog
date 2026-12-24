package investigation

import (
	"net/http"

	"github.com/julienschmidt/httprouter"
)

// route is one read-only endpoint: its path template and its handler.
type route struct {
	path    string
	handler httprouter.Handle
}

// Register adds every investigation route to router.
func (s *InvestigationService) Register(router *httprouter.Router) {
	for _, r := range s.routes() {
		s.get(router, r.path, r.handler)
	}
	s.registerLoaders()
}

// routes lists every endpoint. It is a list, rather than a series of get
// calls, so the shared rules test can walk it: httprouter can't report the
// routes it holds. A new endpoint also needs a case in sharedRuleCases, and
// the test fails without one.
func (s *InvestigationService) routes() []route {
	return []route{
		{"/v1/reported-trips", s.listReportedTrips},
		{"/v1/reported-trips/:reported_trip_id", s.getReportedTrip},
		{"/v1/reported-trips/:reported_trip_id/unmatched-trip-episodes", s.listReportedTripEpisodes},
		{"/v1/cluster-schemes", s.listClusterSchemes},
		{"/v1/cluster-schemes/:scheme_version", s.getClusterScheme},
		{"/v1/unmatched-stop-clusters", s.listUnmatchedStopClusters},
		{"/v1/servers", s.listServers},
		{"/v1/servers/:server_id", s.getServer},
		{"/v1/unmatched-stop-episodes", s.listUnmatchedStopEpisodes},
		{"/v1/unmatched-stop-episodes/:episode_id", s.getUnmatchedStopEpisode},
		{"/v1/unmatched-stop-episodes/:episode_id/static-contexts", s.listUnmatchedStopEpisodeStaticContexts},
		{"/v1/unmatched-trip-episodes", s.listUnmatchedTripEpisodes},
		{"/v1/unmatched-trip-episodes/:episode_id", s.getUnmatchedTripEpisode},
		{"/v1/unmatched-trip-episodes/:episode_id/static-contexts", s.listUnmatchedTripEpisodeStaticContexts},
		{"/v1/oba-metrics-responses/:response_id", s.getOBAMetricsResponse},
		{"/v1/vehicles", s.listVehicles},
		{"/v1/vehicles/:vehicle_entity_id", s.getVehicle},
		{"/v1/vehicles/:vehicle_entity_id/anomaly-episodes", s.listVehicleAnomalyEpisodesForVehicle},
		{"/v1/vehicle-anomaly-types", s.listVehicleAnomalyTypes},
		{"/v1/vehicle-anomaly-types/:anomaly_code", s.getVehicleAnomalyType},
		{"/v1/vehicle-anomaly-types/:anomaly_code/rule-versions", s.listVehicleAnomalyRuleVersions},
		{"/v1/vehicle-anomaly-rule-versions/:rule_version_id", s.getVehicleAnomalyRuleVersion},
		{"/v1/vehicle-position-evidence/:evidence_id", s.getVehiclePositionEvidence},
		{"/v1/bounding-box-versions/:bounding_box_version_id", s.getBoundingBoxVersion},
		{"/v1/vehicle-anomaly-episodes", s.listVehicleAnomalyEpisodes},
		{"/v1/vehicle-anomaly-episodes/:episode_id", s.getVehicleAnomalyEpisode},
		{"/v1/vehicle-anomaly-episodes/:episode_id/evidence", s.listVehicleAnomalyEpisodeEvidence},
		{"/v1/investigation", s.getInvestigationRoot},
		{"/v1/servers/:server_id/agencies", s.listServerAgencies},
		{"/v1/agencies/:agency_id", s.getAgency},
		{"/v1/servers/:server_id/vehicle-position-endpoints", s.listServerVehiclePositionEndpoints},
		{"/v1/vehicle-position-endpoints/:endpoint_id", s.getVehiclePositionEndpoint},
		{"/v1/vehicle-position-responses/:response_id", s.getVehiclePositionResponse},
		{"/v1/episode-counts", s.getEpisodeCounts},
		{"/v1/reported-stops", s.listReportedStops},
		{"/v1/reported-stops/:reported_stop_id", s.getReportedStop},
		{"/v1/reported-stops/:reported_stop_id/unmatched-stop-episodes", s.listReportedStopEpisodes},
		{"/v1/static-gtfs-sources/:source_id", s.getStaticGTFSSource},
		{"/v1/static-gtfs-sources/:source_id/versions", s.listStaticGTFSSourceVersions},
		{"/v1/gtfs-static-versions", s.listGTFSStaticVersions},
		{"/v1/gtfs-static-versions/:gtfs_static_version_id", s.getGTFSStaticVersion},
	}
}

// registerLoaders adds the loader of each resource kind that include accepts.
func (s *InvestigationService) registerLoaders() {
	s.registerLoader(kindReportedTrip, loadReportedTrips)
	s.registerLoader(kindUnmatchedStopStaticContexts, loadStopStaticContexts)
	s.registerLoader(kindUnmatchedTripStaticContexts, loadTripStaticContexts)
	s.registerLoader(kindOBAMetricsResponse, loadOBAMetricsResponses)
	s.registerLoader("vehicle", s.loadVehicles)
	s.registerLoader(kindVehicleAnomalyType, loadVehicleAnomalyTypes)
	s.registerLoader(kindVehicleAnomalyRuleVersion, loadVehicleAnomalyRuleVersions)
	s.registerLoader(kindVehiclePositionEvidence, loadVehiclePositionEvidence)
	s.registerLoader(kindBoundingBoxVersion, loadBoundingBoxVersions)
	s.registerLoader(kindVehicleAnomalyEpisodeEvidence, loadVehicleAnomalyEpisodeEvidence)
	s.registerLoader(kindServer, s.loadServers)
	s.registerLoader(kindAgency, loadAgencies)
	s.registerLoader(kindEndpoint, s.loadVehiclePositionEndpoints)
	s.registerLoader(kindVehicleResponse, loadVehiclePositionResponses)
	s.registerLoader(kindReportedStop, loadReportedStops)
	s.registerLoader(kindGTFSStaticVersion, loadGTFSStaticVersions)
}

// get registers a read-only endpoint: it serves GET and HEAD requests for
// path, both behind the request pipeline. HEAD gets the same headers as GET,
// and net/http drops its body. Only these two methods are registered, so a
// write endpoint must not use get: it would need its own helper and its own
// pipeline (no read-only transaction, no caching).
//
// path is the route template, for example /v1/servers/:server_id, and is also
// the metrics route label.
//
// The checks run outermost first: metrics, so rejected requests are counted;
// the token, so a caller without one learns nothing else about the server;
// the database; then content negotiation.
func (s *InvestigationService) get(router *httprouter.Router, path string, handler httprouter.Handle) {
	h := withMetrics(path, s.authenticate(s.requireDatabase(negotiate(handler))))
	router.Handle(http.MethodGet, path, h)
	router.Handle(http.MethodHead, path, h)
}
