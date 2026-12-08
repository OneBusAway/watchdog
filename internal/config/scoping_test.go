package config

import (
	"fmt"
	"strings"
	"testing"

	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
)

var _ = models.ObaServer{}

func TestResolveScopeAgencyMode(t *testing.T) {
	server := models.ObaServer{
		ServerName:      "Test Server",
		AgencyName:      "Test Agency",
		AgencyID:        "agency-1",
		ObaBaseURL:      "https://test.example.com",
		ObaApiKey:       "test-key",
		GtfsStaticFeeds: []string{"https://gtfs.example.com"},
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: "https://vehicle.example.com",
		}},
	}

	staticStore := gtfs.NewStaticStore()
	index := gtfs.NewRouteAgencyIndex()

	scope := ResolveScope(server, staticStore, index)

	agency, ok := scope.(AgencyScope)
	if !ok {
		t.Fatalf("expected AgencyScope, got %T", scope)
	}
	if agency.AgencyID != "agency-1" {
		t.Fatalf("expected AgencyID=agency-1, got %q", agency.AgencyID)
	}
	if agency.AgencyName != "Test Agency" {
		t.Fatalf("expected AgencyName='Test Agency', got %q", agency.AgencyName)
	}
	if agency.ServerMeta.ServerName != "Test Server" {
		t.Fatalf("expected ServerName='Test Server', got %q", agency.ServerMeta.ServerName)
	}
	if agency.ServerMeta.ServerURL != "https://test.example.com" {
		t.Fatalf("expected ServerURL='https://test.example.com', got %q", agency.ServerMeta.ServerURL)
	}
}

func TestResolveScopeServerModeEmptyStore(t *testing.T) {
	server := models.ObaServer{
		ServerName:      "Empty Server",
		ObaBaseURL:      "https://empty.example.com",
		ObaApiKey:       "test-key",
		GtfsStaticFeeds: []string{"https://gtfs.example.com"},
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: "https://vehicle.example.com",
		}},
	}

	staticStore := gtfs.NewStaticStore()
	index := gtfs.NewRouteAgencyIndex()

	scope := ResolveScope(server, staticStore, index)

	serverScope, ok := scope.(ServerScope)
	if !ok {
		t.Fatalf("expected ServerScope, got %T", scope)
	}
	if len(serverScope.StaticAgencies) != 0 {
		t.Fatalf("expected no StaticAgencies (empty store), got %d", len(serverScope.StaticAgencies))
	}
}

func TestResolveScopeServerModeWithBundles(t *testing.T) {
	server := models.ObaServer{
		ServerName:      "Test Server",
		ObaBaseURL:      "https://multi.example.com",
		ObaApiKey:       "test-key",
		GtfsStaticFeeds: []string{"https://gtfs.example.com"},
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: "https://vehicle.example.com",
		}},
	}

	staticStore := gtfs.NewStaticStore()
	staticStore.Set(models.ServerKey("https://multi.example.com", "agency-A"), &models.StaticData{})
	staticStore.Set(models.ServerKey("https://multi.example.com", "agency-B"), &models.StaticData{})

	index := gtfs.NewRouteAgencyIndex()
	index.Replace(models.ServerKey("https://multi.example.com", ""), nil, nil, map[string]string{
		"agency-A": "Agency Alpha",
		"agency-B": "Agency Beta",
	})

	scope := ResolveScope(server, staticStore, index)
	serverScope := scope.(ServerScope)
	if len(serverScope.StaticAgencies) != 2 {
		t.Fatalf("expected 2 StaticAgencies, got %d", len(serverScope.StaticAgencies))
	}

	names := map[string]string{}
	for _, a := range serverScope.StaticAgencies {
		names[a.AgencyID] = a.AgencyName
	}
	if names["agency-A"] != "Agency Alpha" {
		t.Errorf("expected agency-A name 'Agency Alpha', got %q", names["agency-A"])
	}
	if names["agency-B"] != "Agency Beta" {
		t.Errorf("expected agency-B name 'Agency Beta', got %q", names["agency-B"])
	}
}

func TestResolveScopeIgnoresOtherServers(t *testing.T) {
	server := models.ObaServer{
		ServerName:      "Mine",
		ObaBaseURL:      "https://mine.example.com",
		ObaApiKey:       "test-key",
		GtfsStaticFeeds: []string{"https://gtfs.example.com"},
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: "https://vehicle.example.com",
		}},
	}

	staticStore := gtfs.NewStaticStore()
	// Bundle for another server — must not appear in Mine's scope.
	staticStore.Set(models.ServerKey("https://other.example.com", "agency-X"), &models.StaticData{})
	// Bundle for our server — must appear.
	staticStore.Set(models.ServerKey("https://mine.example.com", "agency-Mine"), &models.StaticData{})

	index := gtfs.NewRouteAgencyIndex()
	scope := ResolveScope(server, staticStore, index).(ServerScope)

	if len(scope.StaticAgencies) != 1 {
		t.Fatalf("expected 1 agency for Mine, got %d", len(scope.StaticAgencies))
	}
	if scope.StaticAgencies[0].AgencyID != "agency-Mine" {
		t.Fatalf("expected agency-Mine, got %q", scope.StaticAgencies[0].AgencyID)
	}
}

func TestReportAgencyMissingStaticFeedSanitizesURL(t *testing.T) {
	rec := report.CaptureSentry(t)
	rawURL := "https://url-user:url-password@oba.example.com/api?token=url-token"
	safeURL := "https://oba.example.com/api"

	ReportAgencyMissingStaticFeed(rawURL, "agency-1", "test-server")

	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("expected 1 report, got %d", len(events))
	}
	event := events[0]
	extra, ok := event.Contexts["extra"]
	if !ok {
		t.Fatalf("expected extra context, got %v", event.Contexts)
	}
	if got := extra["oba_base_url"]; got != safeURL {
		t.Errorf("oba_base_url context = %v, want %q", got, safeURL)
	}
	if len(event.Exception) > 0 {
		if !strings.Contains(event.Exception[0].Value, safeURL) {
			t.Errorf("exception does not contain safeURL %q: %v", safeURL, event.Exception[0].Value)
		}
	}

	for _, secret := range []string{"url-user", "url-password", "url-token"} {
		if strings.Contains(event.Message, secret) || strings.Contains(fmt.Sprint(event.Exception), secret) {
			t.Errorf("report leaked credential %q in message or exception", secret)
		}
		for _, tag := range event.Tags {
			if strings.Contains(tag, secret) {
				t.Errorf("report leaked credential %q in tag", secret)
			}
		}
		for contextName, context := range event.Contexts {
			for key, value := range context {
				if strings.Contains(fmt.Sprint(value), secret) {
					t.Errorf("report leaked credential %q in context %q field %q", secret, contextName, key)
				}
			}
		}
	}
}

func TestResolveScopeServerModeExcludesConfiguredAgencyEntries(t *testing.T) {
	const baseURL = "https://shared-scope.example.com"
	serverScoped := models.ObaServer{
		ServerName:      "Shared Server",
		ObaBaseURL:      baseURL,
		ObaApiKey:       "key",
		GtfsStaticFeeds: []string{"https://gtfs.example/merged.zip"},
		GtfsRTFeeds:     []models.GtfsRTFeed{{VehiclePositionURL: "https://rt.example/merged.pb"}},
	}
	agencyScoped := models.ObaServer{
		ServerName:      "Shared Solo",
		AgencyID:        "solo",
		AgencyName:      "Solo Agency",
		ObaBaseURL:      baseURL,
		ObaApiKey:       "key",
		GtfsStaticFeeds: []string{"https://gtfs.example/solo.zip"},
		GtfsRTFeeds:     []models.GtfsRTFeed{{VehiclePositionURL: "https://rt.example/solo.pb"}},
	}

	staticStore := gtfs.NewStaticStore()
	staticStore.SetConfiguredServers([]models.ObaServer{serverScoped, agencyScoped})
	staticStore.Set(models.ServerKey(baseURL, "agency-a"), &models.StaticData{})
	staticStore.Set(models.ServerKey(baseURL, "agency-b"), &models.StaticData{})
	staticStore.Set(agencyScoped.ServerKey(), &models.StaticData{})

	index := gtfs.NewRouteAgencyIndex()
	index.Replace(models.ServerKey(baseURL, ""), nil, nil, map[string]string{
		"agency-a": "Agency A",
		"agency-b": "Agency B",
		"solo":     "Solo Agency",
	})

	scope := ResolveScope(serverScoped, staticStore, index).(ServerScope)
	got := make(map[string]bool, len(scope.StaticAgencies))
	for _, agency := range scope.StaticAgencies {
		got[agency.AgencyID] = true
	}
	if got["solo"] {
		t.Fatalf("server scope included separately configured agency entry %q: %+v", "solo", scope.StaticAgencies)
	}
	if !got["agency-a"] || !got["agency-b"] || len(got) != 2 {
		t.Fatalf("server scope agencies = %+v, want agency-a and agency-b only", scope.StaticAgencies)
	}
	if len(scope.SeparateAgencies) != 1 || scope.SeparateAgencies["solo"] != agencyScoped.ServerName {
		t.Fatalf("separate agencies = %v, want solo under %q only", scope.SeparateAgencies, agencyScoped.ServerName)
	}
}

func TestResolveScope_UsesRouteAgencyIndexDeclaredAgenciesOverLeftoverSnapshot(t *testing.T) {
	const baseURL = "https://leftover.example.org"
	serverScoped := models.ObaServer{ServerName: "Scoped", ObaBaseURL: baseURL}

	staticStore := gtfs.NewStaticStore()
	staticStore.SetConfiguredServers([]models.ObaServer{serverScoped})
	staticStore.Set(models.ServerKey(baseURL, "a"), &models.StaticData{})
	// Leftover snapshot from a previously configured agency-scoped entry "b".
	staticStore.Set(models.ServerKey(baseURL, "b"), &models.StaticData{})

	index := gtfs.NewRouteAgencyIndex()
	index.Replace(serverScoped.ServerKey(), nil, nil, map[string]string{"a": "Agency A"})

	scope := ResolveScope(serverScoped, staticStore, index).(ServerScope)
	if len(scope.StaticAgencies) != 1 || scope.StaticAgencies[0].AgencyID != "a" {
		t.Fatalf("StaticAgencies = %+v, want only agency a", scope.StaticAgencies)
	}
}
