package metrics

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// seedDelistedAgencyGauges writes a value to each metrics.json series so a
// later assertion of absence is meaningful rather than vacuous.
func seedDelistedAgencyGauges(labels map[string]string) {
	TripMatchRatio.With(labels).Set(0.5)
	StopMatchRatio.With(labels).Set(0.5)
	ObaTimeSinceUpdate.With(labels).Set(30)
	BusesInServicePercent.With(labels).Set(50)
	ObaRealtimeRecords.With(labels).Set(10)
	ObaRealtimeTripsMatched.With(labels).Set(5)
	ObaRealtimeTripsUnmatched.With(labels).Set(5)
	ObaScheduledTrips.With(labels).Set(20)
	ObaStopsMatched.With(labels).Set(8)
	ObaStopsUnmatched.With(labels).Set(2)
	ObaUnmatchedStopUnresolved.With(labels).Set(1)

	// These three must survive retirement; see assertKeptSeries.
	ObaUnmatchedStopInfo.With(withLabels(labels, map[string]string{
		"stop_id": "stop-1", "stop_name": "Stop 1", "lat": "47.6", "lon": "-122.3",
	})).Set(1)
	UnmatchedStopClusterCount.With(withLabels(labels, map[string]string{
		"station_id": "station-1", "cluster_id": "cluster-1", "cluster_lat": "47.6", "cluster_lon": "-122.3",
	})).Set(2)

	ObaMetricsLastSuccessfulFetch.With(labels).Set(seededLastSuccessfulFetch)
}

// seededLastSuccessfulFetch is the timestamp the kept series must still hold:
// retirement must neither refresh nor zero it, or its age stops meaning
// anything.
const seededLastSuccessfulFetch = 1_700_000_000

// withLabels returns base extended with extra, leaving base untouched.
func withLabels(base, extra map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// assertKeptSeries checks the retirement left alone the series it is meant to
// leave: the last successful fetch timestamp, whose growing age is how an
// operator sees the agency stopped being reported, and the unmatched-stop
// series, which the UnmatchedStopTracker's 24h TTL retires on its own.
func assertKeptSeries(t *testing.T, labels map[string]string) {
	t.Helper()
	kept := map[string]prometheus.Collector{
		"oba_metrics_last_successful_fetch_timestamp_seconds": ObaMetricsLastSuccessfulFetch,
		"oba_unmatched_stop_info":                             ObaUnmatchedStopInfo,
		"oba_unmatched_stop_cluster_count":                    UnmatchedStopClusterCount,
	}
	for name, vec := range kept {
		if got := len(seriesMatching(vec, labels)); got != 1 {
			t.Errorf("%s: expected the series to be kept, found %d", name, got)
		}
	}
	if series := seriesMatching(ObaMetricsLastSuccessfulFetch, labels); len(series) == 1 {
		if got := series[0].GetGauge().GetValue(); got != seededLastSuccessfulFetch {
			t.Errorf("oba_metrics_last_successful_fetch_timestamp_seconds: expected %d to be kept, got %v", seededLastSuccessfulFetch, got)
		}
	}
}

var delistedAgencyGauges = map[string]func(map[string]string) int{
	"oba_realtime_trip_match_ratio":      func(l map[string]string) int { return len(seriesMatching(TripMatchRatio, l)) },
	"oba_stop_match_ratio":               func(l map[string]string) int { return len(seriesMatching(StopMatchRatio, l)) },
	"oba_time_since_last_update_seconds": func(l map[string]string) int { return len(seriesMatching(ObaTimeSinceUpdate, l)) },
	"oba_buses_in_service_percent":       func(l map[string]string) int { return len(seriesMatching(BusesInServicePercent, l)) },
	"oba_realtime_records_count":         func(l map[string]string) int { return len(seriesMatching(ObaRealtimeRecords, l)) },
	"oba_realtime_trips_matched_count":   func(l map[string]string) int { return len(seriesMatching(ObaRealtimeTripsMatched, l)) },
	"oba_realtime_trips_unmatched_count": func(l map[string]string) int { return len(seriesMatching(ObaRealtimeTripsUnmatched, l)) },
	"oba_scheduled_trips_count":          func(l map[string]string) int { return len(seriesMatching(ObaScheduledTrips, l)) },
	"oba_stops_matched_count":            func(l map[string]string) int { return len(seriesMatching(ObaStopsMatched, l)) },
	"oba_stops_unmatched_count":          func(l map[string]string) int { return len(seriesMatching(ObaStopsUnmatched, l)) },
	"oba_unmatched_stop_unresolved":      func(l map[string]string) int { return len(seriesMatching(ObaUnmatchedStopUnresolved, l)) },
}

// TestFetchObaAPIMetricsRetiresDelistedAgencySeries covers agency mode end to
// end: a listed response makes fetchObaAPIMetrics write the series itself, then
// a response that no longer lists the agency must retire them rather than leave
// them frozen at their last values. Absence is checked by agency_id alone, so
// the test also fails if the producer and the retirement ever disagree on one of
// the other labels.
func TestFetchObaAPIMetricsRetiresDelistedAgencySeries(t *testing.T) {
	const (
		agencyID   = "delisted-agency"
		agencyName = "Delisted Agency"
		serverName = "test-server"
	)

	listed := `{"code":200,"data":{"entry":{
		"agencyIDs":["delisted-agency"],
		"realtimeRecordsTotal":{"delisted-agency":10},
		"realtimeTripCountsMatched":{"delisted-agency":4},
		"realtimeTripCountsUnmatched":{"delisted-agency":6},
		"scheduledTripsCount":{"delisted-agency":20},
		"stopIDsMatchedCount":{"delisted-agency":3},
		"stopIDsUnmatchedCount":{"delisted-agency":7},
		"timeSinceLastRealtimeUpdate":{"delisted-agency":30}
	}}}`
	delisted := `{"code":200,"data":{"entry":{"agencyIDs":["some-other-agency"]}}}`

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := delisted
		if calls.Add(1) == 1 {
			body = listed
		}
		// #nosec G104
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	fetch := func() {
		t.Helper()
		_, _, err := fetchObaAPIMetrics(
			context.Background(), agencyID, agencyName, serverName, server.URL, "key",
			&http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(),
			slog.New(slog.NewTextHandler(io.Discard, nil)), NewUnmatchedStopTracker(), nil, time.Time{}, false,
		)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
	}
	byAgency := map[string]string{"agency_id": agencyID}

	fetch()
	for name, count := range delistedAgencyGauges {
		if got := count(byAgency); got != 1 {
			t.Fatalf("%s: listed response should have written one series, found %d", name, got)
		}
	}
	lastFetch := seriesMatching(ObaMetricsLastSuccessfulFetch, byAgency)
	if len(lastFetch) != 1 {
		t.Fatalf("listed response should have written the last successful fetch timestamp, found %d", len(lastFetch))
	}
	wantLastFetch := lastFetch[0].GetGauge().GetValue()

	fetch()
	for name, count := range delistedAgencyGauges {
		if got := count(byAgency); got != 0 {
			t.Errorf("%s: expected the series to be retired, still found %d", name, got)
		}
	}
	// Kept, and not refreshed: its age growing is how an operator sees that
	// the agency stopped being reported.
	lastFetch = seriesMatching(ObaMetricsLastSuccessfulFetch, byAgency)
	if len(lastFetch) != 1 || lastFetch[0].GetGauge().GetValue() != wantLastFetch {
		t.Errorf("oba_metrics_last_successful_fetch_timestamp_seconds: expected the series to keep %v, got %v", wantLastFetch, lastFetch)
	}
}

// TestFetchObaAPIMetricsKeepsSeriesWhenRequestFails guards the other half of
// the rule: a failed request means "unknown", not "delisted". Blanking the
// series on a transient outage would wipe the dashboard and silence alerts.
func TestFetchObaAPIMetricsKeepsSeriesWhenRequestFails(t *testing.T) {
	const (
		agencyID   = "transient-failure-agency"
		agencyName = "Transient Failure Agency"
		serverName = "test-server"
	)

	server := setupObaServer(t, `{"code":500}`, http.StatusInternalServerError)
	defer server.Close()

	serverURL := utils.SanitizeServerURL(server.URL)
	labels := map[string]string{
		"agency_id": agencyID, "agency_name": agencyName,
		"server_name": serverName, "server_url": serverURL,
	}
	seedDelistedAgencyGauges(labels)

	_, _, _ = fetchObaAPIMetrics(
		context.Background(), agencyID, agencyName, serverName, server.URL, "key",
		&http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(),
		slog.New(slog.NewTextHandler(io.Discard, nil)), NewUnmatchedStopTracker(), nil, time.Time{}, false,
	)

	for name, count := range delistedAgencyGauges {
		if got := count(labels); got != 1 {
			t.Errorf("%s: expected the series to survive a failed request, found %d", name, got)
		}
	}
}

// TestFetchObaAPIMetricsRetiresOnExplicitEmptyAgencyList checks that an
// explicit empty list is still an answer: the server lists no agencies, so the
// configured one is delisted.
func TestFetchObaAPIMetricsRetiresOnExplicitEmptyAgencyList(t *testing.T) {
	const (
		agencyID   = "empty-list-agency"
		agencyName = "Empty List Agency"
		serverName = "test-server"
	)

	server := setupObaServer(t, `{"code":200,"data":{"entry":{"agencyIDs":[]}}}`, http.StatusOK)
	defer server.Close()

	serverURL := utils.SanitizeServerURL(server.URL)
	labels := map[string]string{
		"agency_id": agencyID, "agency_name": agencyName,
		"server_name": serverName, "server_url": serverURL,
	}
	seedDelistedAgencyGauges(labels)

	_, _, err := fetchObaAPIMetrics(
		context.Background(), agencyID, agencyName, serverName, server.URL, "key",
		&http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(),
		slog.New(slog.NewTextHandler(io.Discard, nil)), NewUnmatchedStopTracker(), nil, time.Time{}, false,
	)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	for gauge, count := range delistedAgencyGauges {
		if got := count(labels); got != 0 {
			t.Errorf("%s: expected the series to be retired, still found %d", gauge, got)
		}
	}
	assertKeptSeries(t, labels)
}

// TestRetireInactiveVehicleAgencyRetiresAPIMetrics covers server mode, where
// FetchObaAPIMetrics is simply not called for a delisted agency, so the
// retirement has to happen alongside the vehicle one.
func TestRetireInactiveVehicleAgencyRetiresAPIMetrics(t *testing.T) {
	const (
		agencyID   = "server-mode-delisted"
		agencyName = "Server Mode Delisted"
		serverName = "server-mode-test"
		baseURL    = "https://oba.example.com"
	)

	serverURL := utils.SanitizeServerURL(baseURL)
	labels := map[string]string{
		"agency_id": agencyID, "agency_name": agencyName,
		"server_name": serverName, "server_url": serverURL,
	}
	seedDelistedAgencyGauges(labels)

	ms := NewMetricsService(
		gtfs.NewStaticStore(), gtfs.NewRealtimeStore(), geo.NewBoundingBoxStore(),
		gtfs.NewRouteAgencyIndex(), NewVehicleLastSeen(), NewUnmatchedStopTracker(),
		slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil,
	)
	ms.RetireInactiveVehicleAgency(models.ObaServer{
		AgencyID:   agencyID,
		AgencyName: agencyName,
		ServerName: serverName,
		ObaBaseURL: baseURL,
	})

	for name, count := range delistedAgencyGauges {
		if got := count(labels); got != 0 {
			t.Errorf("%s: expected the series to be retired, still found %d", name, got)
		}
	}

	assertKeptSeries(t, labels)
}
