package metrics

import (
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

func TestCheckBundleExpiration(t *testing.T) {
	testServer := models.ObaServer{ServerName: "Test Server", AgencyID: "1", AgencyName: "Test Agency", ObaBaseURL: "https://test.example.com"}

	data := readFixture(t, "gtfs.zip")
	staticBundle, err := remoteGtfs.ParseStatic(data, remoteGtfs.ParseStaticOptions{})
	if err != nil {
		t.Fatal("failed to parse gtfs static data")
	}
	staticData := models.NewStaticData(staticBundle)
	staticStore := gtfs.NewStaticStore()
	staticStore.Set(testServer.ServerKey(), staticData)
	fixedTime := time.Date(2025, 1, 12, 20, 16, 38, 0, time.UTC)

	earliest, latest, err := checkBundleExpiration(staticStore, fixedTime, testServer)
	if err != nil {
		t.Fatalf("CheckBundleExpiration failed: %v", err)
	}

	// Expected days for the gtfs.zip file in the testdata directory. Its
	// earliest calendar end is 2024-11-22, but services that have already
	// finished are skipped (#538): the soonest ending service still running is
	// a one-day special on 2025-01-12, so the earliest expiration is 0 days,
	// not negative.
	location, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	expectedEarliest := int(time.Date(2025, 1, 12, 0, 0, 0, 0, location).Sub(fixedTime).Hours() / 24)
	expectedLatest := int(time.Date(2025, 3, 28, 0, 0, 0, 0, location).Sub(fixedTime).Hours() / 24)

	if earliest != expectedEarliest {
		t.Errorf("Expected earliest expiration days to be %d, got %d", expectedEarliest, earliest)
	}
	if latest != expectedLatest {
		t.Errorf("Expected latest expiration days to be %d, got %d", expectedLatest, latest)
	}

	earliestMetric, err := getMetricValue(BundleEarliestExpirationGauge, map[string]string{
		"agency_id":   testServer.AgencyID,
		"agency_name": testServer.AgencyName,
		"server_name": testServer.ServerName,
		"server_url":  utils.SanitizeServerURL(testServer.ObaBaseURL),
	})
	if err != nil {
		t.Errorf("Failed to get earliest expiration metric value: %v", err)
	}
	if earliestMetric != float64(expectedEarliest) {
		t.Errorf("Expected earliest expiration metric to be %v, got %v", expectedEarliest, earliestMetric)
	}

	latestMetric, err := getMetricValue(BundleLatestExpirationGauge, map[string]string{
		"agency_id":   testServer.AgencyID,
		"agency_name": testServer.AgencyName,
		"server_name": testServer.ServerName,
		"server_url":  utils.SanitizeServerURL(testServer.ObaBaseURL),
	})
	if err != nil {
		t.Errorf("Failed to get latest expiration metric value: %v", err)
	}
	if latestMetric != float64(expectedLatest) {
		t.Errorf("Expected latest expiration metric to be %v, got %v", expectedLatest, latestMetric)
	}
}
