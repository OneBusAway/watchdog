package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	onebusaway "github.com/OneBusAway/go-sdk"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

type MetricsService struct {
	StaticStore          *gtfs.StaticStore
	RealtimeStore        *gtfs.RealtimeStore
	BoundingBoxStore     *geo.BoundingBoxStore
	RouteAgencyIndex     *gtfs.RouteAgencyIndex
	VehicleLastSeen      *VehicleLastSeen
	FeedFreshness        *FeedFreshnessStore
	StaticFeedMappings   *StaticFeedMappingStore
	StaticFeedHealth     *StaticFeedHealthStore
	UnmatchedStopTracker *UnmatchedStopTracker
	Logger               *slog.Logger
	Client               *http.Client
	NewObaClient         func(models.ObaServer) *onebusaway.Client

	trackedMu          sync.RWMutex
	trackedServerNames map[string]string
}

const staticBundleCurrentMaxAge = 26 * time.Hour

func NewMetricsService(static *gtfs.StaticStore, realtime *gtfs.RealtimeStore, bbox *geo.BoundingBoxStore, routeAgencyIndex *gtfs.RouteAgencyIndex, vehicleLastSeen *VehicleLastSeen, unmatchedStopTracker *UnmatchedStopTracker, logger *slog.Logger, client *http.Client, newObaClient func(models.ObaServer) *onebusaway.Client) *MetricsService {
	feedFreshness := NewFeedFreshnessStore()
	staticFeedMappings := NewStaticFeedMappingStore()
	staticFeedHealth := NewStaticFeedHealthStore()
	if static != nil && vehicleLastSeen != nil {
		vehicleLastSeen.preserve = static.IsConfiguredAgencyEntry
	}
	realtime.SetObserver(feedFreshness.Observe)
	realtime.SetConfigurationObserver(func(server models.ObaServer) {
		removedFeeds := feedFreshness.Reconcile(server)
		vehicleLastSeen.RemoveFeeds(server, removedFeeds)
		for _, feedID := range removedFeeds {
			deleteRemovedFeedTransitionCounters(server, feedID, static)
		}
	})
	return &MetricsService{
		StaticStore:          static,
		RealtimeStore:        realtime,
		BoundingBoxStore:     bbox,
		RouteAgencyIndex:     routeAgencyIndex,
		VehicleLastSeen:      vehicleLastSeen,
		FeedFreshness:        feedFreshness,
		StaticFeedMappings:   staticFeedMappings,
		StaticFeedHealth:     staticFeedHealth,
		UnmatchedStopTracker: unmatchedStopTracker,
		Logger:               logger,
		Client:               client,
		NewObaClient:         newObaClient,
	}
}

func (ms *MetricsService) ReportCollectionInterval(interval time.Duration) {
	WatchdogCollectionInterval.Set(interval.Seconds())
	if ms.VehicleLastSeen != nil {
		ms.VehicleLastSeen.SetCollectionInterval(interval)
	}
}

// ReportConfiguredServers records how many valid servers are currently
// configured, so "up but monitoring nothing" is distinguishable from healthy.
func (ms *MetricsService) ReportConfiguredServers(count int) {
	WatchdogConfiguredServers.Set(float64(count))
}

func (ms *MetricsService) ReportCollectionCompleted(completedAt time.Time) {
	WatchdogCollectionLastCompleted.Set(float64(completedAt.UTC().Unix()))
}

// ReportServerInfo refreshes the optional identity series for the current
// configuration. Older config documents omit these fields; those servers keep
// all existing metrics but do not get an incomplete info series.
func (ms *MetricsService) ReportServerInfo(servers []models.ObaServer) {
	for _, server := range servers {
		serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
		WatchdogServerInfo.DeletePartialMatch(prometheus.Labels{"server_url": serverURL})

		if serverURL == "" || server.ServiceSlug == "" || server.Environment == "" || server.Organization == "" {
			continue
		}

		WatchdogServerInfo.WithLabelValues(serverURL, server.ServiceSlug, server.Environment, server.Organization).Set(1)
	}
}

func (ms *MetricsService) StaticFeedMappingObserver() gtfs.StaticFeedMappingObserver {
	return ms.StaticFeedMappings.Observe
}

func (ms *MetricsService) StaticRefreshObserver() gtfs.StaticRefreshObserver {
	return func(server models.ObaServer, observation gtfs.StaticRefreshObservation) {
		labels := []string{server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)}
		GtfsStaticRefreshLastAttempt.WithLabelValues(labels...).Set(float64(observation.AttemptedAt.UTC().Unix()))
		GtfsStaticRefreshLastAttemptSuccess.WithLabelValues(labels...).Set(boolValue(observation.Success))
		GtfsStaticRefreshRetrying.WithLabelValues(labels...).Set(boolValue(observation.Retrying))
		GtfsStaticRefreshGaveUp.WithLabelValues(labels...).Set(boolValue(observation.GaveUp))
	}
}

func (ms *MetricsService) StaticFeedRefreshObserver() gtfs.StaticFeedRefreshObserver {
	return ms.StaticFeedHealth.Observe
}

func (ms *MetricsService) ReconcileStaticFeedHealth(servers []models.ObaServer) {
	ms.StaticFeedHealth.Reconcile(servers)
}

// ReportScheduledService evaluates the compact immutable schedule snapshot at
// collection time. It never reparses static data.
//
// withheld reports the schedule as unknown: the caller withholds metrics
// derived from the bundle because it has expired (it schedules nothing, which
// would read as "no service right now") or the backend serves another bundle.
func (ms *MetricsService) ReportScheduledService(now time.Time, server models.ObaServer, withheld bool) {
	ms.reportStaticBundleState(now, server)
	available, active := ms.StaticStore.ScheduleStore().Evaluate(server.ServerKey(), now)
	if withheld {
		available, active = false, false
	}
	labels := []string{server.AgencyID, server.AgencyName, server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)}
	GtfsScheduleAvailable.WithLabelValues(labels...).Set(boolValue(available))
	GtfsScheduledServiceActive.WithLabelValues(labels...).Set(boolValue(active))
}

func (ms *MetricsService) reportStaticBundleState(now time.Time, server models.ObaServer) {
	labels := []string{server.AgencyID, server.AgencyName, server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)}
	current, usable := ms.StaticStore.BundleState(server, now, staticBundleCurrentMaxAge)
	GtfsStaticBundleUsable.WithLabelValues(labels...).Set(boolValue(usable))
	GtfsStaticBundleCurrent.WithLabelValues(labels...).Set(boolValue(current))
}

func boolValue(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func deleteRemovedFeedTransitionCounters(server models.ObaServer, feedID string, static *gtfs.StaticStore) {
	serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
	labels := prometheus.Labels{"feed": feedID, "server_url": serverURL}
	// Feed IDs are per-entry indexes, so another agency-mode entry on
	// the same base URL also has a feed "0". Scope the delete to this
	// entry's agency so its counters are not reset.
	if !server.IsServerScoped() {
		labels["agency_id"] = server.AgencyID
		GtfsRtVehicleSourceTimestampAdvances.DeletePartialMatch(labels)
		GtfsRtVehicleStateChanges.DeletePartialMatch(labels)
		return
	}
	if static == nil || !static.HasConfiguredAgencyEntryForServer(server.ObaBaseURL) {
		GtfsRtVehicleSourceTimestampAdvances.DeletePartialMatch(labels)
		GtfsRtVehicleStateChanges.DeletePartialMatch(labels)
		return
	}
	for _, vec := range []*prometheus.CounterVec{GtfsRtVehicleSourceTimestampAdvances, GtfsRtVehicleStateChanges} {
		deleteMatchingSeriesExceptConfiguredAgencies(vec, server.ObaBaseURL, serverURL, feedID, static)
	}
}

func deleteMatchingSeriesExceptConfiguredAgencies(vec *prometheus.CounterVec, baseURL, serverURL, feedID string, static *gtfs.StaticStore) {
	ch := make(chan prometheus.Metric)
	go func() {
		vec.Collect(ch)
		close(ch)
	}()
	var toDelete []prometheus.Labels
	for m := range ch {
		pb := &dto.Metric{}
		if err := m.Write(pb); err != nil {
			continue
		}
		labels := make(prometheus.Labels, len(pb.Label))
		for _, l := range pb.Label {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["server_url"] != serverURL || labels["feed"] != feedID {
			continue
		}
		if static.IsConfiguredAgencyEntry(models.ServerKey(baseURL, labels["agency_id"])) {
			continue
		}
		toDelete = append(toDelete, labels)
	}
	for _, labels := range toDelete {
		vec.Delete(labels)
	}
}

// CountVehiclePositions reports the GTFS-RT vehicle-position count. Pass nil
// agencies for an agency-scoped entry; pass the OBA-reported agency entries for a
// server-scoped one so the gauge is attributed per agency.
func (ms *MetricsService) CountVehiclePositions(server models.ObaServer, agencies []models.ObaServer, resolver gtfs.VehicleAttributionResolver) error {
	_, err := countVehiclePositions(server, agencies, ms.RealtimeStore, resolver)
	return err
}

func (ms *MetricsService) CountActiveVehiclesForAgency(ctx context.Context, server models.ObaServer) error {
	_, err := countActiveVehiclesForAgency(ctx, ms.NewObaClient(server), server)
	return err
}

func (ms *MetricsService) ReportTrackedAgencies(servers []models.ObaServer) {
	ms.setTrackedServerNames(servers)
	reportTrackedAgencies(servers, ms.StaticStore)
}

func (ms *MetricsService) setTrackedServerNames(servers []models.ObaServer) {
	names := make(map[string]string, len(servers))
	for _, server := range servers {
		serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
		if _, exists := names[serverURL]; !exists {
			names[serverURL] = server.ServerName
		}
	}
	ms.trackedMu.Lock()
	ms.trackedServerNames = names
	ms.trackedMu.Unlock()
}

func (ms *MetricsService) trackedServerNameForURL(serverURL string) (string, bool) {
	ms.trackedMu.RLock()
	name, ok := ms.trackedServerNames[serverURL]
	ms.trackedMu.RUnlock()
	return name, ok
}

func (ms *MetricsService) RetireInactiveVehicleAgency(server models.ObaServer) {
	ms.VehicleLastSeen.RemoveAgency(server.ServerKey())
	labels := []string{server.AgencyID, server.AgencyName, server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)}
	RealtimeVehiclePositions.WithLabelValues(labels...).Set(0)
	TrackedVehiclesGauge.WithLabelValues(labels...).Set(0)
	InvalidVehicleCoordinatesGauge.WithLabelValues(labels...).Set(0)
	StoppedOutOfBoundsVehiclesGauge.WithLabelValues(labels...).Set(0)
	InvalidVehicleTimestampsGauge.WithLabelValues(labels...).Set(0)
	AgencyActiveVehiclesGauge.DeleteLabelValues(labels...)
	ObaVehiclesLastSuccessfulFetch.DeleteLabelValues(labels...)
}

// StaticBundleExpired reports whether the entry's retained static bundle no
// longer covers the agency-local date: its latest service date has passed.
func (ms *MetricsService) StaticBundleExpired(server models.ObaServer, now time.Time) bool {
	return ms.StaticStore.ScheduleStore().Expired(server.ServerKey(), now)
}

// RetireStaticDerivedVehicleSeries deletes the agency's series that the
// vehicle pass derives from the static bundle (attribution, bounding boxes),
// so an expired bundle leaves them absent rather than frozen at a stale value.
// Counters are left alone: they simply stop increasing.
func (ms *MetricsService) RetireStaticDerivedVehicleSeries(server models.ObaServer) {
	ms.VehicleLastSeen.RemoveAgency(server.ServerKey())
	labels := prometheus.Labels{"server_url": utils.SanitizeServerURL(server.ObaBaseURL), "agency_id": server.AgencyID}
	for _, vec := range []*prometheus.GaugeVec{
		RealtimeVehiclePositions, TrackedVehiclesGauge,
		InvalidVehicleCoordinatesGauge, StoppedOutOfBoundsVehiclesGauge,
		InvalidVehicleTimestampsGauge,
		VehicleSpeedGauge, VehicleSpeedDiscrepancyRatioGauge,
		GtfsRtVehicleSourceTimestamp, GtfsRtVehicleSpeedLastComputedTimestamp,
		GtfsRtVehicleStateLastChangedTimestamp,
	} {
		vec.DeletePartialMatch(labels)
	}
}

func (ms *MetricsService) RetireVehicleAttributionDiagnostics(server models.ObaServer) {
	labels := prometheus.Labels{"server_url": utils.SanitizeServerURL(server.ObaBaseURL)}
	GtfsRtUnattributedVehicles.DeletePartialMatch(labels)
	GtfsRtUnattributedVehiclesByReason.DeletePartialMatch(labels)
	GtfsRtUnattributedVehicleCandidateAssociations.DeletePartialMatch(labels)
}

// RetireServerDataQualityCatchAll deletes the server-scoped catch-all data-quality
// gauge series (agency_id="") for a server when the vehicle pass is skipped.
func (ms *MetricsService) RetireServerDataQualityCatchAll(server models.ObaServer) {
	labels := prometheus.Labels{
		"server_url": utils.SanitizeServerURL(server.ObaBaseURL),
		"agency_id":  "",
	}
	for _, vec := range []*prometheus.GaugeVec{
		InvalidVehicleCoordinatesGauge,
		StoppedOutOfBoundsVehiclesGauge,
		InvalidVehicleTimestampsGauge,
	} {
		vec.DeletePartialMatch(labels)
	}
}

func (ms *MetricsService) CheckBundleExpiration(currentTime time.Time, server models.ObaServer) (int, int, error) {
	return checkBundleExpiration(ms.StaticStore, currentTime, server)
}

func (ms *MetricsService) ServerPing(ctx context.Context, server models.ObaServer) bool {
	return serverPing(ctx, ms.NewObaClient(server), server)
}

// FetchObaAPIMetrics records the OBA API metrics and returns the response it
// used with the time Watchdog received it. staticWithheld skips the
// unmatched-stop lookup, which reads the static bundle.
func (ms *MetricsService) FetchObaAPIMetrics(ctx context.Context, agencyID, agencyName, serverName, serverBaseURL, apiKey string, prefetchedMetrics *OBAMetrics, prefetchedAt time.Time, staticWithheld bool) (*OBAMetrics, time.Time, error) {
	return fetchObaAPIMetrics(ctx, agencyID, agencyName, serverName, serverBaseURL, apiKey, ms.Client, ms.StaticStore, ms.Logger, ms.UnmatchedStopTracker, prefetchedMetrics, prefetchedAt, staticWithheld)
}

// TrackVehicleTelemetry runs the per-vehicle telemetry pass exactly once per
// server per tick. Pass nil agencies for an agency-scoped entry; pass the OBA-reported
// agency entries for a server-scoped one.
func (ms *MetricsService) TrackVehicleTelemetry(server models.ObaServer, agencies []models.ObaServer, resolver gtfs.VehicleAttributionResolver) error {
	return trackVehicleTelemetry(server, agencies, ms.VehicleLastSeen, ms.RealtimeStore, resolver)
}

// TrackInvalidVehiclesAndStoppedOutOfBounds reports coordinate validity and
// out-of-bounds counts. Pass nil agencies for an agency-scoped entry; pass the
// agency entries for a server-scoped one.
func (ms *MetricsService) TrackInvalidVehiclesAndStoppedOutOfBounds(server models.ObaServer, agencies []models.ObaServer, resolver gtfs.VehicleAttributionResolver) error {
	return trackInvalidVehiclesAndStoppedOutOfBounds(server, agencies, ms.BoundingBoxStore, ms.RealtimeStore, resolver)
}

// StaticBundleObserver returns a callback suitable for GtfsService.SetBundleObserver.
// It emits the per-agency introspection gauges (stop count, route count) when
// the gtfs layer has finished parsing and storing a bundle. Defined here
// rather than inside the gtfs package to avoid a metrics → gtfs → metrics
// import cycle.
func (ms *MetricsService) StaticBundleObserver() func(server models.ObaServer, agencyID, agencyName string, bundle *models.StaticData) {
	return func(server models.ObaServer, agencyID, agencyName string, bundle *models.StaticData) {
		serverURL := utils.SanitizeServerURL(server.ObaBaseURL)
		refreshTracked := func() {
			if name, ok := ms.trackedServerNameForURL(serverURL); ok {
				emitTrackedAgenciesForServer(server, name, ms.StaticStore)
				return
			}
			reportTrackedAgenciesForServer(server, ms.StaticStore)
		}
		if bundle == nil {
			DeleteSeriesForAgency(serverURL, agencyID)
			refreshTracked()
			return
		}
		GtfsStaticStopsCount.WithLabelValues(
			agencyID, agencyName, server.ServerName, serverURL,
		).Set(float64(len(bundle.Stops)))
		GtfsStaticRoutesCount.WithLabelValues(
			agencyID, agencyName, server.ServerName, serverURL,
		).Set(float64(len(bundle.Routes)))
		refreshTracked()
	}
}
