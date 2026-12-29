package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"watchdog.onebusaway.org/internal/models"
)

func TestReportServerInfo(t *testing.T) {
	service := &MetricsService{}
	const serverURL = "https://identity-metrics.example"

	server := models.ObaServer{
		ServerName:   "Metro Transit",
		ObaBaseURL:   serverURL,
		ServiceSlug:  "metro-transit-api",
		Environment:  "production",
		Organization: "Metro Transit",
	}
	labels := map[string]string{
		"server_name":  "Metro Transit",
		"server_url":   serverURL,
		"service_slug": "metro-transit-api",
		"environment":  "production",
		"organization": "Metro Transit",
	}

	service.ReportServerInfo([]models.ObaServer{server})
	if !seriesExists(WatchdogServerInfo, prometheus.Labels(labels)) {
		t.Fatal("expected watchdog_server_info with the configured identity labels")
	}
	value, err := getMetricValue(WatchdogServerInfo, labels)
	if err != nil {
		t.Fatal(err)
	}
	if value != 1 {
		t.Fatalf("watchdog_server_info = %v, want 1", value)
	}

	// Updating identity for the same server replaces the old info series.
	server.ServiceSlug = "metro-transit-api-v2"
	service.ReportServerInfo([]models.ObaServer{server})
	if seriesExists(WatchdogServerInfo, prometheus.Labels(labels)) {
		t.Fatal("expected old identity series to be removed after a config update")
	}
	labels["service_slug"] = server.ServiceSlug
	if !seriesExists(WatchdogServerInfo, prometheus.Labels(labels)) {
		t.Fatal("expected updated identity series")
	}

	// A config from before the identity fields existed remains valid and must
	// not advertise a misleading series with blank metadata.
	legacyConfig := models.ObaServer{ObaBaseURL: serverURL}
	service.ReportServerInfo([]models.ObaServer{legacyConfig})
	if got := seriesMatching(WatchdogServerInfo, map[string]string{"server_url": serverURL}); len(got) != 0 {
		t.Fatalf("legacy config emitted %d watchdog_server_info series, want none", len(got))
	}
}

func TestReportServerInfoSharedBaseURL(t *testing.T) {
	service := &MetricsService{}
	const sharedURL = "https://shared-identity.example.com"
	t.Cleanup(func() {
		WatchdogServerInfo.DeletePartialMatch(prometheus.Labels{"server_url": sharedURL})
	})

	completePrimary := models.ObaServer{
		ServerName:   "Shared Transit A",
		AgencyID:     "agency-a",
		ObaBaseURL:   sharedURL,
		ServiceSlug:  "shared-transit-api",
		Environment:  "production",
		Organization: "Shared Transit",
	}
	incompleteSibling := models.ObaServer{
		ServerName: "Shared Transit B",
		AgencyID:   "agency-b",
		ObaBaseURL: sharedURL,
	}
	completeSecondary := models.ObaServer{
		ServerName:   "Shared Transit C",
		AgencyID:     "agency-c",
		ObaBaseURL:   sharedURL,
		ServiceSlug:  "shared-transit-alt",
		Environment:  "staging",
		Organization: "Other Org",
	}

	wantPrimary := map[string]string{
		"server_name":  "Shared Transit A",
		"server_url":   sharedURL,
		"service_slug": "shared-transit-api",
		"environment":  "production",
		"organization": "Shared Transit",
	}
	wantSecondary := map[string]string{
		"server_name":  "Shared Transit C",
		"server_url":   sharedURL,
		"service_slug": "shared-transit-alt",
		"environment":  "staging",
		"organization": "Other Org",
	}

	// An incomplete sibling later in the slice must not wipe out the earlier
	// entry's identity series for the same server_url.
	service.ReportServerInfo([]models.ObaServer{completePrimary, incompleteSibling})
	if got := seriesMatching(WatchdogServerInfo, map[string]string{"server_url": sharedURL}); len(got) != 1 {
		t.Fatalf("got %d series after [complete, incomplete], want 1", len(got))
	}
	if !seriesExists(WatchdogServerInfo, prometheus.Labels(wantPrimary)) {
		t.Fatal("expected primary identity series to survive trailing incomplete sibling")
	}

	// Emitting an identity series must not depend on slice ordering.
	service.ReportServerInfo([]models.ObaServer{incompleteSibling, completePrimary})
	if got := seriesMatching(WatchdogServerInfo, map[string]string{"server_url": sharedURL}); len(got) != 1 {
		t.Fatalf("got %d series after [incomplete, complete], want 1", len(got))
	}
	if !seriesExists(WatchdogServerInfo, prometheus.Labels(wantPrimary)) {
		t.Fatal("expected primary identity series when incomplete sibling precedes it")
	}

	// When multiple entries on the same URL carry complete metadata, emit one
	// series for each entry under its own server_name and server_url.
	service.ReportServerInfo([]models.ObaServer{completePrimary, completeSecondary})
	if got := seriesMatching(WatchdogServerInfo, map[string]string{"server_url": sharedURL}); len(got) != 2 {
		t.Fatalf("got %d series when two complete entries share URL, want 2", len(got))
	}
	if !seriesExists(WatchdogServerInfo, prometheus.Labels(wantPrimary)) {
		t.Fatal("expected primary identity series when two complete entries share server_url")
	}
	if !seriesExists(WatchdogServerInfo, prometheus.Labels(wantSecondary)) {
		t.Fatal("expected secondary identity series when two complete entries share server_url")
	}

	// If all entries for the URL later drop their identity fields, retire it.
	service.ReportServerInfo([]models.ObaServer{incompleteSibling, {
		ServerName: "Shared Transit D",
		AgencyID:   "agency-d",
		ObaBaseURL: sharedURL,
	}})
	if got := seriesMatching(WatchdogServerInfo, map[string]string{"server_url": sharedURL}); len(got) != 0 {
		t.Fatalf("got %d series after all siblings omit metadata, want 0", len(got))
	}
}
