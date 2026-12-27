package metrics

import (
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	dto "github.com/prometheus/client_model/go"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

func TestReportTrackedAgenciesCountsStaticAgencyIDsPerServer(t *testing.T) {
	resetTrackedAgenciesMetrics()
	store := gtfs.NewStaticStore()
	server := models.ObaServer{ServerName: "multi", ObaBaseURL: "https://multi.example"}
	data := &models.StaticData{Agencies: []remoteGtfs.Agency{
		{Id: "A", Name: "Agency A"}, {Id: "B", Name: "Agency B"},
	}}
	store.Set(models.ServerKey(server.ObaBaseURL, "A"), data)
	store.Set(models.ServerKey(server.ObaBaseURL, "B"), data)

	reportTrackedAgencies([]models.ObaServer{server}, store)

	if got := trackedCountValue(t, server); got != 2 {
		t.Fatalf("static agency count = %v, want 2", got)
	}
	series := trackedAgencySeries(t)
	if len(series) != 2 {
		t.Fatalf("agency info series = %d, want 2: %+v", len(series), series)
	}
	for _, agency := range []remoteGtfs.Agency{{Id: "A", Name: "Agency A"}, {Id: "B", Name: "Agency B"}} {
		if _, ok := findTrackedAgency(series, agency.Id, agency.Name, server.ObaBaseURL); !ok {
			t.Errorf("missing inventory row for %s: %+v", agency.Id, series)
		}
	}
}

func TestReportTrackedAgenciesDeduplicatesAgencyAcrossStaticFeeds(t *testing.T) {
	resetTrackedAgenciesMetrics()
	store := gtfs.NewStaticStore()
	server := models.ObaServer{ServerName: "multi", ObaBaseURL: "https://multi.example"}
	data := &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "A", Name: "Agency A"}}}
	store.Set(models.ServerKey(server.ObaBaseURL, "A"), data)
	store.Set(models.ServerKey(server.ObaBaseURL, "A")+"-second-feed", data)

	reportTrackedAgencies([]models.ObaServer{server}, store)

	if got := trackedCountValue(t, server); got != 1 {
		t.Fatalf("duplicate agency count = %v, want 1", got)
	}
	if got := len(trackedAgencySeries(t)); got != 1 {
		t.Fatalf("agency info rows = %d, want 1", got)
	}
}

func TestReportTrackedAgenciesAgencyModeIsOneOnlyWhenStaticSnapshotContainsConfiguredAgency(t *testing.T) {
	resetTrackedAgenciesMetrics()
	store := gtfs.NewStaticStore()
	server := models.ObaServer{ServerName: "single", AgencyID: "A", AgencyName: "Agency A", ObaBaseURL: "https://single.example"}
	reportTrackedAgencies([]models.ObaServer{server}, store)
	if got := trackedCountValue(t, server); got != 0 {
		t.Fatalf("agency count without static snapshot = %v, want 0", got)
	}

	store.Set(server.ServerKey(), &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "A", Name: "Agency A"}}})
	reportTrackedAgencies([]models.ObaServer{server}, store)
	if got := trackedCountValue(t, server); got != 1 {
		t.Fatalf("agency count with configured agency snapshot = %v, want 1", got)
	}
	if got := len(trackedAgencySeries(t)); got != 1 {
		t.Fatalf("agency mode inventory rows = %d, want 1", got)
	}

	store.Set(server.ServerKey(), &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "B", Name: "Other Agency"}}})
	reportTrackedAgencies([]models.ObaServer{server}, store)
	if got := trackedCountValue(t, server); got != 0 {
		t.Fatalf("agency count when configured ID is absent = %v, want 0", got)
	}
	if got := len(trackedAgencySeries(t)); got != 0 {
		t.Fatalf("agency mode inventory rows when configured ID is absent = %d, want 0", got)
	}
}

func TestReportTrackedAgenciesCombinesAgencyModeEntriesForOneServer(t *testing.T) {
	resetTrackedAgenciesMetrics()
	store := gtfs.NewStaticStore()
	alpha := models.ObaServer{ServerName: "shared", AgencyID: "A", AgencyName: "Agency A", ObaBaseURL: "https://shared.example"}
	beta := models.ObaServer{ServerName: "shared", AgencyID: "B", AgencyName: "Agency B", ObaBaseURL: "https://shared.example"}
	store.SetConfiguredServers([]models.ObaServer{alpha, beta})
	store.Set(alpha.ServerKey(), &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "A", Name: "Agency A"}}})
	store.Set(beta.ServerKey(), &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "B", Name: "Agency B"}}})

	reportTrackedAgencies([]models.ObaServer{alpha, beta}, store)

	if got := trackedCountValue(t, alpha); got != 2 {
		t.Fatalf("agency count for shared server = %v, want 2", got)
	}
	if got := len(trackedAgencySeries(t)); got != 2 {
		t.Fatalf("agency info rows = %d, want 2", got)
	}
}

func TestReportTrackedAgenciesUpdatesAfterStaticSnapshotChanges(t *testing.T) {
	resetTrackedAgenciesMetrics()
	store := gtfs.NewStaticStore()
	server := models.ObaServer{ServerName: "multi", ObaBaseURL: "https://multi.example"}
	store.Set(models.ServerKey(server.ObaBaseURL, "A"), &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "A", Name: "Agency A"}}})
	reportTrackedAgencies([]models.ObaServer{server}, store)

	store.ReplaceServerSnapshot(server, map[string]*models.StaticData{
		models.ServerKey(server.ObaBaseURL, "B"): {Agencies: []remoteGtfs.Agency{{Id: "B", Name: "Agency B"}}},
	}, time.Now())
	observer := (&MetricsService{StaticStore: store}).StaticBundleObserver()
	observer(server, "B", "Agency B", &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "B", Name: "Agency B"}}})

	if got := trackedCountValue(t, server); got != 1 {
		t.Fatalf("updated agency count = %v, want 1", got)
	}
	series := trackedAgencySeries(t)
	if len(series) != 1 || series[0]["agency_id"] != "B" {
		t.Fatalf("updated inventory = %+v, want only agency B", series)
	}
}

func TestReportTrackedAgenciesPreservesCanonicalServerNameAcrossSharedURLPublications(t *testing.T) {
	resetTrackedAgenciesMetrics()
	const baseURL = "https://shared-names.example"

	// Put agency "b" first in config so StaticStore.SetConfiguredServers sorting
	// by ServerKey ("...a" < "...b") differs from config order.
	first := models.ObaServer{ServerName: "Primary Server", AgencyID: "b", AgencyName: "Agency B", ObaBaseURL: baseURL}
	second := models.ObaServer{ServerName: "Secondary Server", AgencyID: "a", AgencyName: "Agency A", ObaBaseURL: baseURL}

	store := gtfs.NewStaticStore()
	store.SetConfiguredServers([]models.ObaServer{first, second})
	bundleA := &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "a", Name: "Agency A"}}}
	bundleB := &models.StaticData{Agencies: []remoteGtfs.Agency{{Id: "b", Name: "Agency B"}}}
	store.Set(first.ServerKey(), bundleB)
	store.Set(second.ServerKey(), bundleA)

	ms := &MetricsService{StaticStore: store}
	ms.ReportTrackedAgencies([]models.ObaServer{first, second})

	// Secondary entry publishes its static snapshot: oba_tracked_agencies_*
	// must stay under first.ServerName instead of flipping to second.ServerName.
	observer := ms.StaticBundleObserver()
	observer(second, second.AgencyID, second.AgencyName, bundleA)

	countSeries := seriesMatching(AgenciesTrackedCount, map[string]string{"server_url": baseURL})
	if len(countSeries) != 1 {
		t.Fatalf("tracked count series count = %d, want 1", len(countSeries))
	}
	if got := labelsOf(countSeries[0])["server_name"]; got != first.ServerName {
		t.Fatalf("tracked count server_name = %q, want %q", got, first.ServerName)
	}
	if got := countSeries[0].GetGauge().GetValue(); got != 2 {
		t.Fatalf("tracked count = %v, want 2", got)
	}

	infoSeries := seriesMatching(AgenciesTrackedInfo, map[string]string{"server_url": baseURL})
	if len(infoSeries) != 2 {
		t.Fatalf("tracked info series count = %d, want 2", len(infoSeries))
	}
	for _, pb := range infoSeries {
		if got := labelsOf(pb)["server_name"]; got != first.ServerName {
			t.Fatalf("tracked info server_name for agency %q = %q, want %q", labelsOf(pb)["agency_id"], got, first.ServerName)
		}
	}

	// Config update promoting the second entry to first must update the canonical name.
	ms.ReportTrackedAgencies([]models.ObaServer{second})
	observer(second, second.AgencyID, second.AgencyName, bundleA)
	countSeries = seriesMatching(AgenciesTrackedCount, map[string]string{"server_url": baseURL})
	if len(countSeries) != 1 || labelsOf(countSeries[0])["server_name"] != second.ServerName {
		t.Fatalf("after config update, tracked count series = %+v, want server_name %q", countSeries, second.ServerName)
	}

	// Fallback without a prior ReportTrackedAgencies call still picks one
	// deterministic canonical name from StaticStore.ConfiguredServers.
	resetTrackedAgenciesMetrics()
	store.SetConfiguredServers([]models.ObaServer{second, first})
	standaloneObserver := (&MetricsService{StaticStore: store}).StaticBundleObserver()
	standaloneObserver(first, first.AgencyID, first.AgencyName, bundleB)
	standaloneObserver(second, second.AgencyID, second.AgencyName, bundleA)
	countSeries = seriesMatching(AgenciesTrackedCount, map[string]string{"server_url": baseURL})
	if len(countSeries) != 1 || labelsOf(countSeries[0])["server_name"] != second.ServerName {
		t.Fatalf("standalone observer flipped server_name = %+v, want %q", countSeries, second.ServerName)
	}
}

func resetTrackedAgenciesMetrics() {
	AgenciesTrackedCount.Reset()
	AgenciesTrackedInfo.Reset()
}

func trackedAgencySeries(t *testing.T) []map[string]string {
	t.Helper()
	var series []map[string]string
	for _, pb := range seriesMatching(AgenciesTrackedInfo, nil) {
		series = append(series, labelsOf(pb))
	}
	return series
}

func trackedCountValue(t *testing.T, server models.ObaServer) float64 {
	t.Helper()
	value, err := gaugeValue(AgenciesTrackedCount.WithLabelValues(server.ServerName, utils.SanitizeServerURL(server.ObaBaseURL)))
	if err != nil {
		t.Fatalf("failed reading tracked agency count: %v", err)
	}
	return value
}

func findTrackedAgency(series []map[string]string, agencyID, name, url string) (map[string]string, bool) {
	for _, labels := range series {
		if labels["agency_id"] == agencyID && labels["agency_name"] == name && labels["server_url"] == url {
			return labels, true
		}
	}
	return nil, false
}

func gaugeValue(gauge interface{ Write(*dto.Metric) error }) (float64, error) {
	metric := &dto.Metric{}
	if err := gauge.Write(metric); err != nil {
		return 0, err
	}
	if metric.Gauge != nil {
		return metric.Gauge.GetValue(), nil
	}
	return 0, nil
}
