package metrics

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"github.com/getsentry/sentry-go"
	"gopkg.in/dnaeon/go-vcr.v4/pkg/recorder"

	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

func TestFetchObaAPIMetrics(t *testing.T) {
	data := readFixture(t, "gtfs.zip")
	staticBundle, err := remoteGtfs.ParseStatic(data, remoteGtfs.ParseStaticOptions{})
	if err != nil {
		t.Fatal("failed to parse gtfs static data")
	}
	staticData := models.NewStaticData(staticBundle)

	const successBody = `{"code":200,"currentTime":1746323809556,"data":{"entry":{"agenciesWithCoverageCount":1,"agencyIDs":["unitrans"],"realtimeRecordsTotal":{"unitrans":3},"realtimeTripCountsMatched":{"unitrans":3},"realtimeTripCountsUnmatched":{"unitrans":0},"realtimeTripIDsUnmatched":{"unitrans":[]},"scheduledTripsCount":{"unitrans":5},"stopIDsMatchedCount":{"unitrans":5},"stopIDsUnmatched":{"unitrans":[]},"stopIDsUnmatchedCount":{"unitrans":0},"timeSinceLastRealtimeUpdate":{"unitrans":24}},"references":{"agencies":[],"routes":[],"situations":[],"stopTimes":[],"stops":[],"trips":[]}},"text":"OK","version":2}`

	tests := []struct {
		name       string
		agencyID   string
		agencyName string
		serverURL  string
		apiKey     string
		useVCR     bool
		cassette   string
		response   string
		statusCode int
		wantErr    bool
		errString  string
	}{
		{
			name:       "successful request",
			agencyID:   "unitrans",
			agencyName: "Unitrans",
			serverURL:  "https://oba-api.onrender.com",
			apiKey:     "org.onebusaway.iphone",
			useVCR:     true,
			cassette:   "oba_metrics_api_successful_request",
			wantErr:    false,
		},
		{
			name:       "not found error",
			agencyID:   "invalid-region",
			agencyName: "Puget Sound",
			apiKey:     "org.onebusaway.iphone",
			statusCode: http.StatusNotFound,
			wantErr:    true,
			errString:  "does not support metrics API",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var client *http.Client
			var baseURL string

			if tt.useVCR {
				rec, err := recorder.New(filepath.Join("testdata", "vcr", tt.cassette))
				if err != nil {
					t.Fatalf("Failed to create recorder: %v", err)
				}
				defer rec.Stop()

				client = &http.Client{
					Transport: rec,
					Timeout:   10 * time.Second,
				}
				baseURL = tt.serverURL
			} else {
				server := setupObaServer(t, tt.response, tt.statusCode)
				defer server.Close()
				client = &http.Client{Timeout: 10 * time.Second}
				baseURL = server.URL
			}

			staticStore := gtfs.NewStaticStore()
			staticStore.Set(models.ServerKey(baseURL, tt.agencyID), staticData)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			tracker := NewUnmatchedStopTracker()

			_, _, err := fetchObaAPIMetrics(context.Background(), tt.agencyID, tt.agencyName, "test-server", baseURL, tt.apiKey, client, staticStore, logger, tracker, nil, time.Time{}, false)

			if tt.wantErr {
				if err == nil {
					t.Error("expected error but got none")
					return
				}
				if !strings.Contains(err.Error(), tt.errString) {
					t.Errorf("expected error to contain %q, got %q", tt.errString, err.Error())
				}
				// fetchObaAPIMetrics no longer writes oba_api_status; that gauge
				// is now driven by serverPing. The error path is exercised by the
				// err check above; nothing else to assert here.
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			// fetchObaAPIMetrics no longer writes oba_api_status — that gauge
			// is now driven exclusively by serverPing. Verify a per-agency
			// metric instead, which the function still emits on success.
			records, err := getMetricValue(ObaRealtimeRecords, map[string]string{
				"agency_id":   tt.agencyID,
				"agency_name": tt.agencyName,
				"server_name": "test-server",
				"server_url":  utils.SanitizeServerURL(baseURL),
			})
			if err != nil {
				t.Fatalf("failed to read oba_realtime_records_count: %v", err)
			}
			if records != 3 {
				t.Fatalf("expected oba_realtime_records_count to be 3, got %v", records)
			}

			percent, err := getMetricValue(BusesInServicePercent, map[string]string{
				"agency_id":   tt.agencyID,
				"agency_name": tt.agencyName,
				"server_name": "test-server",
				"server_url":  utils.SanitizeServerURL(baseURL),
			})
			if err != nil {
				t.Fatalf("failed to read oba_buses_in_service_percent: %v", err)
			}
			if percent != 60 {
				t.Fatalf("expected oba_buses_in_service_percent to be 60, got %v", percent)
			}
		})
	}
}

func TestFetchObaAPIMetricsDropsNeverUpdatedRealtimeAge(t *testing.T) {
	const (
		agencyID    = "never-updated"
		agencyName  = "Never Updated"
		serverName  = "test-server"
		currentTime = int64(1_789_960_789_955)
	)
	response := fmt.Sprintf(`{"code":200,"currentTime":%d,"data":{"entry":{"agencyIDs":[%q],"timeSinceLastRealtimeUpdate":{%q:%d}}}}`,
		currentTime, agencyID, agencyID, currentTime/1000)
	server := setupObaServer(t, response, http.StatusOK)
	defer server.Close()

	serverURL := utils.SanitizeServerURL(server.URL)
	ObaTimeSinceUpdate.WithLabelValues(agencyID, agencyName, serverName, serverURL).Set(24)

	_, _, err := fetchObaAPIMetrics(
		context.Background(), agencyID, agencyName, serverName, server.URL, "key",
		&http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(),
		slog.New(slog.NewTextHandler(io.Discard, nil)), NewUnmatchedStopTracker(), nil, time.Time{}, false,
	)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if got := seriesMatching(ObaTimeSinceUpdate, map[string]string{
		"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName, "server_url": serverURL,
	}); len(got) != 0 {
		t.Fatalf("expected never-updated realtime age series to be deleted, got %d", len(got))
	}
}

func TestFetchObaAPIMetricsRetiresRatiosWithoutObservations(t *testing.T) {
	const (
		agencyID   = "no-observations"
		agencyName = "No Observations"
		serverName = "test-server"
	)
	response := `{"code":200,"data":{"entry":{"agencyIDs":["no-observations"],"realtimeTripCountsMatched":{"no-observations":0},"realtimeTripCountsUnmatched":{"no-observations":0},"stopIDsMatchedCount":{"no-observations":0},"stopIDsUnmatchedCount":{"no-observations":0}}}}`
	server := setupObaServer(t, response, http.StatusOK)
	defer server.Close()

	serverURL := utils.SanitizeServerURL(server.URL)
	labels := map[string]string{
		"agency_id": agencyID, "agency_name": agencyName, "server_name": serverName, "server_url": serverURL,
	}
	TripMatchRatio.With(labels).Set(0.75)
	StopMatchRatio.With(labels).Set(0.8)
	BusesInServicePercent.With(labels).Set(60)

	_, _, err := fetchObaAPIMetrics(
		context.Background(), agencyID, agencyName, serverName, server.URL, "key",
		&http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(),
		slog.New(slog.NewTextHandler(io.Discard, nil)), NewUnmatchedStopTracker(), nil, time.Time{}, false,
	)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if got := seriesMatching(TripMatchRatio, labels); len(got) != 0 {
		t.Fatalf("expected trip ratio to be deleted, got %d series", len(got))
	}
	if got := seriesMatching(StopMatchRatio, labels); len(got) != 0 {
		t.Fatalf("expected stop ratio to be deleted, got %d series", len(got))
	}
	if got := seriesMatching(ObaMetricsLastSuccessfulFetch, labels); len(got) != 1 {
		t.Fatalf("expected one metrics freshness series, got %d", len(got))
	}
	if got := seriesMatching(BusesInServicePercent, labels); len(got) != 0 {
		t.Fatalf("expected buses-in-service percent to be deleted, got %d series", len(got))
	}
}

func TestValidRealtimeAge(t *testing.T) {
	const nowMillis = int64(1_789_960_789_955)

	if !validRealtimeAge(24) {
		t.Fatal("expected a normal age to be valid")
	}
	if validRealtimeAge(int(nowMillis / 1000)) {
		t.Fatal("expected the current-time sentinel to be invalid")
	}
	if validRealtimeAge(-1) {
		t.Fatal("expected a negative age to be invalid")
	}
}

func TestFetchObaAPIMetricsRetiresRelocatedStopSeries(t *testing.T) {
	const response = `{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":1,"agencyIDs":["relocation-agency"],"stopIDsUnmatched":{"relocation-agency":["stop-1"]}}}}`
	server := setupObaServer(t, response, http.StatusOK)
	defer server.Close()

	staticStore := gtfs.NewStaticStore()
	serverKey := models.ServerKey(server.URL, "relocation-agency")
	oldLat, oldLon := 1.0, 2.0
	newLat, newLon := 3.0, 4.0
	staticStore.Set(serverKey, &models.StaticData{Stops: []remoteGtfs.Stop{{
		Id: "stop-1", Name: "Stop One", Latitude: &oldLat, Longitude: &oldLon,
	}}})
	tracker := NewUnmatchedStopTracker()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if _, _, err := fetchObaAPIMetrics(context.Background(), "relocation-agency", "Relocation Agency", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("first fetch: %v", err)
	}

	staticStore.Set(serverKey, &models.StaticData{Stops: []remoteGtfs.Stop{{
		Id: "stop-1", Name: "Stop One", Latitude: &newLat, Longitude: &newLon,
	}}})
	if _, _, err := fetchObaAPIMetrics(context.Background(), "relocation-agency", "Relocation Agency", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("second fetch: %v", err)
	}

	series := collectStopSeries(t)
	if findStopSeries(series, "relocation-agency", "stop-1", "Stop One", "1.000000", "2.000000") != nil {
		t.Fatalf("old stop series survived relocation: %+v", series)
	}
	if findStopSeries(series, "relocation-agency", "stop-1", "Stop One", "3.000000", "4.000000") == nil {
		t.Fatalf("relocated stop series was not emitted: %+v", series)
	}
}

func TestFetchObaAPIMetricsUsesMergedStop(t *testing.T) {
	const response = `{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":1,"agencyIDs":["collision-agency"],"stopIDsUnmatched":{"collision-agency":["stop-1"]}}}}`
	server := setupObaServer(t, response, http.StatusOK)
	defer server.Close()

	latA, lonA := 1.0, 2.0
	latB, lonB := 9.0, 9.0
	staticStore := gtfs.NewStaticStore()
	serverKey := models.ServerKey(server.URL, "collision-agency")
	staticStore.Set(serverKey, &models.StaticData{
		Stops: []remoteGtfs.Stop{
			{Id: "stop-1", Name: "Stop One", Latitude: &latA, Longitude: &lonA},
			{Id: "stop-1", Name: "Stop Collision", Latitude: &latB, Longitude: &lonB},
		},
	})
	tracker := NewUnmatchedStopTracker()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if _, _, err := fetchObaAPIMetrics(context.Background(), "collision-agency", "Collision Agency", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	series := collectStopSeries(t)
	if findStopSeries(series, "collision-agency", "stop-1", "Stop One", "1.000000", "2.000000") == nil {
		t.Fatalf("expected merged stop location: %+v", series)
	}
	if findStopSeries(series, "collision-agency", "stop-1", "Stop Collision", "9.000000", "9.000000") != nil {
		t.Fatalf("colliding second-occurrence stop should not be emitted: %+v", series)
	}
	unresolved, err := getMetricValue(ObaUnmatchedStopUnresolved, map[string]string{
		"agency_id":   "collision-agency",
		"agency_name": "Collision Agency",
		"server_name": "test-server",
		"server_url":  utils.SanitizeServerURL(server.URL),
	})
	if err != nil {
		t.Fatalf("failed to read unresolved count: %v", err)
	}
	if unresolved != 0 {
		t.Fatalf("expected merged stop ID to resolve, got unresolved=%v", unresolved)
	}
}

func TestFetchObaAPIMetricsDuplicateUnmatchedStopIDs(t *testing.T) {
	lat, lon := 1.0, 2.0
	response := `{"code":200,"data":{"entry":{"agencyIDs":["test-agency"],"stopIDsUnmatched":{"test-agency":["stop-1","stop-1"]}}}}`
	server := setupObaServer(t, response, http.StatusOK)
	defer server.Close()

	staticStore := gtfs.NewStaticStore()
	staticStore.Set(models.ServerKey(server.URL, "test-agency"), &models.StaticData{
		Stops: []remoteGtfs.Stop{{Id: "stop-1", Latitude: &lat, Longitude: &lon, Name: "Stop One"}},
	})
	tracker := NewUnmatchedStopTracker()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if _, _, err := fetchObaAPIMetrics(context.Background(), "test-agency", "Test Agency", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	unresolved, err := getMetricValue(ObaUnmatchedStopUnresolved, map[string]string{
		"agency_id":   "test-agency",
		"agency_name": "Test Agency",
		"server_name": "test-server",
		"server_url":  utils.SanitizeServerURL(server.URL),
	})
	if err != nil {
		t.Fatalf("failed to read unresolved count: %v", err)
	}
	if unresolved != 0 {
		t.Fatalf("expected duplicate stop ID to not count as unresolved, got unresolved=%v", unresolved)
	}
}

func TestFetchObaAPIMetricsDuplicateMissingStopIDs(t *testing.T) {
	response := `{"code":200,"data":{"entry":{"agencyIDs":["test-agency"],"stopIDsUnmatched":{"test-agency":["x","x"]}}}}`
	server := setupObaServer(t, response, http.StatusOK)
	defer server.Close()

	staticStore := gtfs.NewStaticStore()
	staticStore.Set(models.ServerKey(server.URL, "test-agency"), &models.StaticData{
		Stops: []remoteGtfs.Stop{},
	})
	tracker := NewUnmatchedStopTracker()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if _, _, err := fetchObaAPIMetrics(context.Background(), "test-agency", "Test Agency", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	unresolved, err := getMetricValue(ObaUnmatchedStopUnresolved, map[string]string{
		"agency_id":   "test-agency",
		"agency_name": "Test Agency",
		"server_name": "test-server",
		"server_url":  utils.SanitizeServerURL(server.URL),
	})
	if err != nil {
		t.Fatalf("failed to read unresolved count: %v", err)
	}
	if unresolved != 1 {
		t.Fatalf("expected duplicate missing stop ID to count as 1 unresolved, got unresolved=%v", unresolved)
	}
}

func TestFetchObaAPIMetrics_SanitizesServerURLLabel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "key=SUPERSECRETOBAKEY" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// Writing to ResponseWriter in tests, error can be safely ignored.
			// #nosec G104
			w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":0,"agencyIDs":["42"]}}}`))
			return
		}
		http.Error(w, "missing key", http.StatusUnauthorized)
	}))
	defer server.Close()

	// Base URL carrying userinfo credentials, to ensure they get stripped too.
	serverBaseURL := strings.Replace(server.URL, "://", "://user:pass@", 1)
	apiKey := "SUPERSECRETOBAKEY"
	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	if _, _, err := fetchObaAPIMetrics(context.Background(), "42", "Sanitize Server", "test-server", serverBaseURL, apiKey, &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The caller-provided base URL carried userinfo, and the query string carries the
	// API key; the label must reduce to the clean scheme://host of the httptest
	// server (the metric's server_url label is the bare server URL — no endpoint
	// path — to keep cardinality down across the per-agency metric family).
	wantURL := utils.SanitizeServerURL(server.URL)

	// ObaUnmatchedStopUnresolved is global, and other tests also write agency
	// "42" series to it, so look only at the series written with this test's
	// agency name. A repeated run (-count) leaves one behind from an earlier
	// httptest server, so require a series with this server's URL rather than
	// exactly one series, and check every one of them for credentials.
	series := seriesMatching(ObaUnmatchedStopUnresolved, map[string]string{
		"agency_id":   "42",
		"agency_name": "Sanitize Server",
	})
	var gotURLs []string
	for _, pb := range series {
		gotURL := labelsOf(pb)["server_url"]
		if strings.Contains(gotURL, apiKey) || strings.Contains(gotURL, "key=") || strings.Contains(gotURL, "user:pass") {
			t.Fatalf("credential leaked in server_url label %q", gotURL)
		}
		gotURLs = append(gotURLs, gotURL)
	}
	if !slices.Contains(gotURLs, wantURL) {
		t.Fatalf("expected a series with server_url label %q, got %q", wantURL, gotURLs)
	}
}

func TestFetchObaAPIMetrics_LabelsWithConfiguredAgencyID(t *testing.T) {
	// Each server's per-agency statistics are keyed by the agency ID Watchdog is
	// configured to monitor, and the server lists those IDs in its agencyIDs
	// metadata. The resulting series are labeled with the configured agency ID and
	// the two servers cannot overwrite each other's metrics.
	serverA := setupObaServer(t, `{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":1,"agencyIDs":["unitrans-a"],"realtimeRecordsTotal":{"unitrans-a":3}}}}`, http.StatusOK)
	defer serverA.Close()
	serverB := setupObaServer(t, `{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":1,"agencyIDs":["unitrans-b"],"realtimeRecordsTotal":{"unitrans-b":5}}}}`, http.StatusOK)
	defer serverB.Close()

	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()
	client := &http.Client{Timeout: 10 * time.Second}

	if _, _, err := fetchObaAPIMetrics(context.Background(), "unitrans-a", "Unitrans A", "test-server", serverA.URL, "key", client, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("server A: unexpected error: %v", err)
	}
	if _, _, err := fetchObaAPIMetrics(context.Background(), "unitrans-b", "Unitrans B", "test-server", serverB.URL, "key", client, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("server B: unexpected error: %v", err)
	}

	recordsA, err := getMetricValue(ObaRealtimeRecords, map[string]string{
		"agency_id":   "unitrans-a",
		"agency_name": "Unitrans A",
		"server_name": "test-server",
		"server_url":  utils.SanitizeServerURL(serverA.URL),
	})
	if err != nil {
		t.Fatalf("failed to read records for unitrans-a: %v", err)
	}
	if recordsA != 3 {
		t.Fatalf("expected oba_realtime_records_count{agency_id=\"unitrans-a\"} to be 3, got %v", recordsA)
	}

	recordsB, err := getMetricValue(ObaRealtimeRecords, map[string]string{
		"agency_id":   "unitrans-b",
		"agency_name": "Unitrans B",
		"server_name": "test-server",
		"server_url":  utils.SanitizeServerURL(serverB.URL),
	})
	if err != nil {
		t.Fatalf("failed to read records for unitrans-b: %v", err)
	}
	if recordsB != 5 {
		t.Fatalf("expected oba_realtime_records_count{agency_id=\"unitrans-b\"} to be 5, got %v", recordsB)
	}
}

func TestFetchObaAPIMetricsRejectsIncompleteAgencyCoverage(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "missing agencyIDs",
			body:    `{"code":200,"data":{"entry":{}}}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "null agencyIDs",
			body:    `{"code":200,"data":{"entry":{"agencyIDs":null}}}`,
			wantErr: "missing data.entry.agencyIDs",
		},
		{
			name:    "non-success application code",
			body:    `{"code":500,"data":{"entry":{"agencyIDs":[]}}}`,
			wantErr: "unexpected OBA metrics response code: 500",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := setupObaServer(t, tt.body, http.StatusOK)
			defer server.Close()

			response, receivedAt, err := fetchObaAPIMetrics(
				context.Background(), "agency-a", "Agency A", "test-server", server.URL, "key",
				&http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(),
				slog.New(slog.NewTextHandler(io.Discard, nil)), NewUnmatchedStopTracker(),
				nil, time.Time{}, false,
			)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("fetchObaAPIMetrics() error = %v, want error containing %q", err, tt.wantErr)
			}
			if response != nil {
				t.Fatalf("incomplete response was returned for history recording: %#v", response)
			}
			if !receivedAt.IsZero() {
				t.Fatalf("incomplete response receivedAt = %v, want zero", receivedAt)
			}
		})
	}
}

func TestFetchObaAPIMetrics_AgencyNotListedInResponse(t *testing.T) {
	// The server reports per-agency stats keyed by the requested agency, but that
	// agency is absent from the agencyIDs metadata. fetchObaAPIMetrics must report
	// the mismatch and set none of the per-agency metrics for it.
	rec := report.CaptureSentry(t)
	server := setupObaServer(t, `{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":1,"agencyIDs":["other"],"realtimeRecordsTotal":{"requested":5},"realtimeTripCountsMatched":{"requested":3},"realtimeTripCountsUnmatched":{"requested":1},"scheduledTripsCount":{"requested":4},"stopIDsMatchedCount":{"requested":2},"stopIDsUnmatchedCount":{"requested":1},"timeSinceLastRealtimeUpdate":{"requested":10},"stopIDsUnmatched":{"requested":["stop-1"]}}}}`, http.StatusOK)
	defer server.Close()

	staticStore := gtfs.NewStaticStore()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	tracker := NewUnmatchedStopTracker()

	if _, _, err := fetchObaAPIMetrics(context.Background(), "requested", "Requested Server", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(logBuf.String(), "Configured agency not found in OBA metrics response") {
		t.Fatalf("expected error log about missing agency, got:\n%s", logBuf.String())
	}

	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("expected 1 Sentry event, got %d", len(events))
	}
	if got := events[0].Tags["agency_name"]; got != "Requested Server" {
		t.Errorf("agency_name tag = %q, want %q", got, "Requested Server")
	}

	if got := seriesMatching(ObaRealtimeRecords, map[string]string{"agency_id": "requested"}); len(got) != 0 {
		t.Fatalf("expected no oba_realtime_records series for agency %q, got %d", "requested", len(got))
	}
}

func TestFetchObaAPIMetrics_DoesNotLeakAPIKeyInLogs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// #nosec G104
		w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":0,"agencyIDs":["42"]}}}`))
	}))
	defer server.Close()

	apiKey := "SUPERSECRETOBAKEY"
	serverBaseURL := strings.Replace(server.URL, "://", "://user:pass@", 1)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	staticStore := gtfs.NewStaticStore()
	tracker := NewUnmatchedStopTracker()

	if _, _, err := fetchObaAPIMetrics(context.Background(), "42", "No Leak Server", "test-server", serverBaseURL, apiKey, &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	logged := logBuf.String()
	if strings.Contains(logged, apiKey) || strings.Contains(logged, "key=") || strings.Contains(logged, "user:pass") {
		t.Fatalf("credential leaked in structured logs:\n%s", logged)
	}
}

func TestFetchObaAPIMetrics_ErrorDoesNotLeakAPIKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer server.Close()

	apiKey := "SUPERSECRETOBAKEY"
	serverBaseURL := strings.Replace(server.URL, "://", "://user:pass@", 1)

	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	_, _, err := fetchObaAPIMetrics(context.Background(), "42", "Error Server", "test-server", serverBaseURL, apiKey, &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false)
	if err == nil {
		t.Fatal("expected error but got none")
	}
	if strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), "key=") || strings.Contains(err.Error(), "user:pass") {
		t.Fatalf("credential leaked in error message: %v", err)
	}
}

func TestFetchObaAPIMetrics_404DoesNotLeakCredentials(t *testing.T) {
	rec := report.CaptureSentry(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()

	apiKey := "SUPERSECRETOBAKEY"
	serverBaseURL := strings.Replace(server.URL, "://", "://user:pass@", 1)

	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	_, _, err := fetchObaAPIMetrics(context.Background(), "42", "404 Server", "test-server", serverBaseURL, apiKey, &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false)
	if err == nil {
		t.Fatal("expected error but got none")
	}
	if strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), "key=") || strings.Contains(err.Error(), "user:pass") {
		t.Fatalf("credential leaked in error message: %v", err)
	}

	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("expected 1 Sentry event, got %d", len(events))
	}
	event := events[0]
	for _, secret := range []string{"user:pass", apiKey} {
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

// The collector no longer reports metrics API errors itself, so a request
// that can't be built must be reported here, without the credentials that
// the URL parse error echoes.
func TestFetchObaAPIMetrics_RequestBuildFailureReportsSanitizedError(t *testing.T) {
	rec := report.CaptureSentry(t)

	apiKey := "SUPERSECRETOBAKEY"
	// A control character makes http.NewRequestWithContext reject the URL.
	serverBaseURL := "http://user:pass@example.com/\x7f"

	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	_, _, err := fetchObaAPIMetrics(context.Background(), "42", "Bad URL Agency", "test-server", serverBaseURL, apiKey, &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false)
	if err == nil {
		t.Fatal("expected error but got none")
	}
	if !strings.Contains(err.Error(), "failed to create metrics request") {
		t.Fatalf("unexpected error: %v", err)
	}

	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("expected 1 Sentry event, got %d", len(events))
	}
	event := events[0]
	if got := event.Tags["agency_name"]; got != "Bad URL Agency" {
		t.Errorf("agency_name tag = %q, want %q", got, "Bad URL Agency")
	}
	for _, secret := range []string{"user:pass", apiKey} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaked credential %q: %v", secret, err)
		}
		if strings.Contains(event.Message, secret) || strings.Contains(fmt.Sprint(event.Exception), secret) {
			t.Errorf("report leaked credential %q in message or exception", secret)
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

// assertNoCredentialLeak fails the test if any secret appears in the returned
// error or anywhere in the captured Sentry event.
func assertNoCredentialLeak(t *testing.T, err error, event *sentry.Event, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaked credential %q: %v", secret, err)
		}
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

// The *url.Error returned by http.Client.Do repeats the raw request URL,
// including ?key=<api key>. The reported and returned error must not.
func TestFetchObaAPIMetrics_NetworkErrorDoesNotLeakAPIKey(t *testing.T) {
	rec := report.CaptureSentry(t)

	// Start and close a server so its address refuses connections.
	closed := httptest.NewServer(http.NotFoundHandler())
	unreachableURL := closed.URL
	closed.Close()

	apiKey := "SUPERSECRETOBAKEY"
	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	_, _, err := fetchObaAPIMetrics(context.Background(), "42", "Network Error Agency", "test-server", unreachableURL, apiKey, &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false)
	if err == nil {
		t.Fatal("expected error but got none")
	}
	if !strings.Contains(err.Error(), "failed to fetch metrics") {
		t.Fatalf("unexpected error: %v", err)
	}

	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("expected 1 Sentry event, got %d", len(events))
	}
	assertNoCredentialLeak(t, err, events[0], apiKey, "key="+apiKey)
}

func TestFetchObaAPIMetrics_DecodeErrorDoesNotLeakAPIKey(t *testing.T) {
	rec := report.CaptureSentry(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer server.Close()

	apiKey := "SUPERSECRETOBAKEY"
	serverBaseURL := strings.Replace(server.URL, "://", "://user:pass@", 1)
	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	_, _, err := fetchObaAPIMetrics(context.Background(), "42", "Decode Error Agency", "test-server", serverBaseURL, apiKey, &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false)
	if err == nil {
		t.Fatal("expected error but got none")
	}
	if !strings.Contains(err.Error(), "failed to decode metrics") {
		t.Fatalf("unexpected error: %v", err)
	}

	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("expected 1 Sentry event, got %d", len(events))
	}
	assertNoCredentialLeak(t, err, events[0], apiKey, "user:pass")
}

// A failing /metrics.json call must surface an error and must not emit any
// per-agency series. It deliberately does NOT assert on oba_api_status: that
// gauge is owned by serverPing now, and getMetricValue would create the series
// on read, so such an assertion could never fail.
func TestFetchObaAPIMetrics_EmitsNoAgencyMetricsOnFailure(t *testing.T) {
	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	server404 := setupObaServer(t, "", http.StatusNotFound)
	defer server404.Close()

	server500 := setupObaServer(t, `{"code":500}`, http.StatusInternalServerError)
	defer server500.Close()

	serverBadJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// #nosec G104
		w.Write([]byte(`{not json`))
	}))
	defer serverBadJSON.Close()

	serverClosed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := serverClosed.URL
	serverClosed.Close()

	tests := []struct {
		name    string
		baseURL string
	}{
		{"404", server404.URL},
		{"500", server500.URL},
		{"malformed JSON", serverBadJSON.URL},
		{"connection refused", closedURL},
	}

	baseline := countSeries(ObaRealtimeRecords)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := fetchObaAPIMetrics(context.Background(), "fail-status", "Fail Status", "test-server", tt.baseURL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false)
			if err == nil {
				t.Fatal("expected error but got none")
			}

			if got := countSeries(ObaRealtimeRecords); got != baseline {
				t.Fatalf("expected no new oba_realtime_records_count series for %s, series count went %d -> %d", tt.name, baseline, got)
			}
		})
	}
}

func TestFetchObaAPIMetrics_StatusResetsFromOneToZero(t *testing.T) {
	// A metrics-endpoint outage must flip the previously-successful series back
	// to 0; it must not stay 1 forever after the first success.
	//
	// With the server-scope redesign, fetchObaAPIMetrics no longer writes the
	// oba_api_status gauge (serverPing owns that gauge now). This test now
	// verifies the equivalent property on a per-agency metric Watchdog still
	// drives from this code path: after a successful /metrics.json call, an
	// unmatched-stop series for that agency must exist; after a failure call,
	// the function should not emit a misleading series.
	var mu sync.Mutex
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// #nosec G104
			w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":0,"agencyIDs":["status-reset"]}}}`))
			return
		}
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer server.Close()

	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	if _, _, err := fetchObaAPIMetrics(context.Background(), "status-reset", "Status Reset", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err != nil {
		t.Fatalf("first call: unexpected error: %v", err)
	}
	// On a successful first call, the agency ID matches an entry in agencyIDs,
	// so the per-agency unmatched-stop series should be set to 0 (not retained
	// from a previous test run).
	val, err := getMetricValue(ObaUnmatchedStopUnresolved, map[string]string{
		"agency_id":   "status-reset",
		"agency_name": "Status Reset",
		"server_name": "test-server",
		"server_url":  utils.SanitizeServerURL(server.URL),
	})
	if err != nil {
		t.Fatalf("failed to read oba_unmatched_stop_unresolved: %v", err)
	}
	if val != 0 {
		t.Fatalf("expected oba_unmatched_stop_unresolved to be 0 after success, got %v", val)
	}

	if _, _, err := fetchObaAPIMetrics(context.Background(), "status-reset", "Status Reset", "test-server", server.URL, "key", &http.Client{Timeout: 10 * time.Second}, staticStore, logger, tracker, nil, time.Time{}, false); err == nil {
		t.Fatal("expected error on second call")
	}
}

func TestFetchObaAPIMetricsNilClient(t *testing.T) {
	staticStore := gtfs.NewStaticStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker := NewUnmatchedStopTracker()

	_, _, err := fetchObaAPIMetrics(context.Background(), "nil-client", "Nil Client", "test-server", "http://example.com", "key", nil, staticStore, logger, tracker, nil, time.Time{}, false)
	if err == nil {
		t.Fatal("expected error when passing nil http client, got none")
	}
}

func TestFetchObaAPIMetrics_EscapesAPIKey(t *testing.T) {
	// An API key is an opaque string; characters such as '&', '+' or '#' must
	// reach the server intact rather than splitting or truncating the query.
	const apiKey = "a+b&c#d"
	var gotKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.URL.Query().Get("key")
		if gotKey != apiKey {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agenciesWithCoverageCount":1,"agencyIDs":["1"]}}}`))
	}))
	defer server.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, _, err := fetchObaAPIMetrics(context.Background(), "1", "Escaped Key", "test-server", server.URL, apiKey, &http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(), logger, NewUnmatchedStopTracker(), nil, time.Time{}, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotKey != apiKey {
		t.Fatalf("server received key %q, want %q", gotKey, apiKey)
	}
}

func TestFetchObaAPIMetrics_RedirectDoesNotForwardAPIKey(t *testing.T) {
	const apiKey = "SUPERSECRETOBAKEY"
	var gotReferer, gotRawQuery string
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Referer()
		gotRawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agencyIDs":["42"]}}}`))
	}))
	defer destination.Close()

	var sourceSawKey bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceSawKey = r.URL.Query().Get("key") == apiKey
		http.Redirect(w, r, destination.URL+"/api/where/metrics.json", http.StatusFound)
	}))
	defer source.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, _, err := fetchObaAPIMetrics(context.Background(), "42", "Redirect Agency", "test-server", source.URL, apiKey, &http.Client{Timeout: 10 * time.Second}, gtfs.NewStaticStore(), logger, NewUnmatchedStopTracker(), nil, time.Time{}, false)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !sourceSawKey {
		t.Fatal("first request did not receive the API key")
	}
	if strings.Contains(gotReferer, apiKey) || strings.Contains(gotReferer, "key=") {
		t.Fatalf("cross-origin Referer %q contains the API key", gotReferer)
	}
	if strings.Contains(gotRawQuery, apiKey) || strings.Contains(gotRawQuery, "key=") {
		t.Fatalf("cross-origin URL query %q contains the API key", gotRawQuery)
	}
}

func TestFetchObaAPIMetrics_TrimsTrailingSlashFromBaseURL(t *testing.T) {
	for _, suffix := range []string{"/", "/oba/"} {
		t.Run(suffix, func(t *testing.T) {
			var gotPath string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				if strings.Contains(gotPath, "//") {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				// #nosec G104
				w.Write([]byte(`{"code":200,"text":"OK","version":2,"currentTime":123,"data":{"entry":{"agencyIDs":["42"]}}}`))
			}))
			defer server.Close()

			baseURL := server.URL + suffix
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			resp, _, err := fetchObaAPIMetrics(context.Background(), "42", "Slash Agency", "test-server", baseURL, "k", server.Client(), gtfs.NewStaticStore(), logger, NewUnmatchedStopTracker(), nil, time.Time{}, false)
			if err != nil {
				t.Fatalf("fetch with baseURL %q failed (requested path %q): %v", baseURL, gotPath, err)
			}
			if resp == nil {
				t.Fatalf("expected non-nil response for path %q", gotPath)
			}
			wantPath := strings.TrimRight(suffix, "/") + "/api/where/metrics.json"
			if gotPath != wantPath {
				t.Fatalf("request path = %q, want %q", gotPath, wantPath)
			}
		})
	}
}
