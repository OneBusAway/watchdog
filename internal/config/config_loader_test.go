package config

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
)

func TestLoadConfigFromFile(t *testing.T) {
	t.Run("ValidConfig", func(t *testing.T) {
		content := `[{
		"server_name": "Test Server",
		"agency_name": "Test Server",
		"oba_base_url": "https://test.example.com",
		"oba_api_key": "test-key",
		"gtfs_static_feeds": ["https://gtfs.example.com"],
		"gtfs_rt_feeds": [{"trip_update_url": "https://trip.example.com", "vehicle_position_url": "https://vehicle.example.com"}],
		"agency_id": "agency-1"
		}]`

		dir := t.TempDir()
		fp := filepath.Join(dir, "config.json")
		if err := os.WriteFile(fp, []byte(content), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		servers, err := loadConfigFromFile(fp, testLogger(), NewDroppedServersStore())
		if err != nil {
			t.Fatalf("loadConfigFromFile failed: %v", err)
		}

		if len(servers) != 1 {
			t.Fatalf("expected 1 server, got %d", len(servers))
		}

		expected := models.ObaServer{
			ServerName:      "Test Server",
			AgencyName:      "Test Server",
			ObaBaseURL:      "https://test.example.com",
			ObaApiKey:       "test-key",
			AgencyID:        "agency-1",
			GtfsStaticFeeds: []string{"https://gtfs.example.com"},
			GtfsRTFeeds: []models.GtfsRTFeed{{
				TripUpdateURL:      "https://trip.example.com",
				VehiclePositionURL: "https://vehicle.example.com",
			}},
		}

		if !reflect.DeepEqual(servers[0], expected) {
			t.Errorf("expected %+v, got %+v", expected, servers[0])
		}
	})

	t.Run("InvalidJSON", func(t *testing.T) {
		dir := t.TempDir()
		fp := filepath.Join(dir, "config.json")
		content := `{ this is not valid JSON }`
		if err := os.WriteFile(fp, []byte(content), 0o600); err != nil {
			t.Fatalf("write invalid config.json: %v", err)
		}

		if _, err := loadConfigFromFile(fp, testLogger(), NewDroppedServersStore()); err == nil {
			t.Errorf("expected error with invalid JSON, got none")
		}
	})

	t.Run("NonExistentFile", func(t *testing.T) {
		dir := t.TempDir()
		fp := filepath.Join(dir, "config.json")

		if _, err := loadConfigFromFile(fp, testLogger(), NewDroppedServersStore()); err == nil {
			t.Errorf("expected error for non-existent file, got none")
		}
	})
}

func TestLoadConfigFromURL(t *testing.T) {
	client := &http.Client{
		Timeout: 10 * time.Second,
	}
	ctx := context.Background()
	t.Run("ValidResponse", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`[{"server_name": "Test Server",
			 "agency_name": "Test Server",
			 "oba_base_url": "https://test.example.com",
			 "oba_api_key": "test-key",
			 "gtfs_static_feeds": ["https://gtfs.example.com"],
			 "gtfs_rt_feeds": [{"trip_update_url": "https://trip.example.com", "vehicle_position_url": "https://vehicle.example.com"}],
			 "agency_id": "agency-1"
			}]`))
		}))
		defer ts.Close()

		servers, err := loadConfigFromURL(ctx, client, ts.URL, "user", "pass", 1, testLogger(), NewDroppedServersStore())
		if err != nil {
			t.Fatalf("loadConfigFromURL failed: %v", err)
		}

		if len(servers) != 1 {
			t.Fatalf("Expected 1 server, got %d", len(servers))
		}

		expected := models.ObaServer{
			ServerName:      "Test Server",
			AgencyName:      "Test Server",
			ObaBaseURL:      "https://test.example.com",
			ObaApiKey:       "test-key",
			AgencyID:        "agency-1",
			GtfsStaticFeeds: []string{"https://gtfs.example.com"},
			GtfsRTFeeds: []models.GtfsRTFeed{{
				TripUpdateURL:      "https://trip.example.com",
				VehiclePositionURL: "https://vehicle.example.com",
			}},
		}

		if !reflect.DeepEqual(servers[0], expected) {
			t.Errorf("Expected server %+v, got %+v", expected, servers[0])
		}
	})

	t.Run("ErrorResponse", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer ts.Close()

		_, err := loadConfigFromURL(ctx, client, ts.URL, "", "", 1, testLogger(), NewDroppedServersStore())
		if err == nil {
			t.Errorf("Expected error with 500 response, got none")
		}
	})

	t.Run("InvalidJSONResponse", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{ this is not valid JSON }`))
		}))
		defer ts.Close()

		_, err := loadConfigFromURL(ctx, client, ts.URL, "", "", 1, testLogger(), NewDroppedServersStore())
		if err == nil {
			t.Errorf("Expected error for invalid JSON response, got none")
		}
	})
	t.Run("InvalidURL", func(t *testing.T) {
		_, err := loadConfigFromURL(ctx, client, "://invalid-url", "", "", 1, testLogger(), NewDroppedServersStore())
		if err == nil || !strings.Contains(err.Error(), "failed to create request") {
			t.Errorf("Expected request creation error, got: %v", err)
		}
	})
}

func TestLoadConfigFromURLResponseSizeLimit(t *testing.T) {
	tests := []struct {
		name      string
		bodySize  int
		wantError bool
	}{
		{name: "at limit is accepted", bodySize: maxRemoteConfigSize},
		{name: "over limit is rejected", bodySize: maxRemoteConfigSize + 1, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := append([]byte("[]"), bytes.Repeat([]byte(" "), tt.bodySize-2)...)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			defer ts.Close()

			servers, err := loadConfigFromURL(context.Background(), ts.Client(), ts.URL, "", "", 1, testLogger(), NewDroppedServersStore())
			if (err != nil) != tt.wantError {
				t.Fatalf("loadConfigFromURL error = %v, wantError %v", err, tt.wantError)
			}
			if !tt.wantError && len(servers) != 0 {
				t.Fatalf("expected empty config array, got %d servers", len(servers))
			}
			if tt.wantError && !strings.Contains(err.Error(), "exceeds maximum size") {
				t.Fatalf("expected size-limit error, got: %v", err)
			}
		})
	}
}

func TestValidateConfig(t *testing.T) {
	tests := []struct {
		name        string
		configFile  string
		configURL   string
		expectError bool
	}{
		{"Valid local config", "config.json", "", false},
		{"Valid remote config", "", "http://example.com/config.json", false},
		{"Both config file and URL", "config.json", "http://example.com/config.json", true},
		{"No config provided", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flag.CommandLine = flag.NewFlagSet(tt.name, flag.ContinueOnError)
			os.Args = []string{"cmd", "--config-file=" + tt.configFile, "--config-url=" + tt.configURL}

			_, _, err := parseFlags()

			if (err != nil) != tt.expectError {
				t.Errorf("Expected error: %v, got: %v", tt.expectError, err)
			}
		})
	}
}

func parseFlags() (string, string, error) {
	var (
		configFile = flag.String("config-file", "", "Path to a local JSON configuration file")
		configURL  = flag.String("config-url", "", "URL to a remote JSON configuration file")
	)
	flag.Parse()

	// Check if both configFile and configURL are empty
	if *configFile == "" && *configURL == "" {
		return "", "", fmt.Errorf("no configuration provided. Use --config-file or --config-url")
	}

	// Check if more than one configuration option is provided
	if (*configFile != "" && *configURL != "") || (*configFile != "" && len(flag.Args()) > 0) || (*configURL != "" && len(flag.Args()) > 0) {
		return "", "", fmt.Errorf("only one of --config-file, --config-url, or raw config params can be specified")
	}

	return *configFile, *configURL, nil
}

func TestValidateConfigFlags(t *testing.T) {
	tests := []struct {
		name        string
		configFile  string
		configURL   string
		extraArgs   []string
		expectError bool
	}{
		{"No config", "", "", nil, true},
		{"Valid local config", "config.json", "", nil, false},
		{"Valid remote config", "", "http://example.com/config.json", nil, false},
		{"Both config file and URL", "config.json", "http://example.com/config.json", nil, true},
		{"Config file with extra args", "config.json", "", []string{"extraArg"}, true},
		{"Config URL with extra args", "", "http://example.com/config.json", []string{"extraArg"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flag.CommandLine = flag.NewFlagSet(tt.name, flag.ContinueOnError)
			var output bytes.Buffer
			flag.CommandLine.SetOutput(&output)

			configFile := flag.String("config-file", "", "Path to config file")
			configURL := flag.String("config-url", "", "URL to config")

			args := []string{"cmd"}
			if tt.configFile != "" {
				args = append(args, "--config-file="+tt.configFile)
			}
			if tt.configURL != "" {
				args = append(args, "--config-url="+tt.configURL)
			}
			args = append(args, tt.extraArgs...)

			os.Args = args
			flag.CommandLine.Parse(args[1:])

			err := ValidateConfigFlags(configFile, configURL)

			if (err != nil) != tt.expectError {
				t.Errorf("Expected error: %v, got: %v", tt.expectError, err)
			}

			if err != nil {
				expected := ""
				if tt.configFile == "" && tt.configURL == "" {
					expected = "no configuration provided, either --config-file or --config-url must be specified"
				} else {
					expected = "only one of --config-file or --config-url"
				}

				if !strings.Contains(err.Error(), expected) {
					t.Errorf("Unexpected error message: %v", err)
				}
			}
		})
	}
}

func TestValidateFetchInterval(t *testing.T) {
	tests := []struct {
		name          string
		fetchInterval int
		expectError   bool
	}{
		{"positive interval", 30, false},
		{"minimum positive interval", 1, false},
		{"zero interval", 0, true},
		{"negative interval", -5, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateFetchInterval(tt.fetchInterval)
			if (err != nil) != tt.expectError {
				t.Errorf("ValidateFetchInterval(%d) error = %v, expectError = %v", tt.fetchInterval, err, tt.expectError)
			}
			if tt.expectError && err != nil {
				expected := "--fetch-interval must be greater than zero"
				if !strings.Contains(err.Error(), expected) {
					t.Errorf("ValidateFetchInterval(%d) error = %q, expected substring %q", tt.fetchInterval, err.Error(), expected)
				}
			}
		})
	}
}

func TestValidateHistoryRetentionDays(t *testing.T) {
	tests := []struct {
		days        int
		expectError bool
		wantMsg     string
	}{
		{days: 1, expectError: false},
		{days: 90, expectError: false},
		{days: 180, expectError: false},
		{days: MaxHistoryRetentionDays, expectError: false},
		{days: 0, expectError: true, wantMsg: "--history-retention-days must be greater than zero"},
		{days: -1, expectError: true, wantMsg: "--history-retention-days must be greater than zero"},
		{days: -90, expectError: true, wantMsg: "--history-retention-days must be greater than zero"},
		{days: MaxHistoryRetentionDays + 1, expectError: true, wantMsg: "--history-retention-days must be at most 106751"},
	}
	for _, tt := range tests {
		err := ValidateHistoryRetentionDays(tt.days)
		if (err != nil) != tt.expectError {
			t.Errorf("ValidateHistoryRetentionDays(%d) error = %v, expectError = %v", tt.days, err, tt.expectError)
		}
		if tt.expectError && err != nil && !strings.Contains(err.Error(), tt.wantMsg) {
			t.Errorf("ValidateHistoryRetentionDays(%d) error = %q, expected substring %q", tt.days, err.Error(), tt.wantMsg)
		}
	}
}

func TestRefreshConfig(t *testing.T) {
	obaServer := models.NewObaServer(
		"Test Server",
		"Test Server",
		"test-agency",
		"https://test.example.com",
		"test-key",
		[]string{"https://test.example.com/gtfs.zip"},
		[]models.GtfsRTFeed{{VehiclePositionURL: "https://test.example.com/vehicles"}},
	)

	cfg := NewConfig(
		4000,
		"testing",
		[]models.ObaServer{*obaServer},
	)

	client := &http.Client{
		Timeout: 10 * time.Second,
	}

	testLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject missing credentials too, not just wrong ones: this is the
		// only test in the repo that exercises Basic auth, and gating on
		// hasAuth would let a regression that stopped sending the header
		// entirely pass unnoticed.
		user, pass, hasAuth := r.BasicAuth()
		if !hasAuth || user != "testuser" || pass != "testpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[
					{
							"server_name": "Refreshed Test Server",
							"agency_name": "Refreshed Test Server",
							"oba_base_url": "https://refreshed.example.com",
							"oba_api_key": "refreshed-key",
							"gtfs_static_feeds": ["https://refreshed.example.com/gtfs.zip"],
							"gtfs_rt_feeds": [{"vehicle_position_url": "https://refreshed.example.com/vehicles"}],
							"agency_id": "agency-999"
					}
			]`)
	}))
	defer mockServer.Close()

	originalConfig := make([]models.ObaServer, len(cfg.Servers))
	copy(originalConfig, cfg.Servers)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() {
		cancel()
		<-done
	}()

	// onUpdated runs on refreshConfig's goroutine, so hand the payload back over
	// a channel rather than sharing a slice with the test body. Waiting on the
	// callback also makes the assertions below deterministic: refreshConfig
	// calls cfg.UpdateConfig before onUpdated, so once this fires the new
	// configuration is already applied.
	callbackServers := make(chan []models.ObaServer, 1)
	go func() {
		defer close(done)
		refreshConfig(ctx, client, mockServer.URL, "testuser", "testpass", cfg, NewDroppedServersStore(), testLogger, 100*time.Millisecond, 1, func(servers []models.ObaServer) {
			select {
			case callbackServers <- servers:
			default: // later refreshes tell us nothing new
			}
		})
	}()

	var refreshed []models.ObaServer
	select {
	case refreshed = <-callbackServers:
	case <-time.After(10 * time.Second):
		t.Fatal("onUpdated callback was never invoked with refreshed servers")
	}

	// Assert the payload itself, not just that something arrived: app.OnConfigUpdated
	// prunes every store from exactly this slice, so a callback firing with the
	// wrong servers is a real bug class. (A callback carrying no servers cannot
	// happen -- refreshConfig skips onUpdated for an empty config -- so length
	// alone would assert nothing.)
	if len(refreshed) != 1 || refreshed[0].AgencyID != "agency-999" {
		t.Fatalf("onUpdated received %d servers, want 1 with agency_id agency-999: %+v", len(refreshed), refreshed)
	}

	updatedServers := cfg.GetServers()

	if len(updatedServers) == 0 {
		t.Fatal("No servers found in updated configuration")
	}

	var found bool
	for _, s := range updatedServers {
		if s.AgencyID == "agency-999" && s.AgencyName == "Refreshed Test Server" {
			found = true
			break
		}
	}

	if !found {
		t.Errorf("Config not updated with refreshed server data. Original: %+v, Updated: %+v", originalConfig, updatedServers)
	}
}

// TestRefreshConfigKeepsPreviousConfigWhenResponseIsEmpty pins the guard that
// keeps a momentarily-empty config endpoint from taking the whole fleet down.
// decodeServers drops invalid entries rather than failing the document, so an
// empty slice here is indistinguishable from "every server was removed";
// applying it would stop collection for every server, and the refresh callback
// downstream would prune every store and retire every metric series.
func TestRefreshConfigKeepsPreviousConfigWhenResponseIsEmpty(t *testing.T) {
	// Signal each request so the assertions below run only after the endpoint
	// has actually been polled. Sleeping a fixed interval instead would let the
	// test pass vacuously on a loaded runner: if no refresh completed in time,
	// both assertions hold trivially and the guard is never exercised.
	served := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		w.Write([]byte(`[]`))
		select {
		case served <- struct{}{}:
		default:
		}
	}))
	defer ts.Close()

	existing := models.ObaServer{ServerName: "existing", AgencyID: "agency-a", ObaBaseURL: "https://existing.example.com"}
	cfg := NewConfig(4000, "testing", []models.ObaServer{existing})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() {
		cancel()
		<-done
	}()

	callbackFired := make(chan struct{}, 1)
	go func() {
		defer close(done)
		refreshConfig(ctx, ts.Client(), ts.URL, "", "", cfg, NewDroppedServersStore(),
			slog.New(slog.NewTextHandler(io.Discard, nil)), 10*time.Millisecond, 1,
			func(updated []models.ObaServer) {
				select {
				case callbackFired <- struct{}{}:
				default:
				}
			})
	}()

	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("config endpoint was never polled")
	}
	cancel()

	if got := len(cfg.GetServers()); got != 1 {
		t.Fatalf("expected the previous configuration to survive an empty response, got %d servers", got)
	}
	select {
	case <-callbackFired:
		t.Fatal("the refresh callback must not fire for an empty configuration; it prunes every store")
	default:
	}
}

func TestLoadConfigFromURLDoesNotExposeURLCredentials(t *testing.T) {
	rec := report.CaptureSentry(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	credentialURL := strings.Replace(ts.URL, "http://", "http://url-user:url-password@", 1) + "/config.json?api_key=query-secret"
	ts.Close() // Force a url.Error, which includes the requested URL in its message.
	_, err := loadConfigFromURL(context.Background(), ts.Client(), credentialURL, "", "", 1, testLogger(), NewDroppedServersStore())
	if err == nil {
		t.Fatal("expected request to fail")
	}

	for _, secret := range []string{"url-user", "url-password", "query-secret"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("returned error leaked %q: %v", secret, err)
		}
	}

	for _, event := range rec.Events() {
		if len(event.Exception) > 0 {
			for _, secret := range []string{"url-user", "url-password", "query-secret"} {
				if strings.Contains(event.Exception[0].Value, secret) {
					t.Errorf("Sentry exception leaked %q: %s", secret, event.Exception[0].Value)
				}
			}
		}
		for _, value := range event.Tags {
			for _, secret := range []string{"url-user", "url-password", "query-secret"} {
				if strings.Contains(value, secret) {
					t.Errorf("Sentry tag leaked %q: %s", secret, value)
				}
			}
		}
	}
}

type errReader string

func (e errReader) Read([]byte) (int, error) {
	return 0, fmt.Errorf("%s", string(e))
}

func TestLoadConfigFromURLDoesNotExposeAuthPass(t *testing.T) {
	const (
		authUser = "config-user"
		authPass = "super/secret@auth-pass"
	)

	assertRedacted := func(t *testing.T, err error, rec *report.RecordingTransport, wantMarker bool) {
		t.Helper()
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if strings.Contains(err.Error(), authPass) {
			t.Fatalf("returned error leaked authPass: %v", err)
		}
		if wantMarker && !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in returned error: %v", err)
		}
		events := rec.Events()
		if len(events) == 0 {
			t.Fatal("expected Sentry events to be captured")
		}
		for _, event := range events {
			if len(event.Exception) > 0 && strings.Contains(event.Exception[0].Value, authPass) {
				t.Fatalf("Sentry exception leaked authPass: %s", event.Exception[0].Value)
			}
			for _, value := range event.Tags {
				if strings.Contains(value, authPass) {
					t.Fatalf("Sentry tag leaked authPass: %s", value)
				}
			}
		}
	}

	t.Run("request creation error", func(t *testing.T) {
		rec := report.CaptureSentry(t)
		client := &http.Client{}
		badURL := "https://config.example.com/\n?pass=" + authPass

		_, err := LoadConfigFromURL(context.Background(), client, badURL, authUser, authPass, 1, testLogger(), NewDroppedServersStore())
		assertRedacted(t, err, rec, false)
	})

	t.Run("transport error", func(t *testing.T) {
		rec := report.CaptureSentry(t)
		client := &http.Client{
			Transport: &mockRoundTripper{
				handler: func(*http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("upstream rejected password %s", authPass)
				},
			},
		}

		_, err := LoadConfigFromURL(context.Background(), client, "https://config.example.com/config.json", authUser, authPass, 1, testLogger(), NewDroppedServersStore())
		assertRedacted(t, err, rec, true)
	})

	t.Run("body read error", func(t *testing.T) {
		rec := report.CaptureSentry(t)
		client := &http.Client{
			Transport: &mockRoundTripper{
				handler: func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(errReader("stream broke with secret " + authPass)),
					}, nil
				},
			},
		}

		_, err := LoadConfigFromURL(context.Background(), client, "https://config.example.com/config.json", authUser, authPass, 1, testLogger(), NewDroppedServersStore())
		assertRedacted(t, err, rec, true)
	})
}

func TestLoadConfigFromURL_RedirectDoesNotLeakQueryCredentialsInReferer(t *testing.T) {
	const querySecret = "CONFIGTOKENSECRET"
	var gotReferer, gotRawQuery string
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Referer()
		gotRawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{
			"server_name": "Redirected",
			"agency_name": "Redirected",
			"oba_base_url": "https://oba.example.com",
			"oba_api_key": "key",
			"gtfs_static_feeds": ["https://gtfs.example.com/static.zip"],
			"gtfs_rt_feeds": [{"vehicle_position_url": "https://rt.example.com/vp.pb"}],
			"agency_id": "a1"
		}]`))
	}))
	defer destination.Close()

	var sourceSawToken bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceSawToken = r.URL.Query().Get("token") == querySecret
		http.Redirect(w, r, destination.URL+"/config.json", http.StatusFound)
	}))
	defer source.Close()

	servers, err := loadConfigFromURL(context.Background(), source.Client(), source.URL+"/config.json?token="+querySecret, "", "", 0, testLogger(), NewDroppedServersStore())
	if err != nil {
		t.Fatalf("loadConfigFromURL: %v", err)
	}
	if len(servers) != 1 || servers[0].AgencyID != "a1" {
		t.Fatalf("unexpected servers: %+v", servers)
	}
	if !sourceSawToken {
		t.Fatal("first request did not receive the query token")
	}
	if strings.Contains(gotReferer, querySecret) || strings.Contains(gotReferer, "token=") {
		t.Fatalf("cross-origin Referer %q leaked query token", gotReferer)
	}
	if strings.Contains(gotRawQuery, querySecret) || strings.Contains(gotRawQuery, "token=") {
		t.Fatalf("cross-origin query %q leaked query token", gotRawQuery)
	}
}
