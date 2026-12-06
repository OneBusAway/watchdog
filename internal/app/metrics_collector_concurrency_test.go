package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	dto "github.com/prometheus/client_model/go"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// stubAgencyServer stands up an httptest OBA server for one agency-scoped
// entry. delay is applied to every OBA/RT response to simulate a slow
// endpoint. agencyID must match server.AgencyID so FetchObaAPIMetrics finds
// it in the metrics.json response.
func stubAgencyServer(t *testing.T, agencyID, agencyName string, delay time.Duration, rtBody []byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		switch r.URL.Path {
		case "/vehicles.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(rtBody)
		default:
			w.Header().Set("Content-Type", "application/json")
			// One body satisfies current-time.json (readableTime),
			// metrics.json (agencyIDs) and vehicles-for-agency (list).
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now","agencyIDs":["` + agencyID + `"]}}}`))
		}
	}))
}

// agencyEntry builds an agency-scoped ObaServer entry pointing at the given
// stub base URL and RT feed URL for concurrency tests.
func agencyEntry(serverName, agencyID, agencyName, baseURL, rtURL string) models.ObaServer {
	return models.ObaServer{
		ServerName:      serverName,
		AgencyID:        agencyID,
		AgencyName:      agencyName,
		ObaBaseURL:      baseURL,
		ObaApiKey:       "test-key",
		GtfsRTFeeds:     []models.GtfsRTFeed{{VehiclePositionURL: rtURL}},
		GtfsStaticFeeds: []string{},
	}
}

// TestConcurrentCollectionTimingSlowFirst is the acceptance test for the
// freshness problem: with the slow entry configured first, the healthy entry
// must be done in well under the slow delay.
func TestConcurrentCollectionTimingSlowFirst(t *testing.T) {
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")

	slowStub := stubAgencyServer(t, "slow-agency", "Slow Agency", 600*time.Millisecond, rtBody)
	t.Cleanup(slowStub.Close)
	fastStub := stubAgencyServer(t, "fast-agency", "Fast Agency", 0, rtBody)
	t.Cleanup(fastStub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 30

	slow := agencyEntry("slow-server", "slow-agency", "Slow Agency", slowStub.URL, slowStub.URL+"/vehicles.pb")
	fast := agencyEntry("fast-server", "fast-agency", "Fast Agency", fastStub.URL, fastStub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow, fast})
	for _, s := range []models.ObaServer{slow, fast} {
		app.GtfsService.RouteAgencyIndex.Replace(s.ServerKey(), nil, nil, map[string]string{s.AgencyID: s.AgencyName})
	}

	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.collectOnce(context.Background())
	}()

	for app.GtfsService.RealtimeStore.Get(fast.ServerKey()) == nil {
		if time.Since(start) > 10*time.Second {
			t.Fatal("healthy endpoint never completed collection")
		}
		time.Sleep(10 * time.Millisecond)
	}
	fastElapsed := time.Since(start)
	<-done

	if fastElapsed >= 1500*time.Millisecond {
		t.Fatalf("healthy endpoint waited for slow endpoint: fast finished after %v (slow per-request delay 600ms x4 steps)", fastElapsed)
	}
}

// TestServerScopeAgencyChecksRunConcurrently verifies the per-agency checks
// fan out (peak concurrency > 1) while server-wide work stays exactly-once.
func TestServerScopeAgencyChecksRunConcurrently(t *testing.T) {
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	var rtCalls atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vehicles.pb":
			rtCalls.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(rtBody)
			return
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"data":{"entry":{"agencyIDs":["agency-a","agency-b","agency-c"]}}}`))
			return
		default:
			cur := active.Add(1)
			for {
				m := maxActive.Load()
				if cur <= m || maxActive.CompareAndSwap(m, cur) {
					break
				}
			}
			defer active.Add(-1)
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	baseURL := ts.URL
	server := models.ObaServer{
		ServerName:  "multi",
		ObaBaseURL:  baseURL,
		ObaApiKey:   "test-key",
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: baseURL + "/vehicles.pb"}},
	}

	wholeWorld := geo.BoundingBox{MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180}
	for _, agencyID := range []string{"agency-a", "agency-b", "agency-c"} {
		key := models.ServerKey(baseURL, agencyID)
		app.GtfsService.StaticStore.Set(key, &models.StaticData{})
		app.GtfsService.BoundingBoxStore.Set(key, wholeWorld)
	}
	app.GtfsService.BoundingBoxStore.Set(server.ServerKey(), wholeWorld)
	app.GtfsService.RouteAgencyIndex.Replace(models.ServerKey(baseURL, ""), map[string]string{
		"route-a": "agency-a",
		"route-b": "agency-b",
		"route-c": "agency-c",
	}, nil, map[string]string{"agency-a": "a", "agency-b": "b", "agency-c": "c"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	serverScope, ok := scope.(config.ServerScope)
	if !ok {
		t.Fatalf("expected ServerScope, got %T", scope)
	}

	start := time.Now()
	app.collectForServerScope(context.Background(), context.Background(), server, serverScope)
	elapsed := time.Since(start)

	if got := rtCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 RT fetch, got %d", got)
	}
	if got := maxActive.Load(); got < 2 {
		t.Fatalf("expected concurrent agency checks (peak %d, want >=2)", got)
	}
	// One 300ms ping plus three sequential 300ms agency calls would take at
	// least 1200ms; concurrent agency calls take about 600ms.
	if elapsed >= 1100*time.Millisecond {
		t.Fatalf("agency checks look sequential: took %v", elapsed)
	}
	if app.GtfsService.RealtimeStore.Get(server.ServerKey()) == nil {
		t.Fatal("expected merged feed under server-scoped key")
	}
}

// TestCycleDeadlineCancelsStalledWork verifies work exceeding the fetch
// interval is canceled instead of accumulating into later cycles. The cycle
// deadline carries one interval of headroom (2x FetchInterval), so with a 1s
// interval the 12s slow chain below is cut at ~2s.
func TestCycleDeadlineCancelsStalledWork(t *testing.T) {
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	stub := stubAgencyServer(t, "slow-agency", "Slow Agency", 3*time.Second, rtBody)
	t.Cleanup(stub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // 2s cycle deadline with headroom

	slow := agencyEntry("slow-server", "slow-agency", "Slow Agency", stub.URL, stub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow})
	app.GtfsService.RouteAgencyIndex.Replace(slow.ServerKey(), nil, nil, map[string]string{slow.AgencyID: slow.AgencyName})

	start := time.Now()
	app.collectOnce(context.Background())
	elapsed := time.Since(start)

	if elapsed >= 6*time.Second {
		t.Fatalf("cycle deadline did not cancel stalled work: took %v", elapsed)
	}
}

// TestCollectionCyclesDoNotOverlap verifies a new cycle never overlaps
// unfinished work: while the lock is held, collectOnce must skip without
// issuing any upstream request. A reachable entry is configured deliberately:
// with zero servers the test would pass even if the guard were removed.
func TestCollectionCyclesDoNotOverlap(t *testing.T) {
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	var hits atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/vehicles.pb" {
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(rtBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now","agencyIDs":["fast-agency"]}}}`))
	}))
	t.Cleanup(stub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 30
	fast := agencyEntry("fast-server", "fast-agency", "Fast Agency", stub.URL, stub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{fast})
	app.GtfsService.RouteAgencyIndex.Replace(fast.ServerKey(), nil, nil, map[string]string{fast.AgencyID: fast.AgencyName})

	app.collectMu.Lock()
	defer app.collectMu.Unlock()

	start := time.Now()
	app.collectOnce(context.Background())
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("overlapping cycle was not skipped: took %v", elapsed)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("overlapping cycle issued %d upstream requests despite held lock", got)
	}
}

// TestCollectionShutdownCancelsActiveWork verifies root-context cancellation
// reaches active workers promptly and collectOnce returns without leaking
// the cycle lock.
func TestCollectionShutdownCancelsActiveWork(t *testing.T) {
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	stub := stubAgencyServer(t, "slow-agency", "Slow Agency", 3*time.Second, rtBody)
	t.Cleanup(stub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 30

	slow := agencyEntry("slow-server", "slow-agency", "Slow Agency", stub.URL, stub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow})
	app.GtfsService.RouteAgencyIndex.Replace(slow.ServerKey(), nil, nil, map[string]string{slow.AgencyID: slow.AgencyName})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	baseGoroutines := runtime.NumGoroutine()
	start := time.Now()
	go func() {
		defer close(done)
		app.collectOnce(ctx)
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not cancel active collection")
	}
	if elapsed := time.Since(start); elapsed >= 2500*time.Millisecond {
		t.Fatalf("canceled collection took too long: %v", elapsed)
	}
	// The cycle lock must be free again for the next tick.
	if !app.collectMu.TryLock() {
		t.Fatal("collection lock leaked after cancel")
	}
	app.collectMu.Unlock()

	// The collection worker must have exited: allow transient runtime and
	// test-server goroutines a moment to settle, then require a return to
	// (near) the pre-collection count.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := runtime.NumGoroutine(); got <= baseGoroutines+3 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("goroutines leaked after cancel: have %d, want <= %d", got, baseGoroutines+3)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestCollectOnceRotatesAdmissionOrder verifies a shared cycle deadline
// cannot persistently starve later targets: admission starts from a
// round-robin offset that advances every cycle, so an entry skipped when the
// deadline fires is admitted first on a later cycle.
func TestCollectOnceRotatesAdmissionOrder(t *testing.T) {
	origLimit := maxConcurrentCollections
	maxConcurrentCollections = 1
	defer func() { maxConcurrentCollections = origLimit }()

	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	slowStub := stubAgencyServer(t, "slow-agency", "Slow Agency", 3*time.Second, rtBody)
	t.Cleanup(slowStub.Close)
	fastStub := stubAgencyServer(t, "fast-agency", "Fast Agency", 0, rtBody)
	t.Cleanup(fastStub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // 1s shared deadline, 1 slot

	slow := agencyEntry("slow-server", "slow-agency", "Slow Agency", slowStub.URL, slowStub.URL+"/vehicles.pb")
	fast := agencyEntry("fast-server", "fast-agency", "Fast Agency", fastStub.URL, fastStub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow, fast})
	for _, s := range []models.ObaServer{slow, fast} {
		app.GtfsService.RouteAgencyIndex.Replace(s.ServerKey(), nil, nil, map[string]string{s.AgencyID: s.AgencyName})
	}

	// Cycle 1 admits the slow entry first; the deadline fires while it
	// occupies the only slot, so the healthy entry is never admitted.
	app.collectOnce(context.Background())
	if app.GtfsService.RealtimeStore.Get(fast.ServerKey()) != nil {
		t.Fatal("expected healthy entry to miss cycle 1 under a 1s deadline with 1 slot")
	}

	// Cycle 2 must admit the previously starved healthy entry first.
	app.collectOnce(context.Background())
	if app.GtfsService.RealtimeStore.Get(fast.ServerKey()) == nil {
		t.Fatal("rotation did not admit the starved healthy entry on cycle 2")
	}
}

// TestCanceledRTFetchIsNotAnOutage verifies a GTFS-RT fetch canceled by the
// cycle deadline is treated as incomplete collection, not a feed outage: no
// Sentry error mentioning the feed, nothing published to the realtime store
// (so the vehicle pass stays gated), and the last-successful-fetch gauge
// untouched.
func TestCanceledRTFetchIsNotAnOutage(t *testing.T) {
	rec := report.CaptureSentry(t)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vehicles.pb" {
			// Hang until the cycle deadline cancels the request.
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now","agencyIDs":["rt-cancel-agency"]}}}`))
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // 2s cycle deadline with headroom

	slow := agencyEntry("rt-cancel-server", "rt-cancel-agency", "RT Cancel Agency", ts.URL, ts.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow})
	app.GtfsService.RouteAgencyIndex.Replace(slow.ServerKey(), nil, nil, map[string]string{slow.AgencyID: slow.AgencyName})

	app.collectOnce(context.Background())

	for _, event := range rec.Events() {
		if strings.Contains(event.Message, "GTFS-RT") {
			t.Fatalf("canceled RT fetch reported to Sentry: %s", event.Message)
		}
		for _, ex := range event.Exception {
			if strings.Contains(ex.Value, "GTFS-RT") {
				t.Fatalf("canceled RT fetch reported to Sentry: %s", ex.Value)
			}
		}
	}
	if app.GtfsService.RealtimeStore.Get(slow.ServerKey()) != nil {
		t.Fatal("canceled RT fetch published a snapshot; vehicle pass must stay gated")
	}
	serverURL := utils.SanitizeServerURL(ts.URL)
	if _, found := gaugeValueFor(metrics.GtfsRtLastSuccessfulFetch, map[string]string{
		"agency_id":   slow.AgencyID,
		"agency_name": slow.AgencyName,
		"server_name": slow.ServerName,
		"server_url":  serverURL,
	}); found {
		t.Fatal("canceled RT fetch advanced last-successful-fetch gauge")
	}
}

// sentryErrorValues returns the exception values of error-level Sentry
// events captured during a test.
func sentryErrorValues(t *testing.T, rec *report.RecordingTransport) []string {
	t.Helper()
	var out []string
	for _, event := range rec.Events() {
		if event.Level != sentry.LevelError {
			continue
		}
		if len(event.Exception) == 0 {
			if event.Message != "" {
				out = append(out, event.Message)
			}
			continue
		}
		for _, ex := range event.Exception {
			out = append(out, ex.Value)
		}
	}
	return out
}

// assertOnlyBundleSentryErrors asserts the recording transport captured the
// bundle-expiration event (proving capture is live — the fixture-less bundle
// check always fails, and reports at Warning) and that every error-level event
// is a bundle error: a canceled step must stay silent.
func assertOnlyBundleSentryErrors(t *testing.T, rec *report.RecordingTransport) {
	t.Helper()
	if len(sentryEventsMatching(rec, "bundle")) == 0 {
		t.Fatal("expected the bundle-expiration event (capture looks dead)")
	}
	for _, value := range sentryErrorValues(t, rec) {
		if !strings.Contains(value, "bundle") {
			t.Fatalf("unexpected Sentry error event (canceled step reported?): %s", value)
		}
	}
}

// TestCanceledObaMetricsIsNotAnOutage verifies an OBA API metrics fetch
// canceled by the cycle deadline stays silent in Sentry at both layers.
func TestCanceledObaMetricsIsNotAnOutage(t *testing.T) {
	rec := report.CaptureSentry(t)
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "metrics.json") {
			// Hang until the cycle deadline cancels the request.
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/vehicles.pb" {
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(rtBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // 2s cycle deadline with headroom

	slow := agencyEntry("oba-metrics-cancel-server", "oba-metrics-cancel-agency", "Cancel Agency", ts.URL, ts.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow})
	app.GtfsService.RouteAgencyIndex.Replace(slow.ServerKey(), nil, nil, map[string]string{slow.AgencyID: slow.AgencyName})

	app.collectOnce(context.Background())

	assertOnlyBundleSentryErrors(t, rec)
}

// TestCanceledVehiclesForAgencyIsNotAnOutage verifies a vehicles-for-agency
// call canceled by the cycle deadline stays silent in Sentry at both layers.
func TestCanceledVehiclesForAgencyIsNotAnOutage(t *testing.T) {
	rec := report.CaptureSentry(t)
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "vehicles-for-agency"):
			// Hang until the cycle deadline cancels the request.
			<-r.Context().Done()
			return
		case r.URL.Path == "/vehicles.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(rtBody)
			return
		case strings.HasSuffix(r.URL.Path, "metrics.json"):
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["vfa-cancel-agency"]}}}`))
			return
		default:
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // 2s cycle deadline with headroom

	slow := agencyEntry("vfa-cancel-server", "vfa-cancel-agency", "Cancel Agency", ts.URL, ts.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow})
	app.GtfsService.RouteAgencyIndex.Replace(slow.ServerKey(), nil, nil, map[string]string{slow.AgencyID: slow.AgencyName})

	app.collectOnce(context.Background())

	assertOnlyBundleSentryErrors(t, rec)
}

// TestCanceledPingPreservesBackoffAndAvailability verifies a ping canceled by
// the cycle deadline is treated as incomplete collection, not a server
// outage: no backoff is grown and ObaApiStatus is left untouched.
func TestCanceledPingPreservesBackoffAndAvailability(t *testing.T) {
	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	stub := stubAgencyServer(t, "slow-agency", "Slow Agency", 3*time.Second, rtBody)
	t.Cleanup(stub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // deadline fires mid-ping

	slow := agencyEntry("cancel-ping-server", "slow-agency", "Slow Agency", stub.URL, stub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow})
	app.GtfsService.RouteAgencyIndex.Replace(slow.ServerKey(), nil, nil, map[string]string{slow.AgencyID: slow.AgencyName})

	app.collectOnce(context.Background())

	if _, exists := app.ConfigService.BackoffStore.NextRetryAt(slow.ServerKey()); exists {
		t.Fatal("canceled ping grew backoff state")
	}
	serverURL := utils.SanitizeServerURL(stub.URL)
	if _, found := gaugeValueFor(metrics.ObaApiStatus, map[string]string{
		"server_name": "cancel-ping-server",
		"server_url":  serverURL,
	}); found {
		t.Fatal("canceled ping overwrote availability gauge")
	}
}

// TestCanceledServerPingPreservesBackoff verifies the server-wide ping in
// server scope is likewise treated as incomplete (not an outage) when the
// context is canceled mid-ping.
func TestCanceledServerPingPreservesBackoff(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G104
		w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
	}))
	t.Cleanup(ts.Close)

	app := newTestApplication(t)
	server := models.ObaServer{
		ServerName:  "cancel-ping-multi",
		ObaBaseURL:  ts.URL,
		ObaApiKey:   "test-key",
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: ts.URL + "/vehicles.pb"}},
	}
	wholeWorld := geo.BoundingBox{MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180}
	agencyKey := models.ServerKey(ts.URL, "agency-a")
	app.GtfsService.StaticStore.Set(agencyKey, &models.StaticData{})
	app.GtfsService.BoundingBoxStore.Set(agencyKey, wholeWorld)
	app.GtfsService.BoundingBoxStore.Set(server.ServerKey(), wholeWorld)
	app.GtfsService.RouteAgencyIndex.Replace(models.ServerKey(ts.URL, ""), map[string]string{"route-a": "agency-a"}, nil, map[string]string{"agency-a": "a"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	serverScope, ok := scope.(config.ServerScope)
	if !ok {
		t.Fatalf("expected ServerScope, got %T", scope)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	app.collectForServerScope(ctx, ctx, server, serverScope)

	if _, exists := app.ConfigService.BackoffStore.NextRetryAt(server.ServerKey()); exists {
		t.Fatal("canceled server ping grew backoff state")
	}
	serverURL := utils.SanitizeServerURL(ts.URL)
	if _, found := gaugeValueFor(metrics.ObaApiStatus, map[string]string{
		"server_name": "cancel-ping-multi",
		"server_url":  serverURL,
	}); found {
		t.Fatal("canceled server ping overwrote availability gauge")
	}
}

// TestCollectOnceRespectsConcurrencyBound verifies the top-level fan-out
// never exceeds maxConcurrentCollections however many entries are
// configured: more entries than slots must queue, not pile on.
func TestCollectOnceRespectsConcurrencyBound(t *testing.T) {
	origLimit := maxConcurrentCollections
	maxConcurrentCollections = 2
	defer func() { maxConcurrentCollections = origLimit }()

	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	var active atomic.Int32
	var maxActive atomic.Int32
	stubFor := func(agencyID string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := active.Add(1)
			for {
				m := maxActive.Load()
				if cur <= m || maxActive.CompareAndSwap(m, cur) {
					break
				}
			}
			defer active.Add(-1)
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			if r.URL.Path == "/vehicles.pb" {
				w.Header().Set("Content-Type", "application/octet-stream")
				// #nosec G104
				w.Write(rtBody)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now","agencyIDs":["` + agencyID + `"]}}}`))
		}))
	}

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 30

	var servers []models.ObaServer
	for _, agencyID := range []string{"agency-a", "agency-b", "agency-c", "agency-d"} {
		stub := stubFor(agencyID)
		t.Cleanup(stub.Close)
		s := agencyEntry("server-"+agencyID, agencyID, agencyID, stub.URL, stub.URL+"/vehicles.pb")
		servers = append(servers, s)
		app.GtfsService.RouteAgencyIndex.Replace(s.ServerKey(), nil, nil, map[string]string{s.AgencyID: s.AgencyName})
	}
	t.Cleanup(http.DefaultClient.CloseIdleConnections)
	app.ConfigService.Config.UpdateConfig(servers)

	app.collectOnce(context.Background())

	if got := maxActive.Load(); got > 2 {
		t.Fatalf("top-level fan-out exceeded its bound: peak %d, want <=2", got)
	}
	for _, s := range servers {
		if app.GtfsService.RealtimeStore.Get(s.ServerKey()) == nil {
			t.Fatalf("entry %s never collected (bound must queue, not drop)", s.ServerName)
		}
	}
}

// TestServerScopeRespectsAgencyConcurrencyBound verifies the per-agency
// fan-out never exceeds maxConcurrentAgencyChecks while still running
// checks together and fetching the RT feed exactly once.
func TestServerScopeRespectsAgencyConcurrencyBound(t *testing.T) {
	origLimit := maxConcurrentAgencyChecks
	maxConcurrentAgencyChecks = 2
	defer func() { maxConcurrentAgencyChecks = origLimit }()

	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	var rtCalls atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vehicles.pb":
			rtCalls.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(rtBody)
			return
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"data":{"entry":{"agencyIDs":["agency-a","agency-b","agency-c","agency-d"]}}}`))
			return
		default:
			cur := active.Add(1)
			for {
				m := maxActive.Load()
				if cur <= m || maxActive.CompareAndSwap(m, cur) {
					break
				}
			}
			defer active.Add(-1)
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	baseURL := ts.URL
	server := models.ObaServer{
		ServerName:  "multi",
		ObaBaseURL:  baseURL,
		ObaApiKey:   "test-key",
		GtfsRTFeeds: []models.GtfsRTFeed{{VehiclePositionURL: baseURL + "/vehicles.pb"}},
	}

	wholeWorld := geo.BoundingBox{MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180}
	for _, agencyID := range []string{"agency-a", "agency-b", "agency-c", "agency-d"} {
		key := models.ServerKey(baseURL, agencyID)
		app.GtfsService.StaticStore.Set(key, &models.StaticData{})
		app.GtfsService.BoundingBoxStore.Set(key, wholeWorld)
	}
	app.GtfsService.BoundingBoxStore.Set(server.ServerKey(), wholeWorld)
	app.GtfsService.RouteAgencyIndex.Replace(models.ServerKey(baseURL, ""), map[string]string{
		"route-a": "agency-a",
		"route-b": "agency-b",
		"route-c": "agency-c",
		"route-d": "agency-d",
	}, nil, map[string]string{"agency-a": "a", "agency-b": "b", "agency-c": "c", "agency-d": "d"})

	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	serverScope, ok := scope.(config.ServerScope)
	if !ok {
		t.Fatalf("expected ServerScope, got %T", scope)
	}

	app.collectForServerScope(context.Background(), context.Background(), server, serverScope)

	if got := rtCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 RT fetch, got %d", got)
	}
	if got := maxActive.Load(); got > 2 {
		t.Fatalf("per-agency fan-out exceeded its bound: peak %d, want <=2", got)
	}
	if got := maxActive.Load(); got < 2 {
		t.Fatalf("expected concurrent agency checks (peak %d, want >=2)", got)
	}
}

// TestCanceledCycleLeavesCompletionGaugeUnchanged verifies the freshness
// rule: a cycle cut short by its deadline must not advance
// WatchdogCollectionLastCompleted, while a successful cycle does.
func TestCanceledCycleLeavesCompletionGaugeUnchanged(t *testing.T) {
	const seed = 12345.0
	metrics.WatchdogCollectionLastCompleted.Set(seed)

	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	slowStub := stubAgencyServer(t, "slow-agency", "Slow Agency", 3*time.Second, rtBody)
	t.Cleanup(slowStub.Close)
	fastStub := stubAgencyServer(t, "fast-agency", "Fast Agency", 0, rtBody)
	t.Cleanup(fastStub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // deadline fires mid-cycle

	slow := agencyEntry("slow-server", "slow-agency", "Slow Agency", slowStub.URL, slowStub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slow})
	app.GtfsService.RouteAgencyIndex.Replace(slow.ServerKey(), nil, nil, map[string]string{slow.AgencyID: slow.AgencyName})

	app.collectOnce(context.Background())
	if got := completionGaugeValue(t); got != seed {
		t.Fatalf("canceled cycle moved completion gauge: got %v, want %v", got, seed)
	}

	// A healthy cycle must still advance the gauge past the seed.
	app.ConfigService.Config.FetchInterval = 30
	fast := agencyEntry("fast-server", "fast-agency", "Fast Agency", fastStub.URL, fastStub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{fast})
	app.GtfsService.RouteAgencyIndex.Replace(fast.ServerKey(), nil, nil, map[string]string{fast.AgencyID: fast.AgencyName})

	app.collectOnce(context.Background())
	if got := completionGaugeValue(t); got <= seed {
		t.Fatalf("successful cycle did not advance completion gauge: got %v, want > %v", got, seed)
	}
}

// completionGaugeValue reads WatchdogCollectionLastCompleted for freshness
// assertions.
func completionGaugeValue(t *testing.T) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := metrics.WatchdogCollectionLastCompleted.Write(m); err != nil {
		t.Fatalf("failed to read completion gauge: %v", err)
	}
	return m.GetGauge().GetValue()
}

// TestDegradedEntryWithinHeadroomAdvancesGauge verifies the headroom rule: a
// degraded but bounded entry (~1.2s serial chain against a 2s deadline) still
// completes, so its cycle advances the freshness gauge instead of tripping
// WatchdogCollectionStalled while Watchdog itself is healthy.
func TestDegradedEntryWithinHeadroomAdvancesGauge(t *testing.T) {
	const seed = 12345.0
	metrics.WatchdogCollectionLastCompleted.Set(seed)

	rtBody := buildVehicleFeedProtobuf(t, "shared-vehicle")
	stub := stubAgencyServer(t, "slowish-agency", "Slowish Agency", 300*time.Millisecond, rtBody)
	t.Cleanup(stub.Close)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 1 // 2s cycle deadline with headroom

	slowish := agencyEntry("slowish-server", "slowish-agency", "Slowish Agency", stub.URL, stub.URL+"/vehicles.pb")
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{slowish})
	app.GtfsService.RouteAgencyIndex.Replace(slowish.ServerKey(), nil, nil, map[string]string{slowish.AgencyID: slowish.AgencyName})

	app.collectOnce(context.Background())

	if app.GtfsService.RealtimeStore.Get(slowish.ServerKey()) == nil {
		t.Fatal("degraded entry within headroom never completed collection")
	}
	if got := completionGaugeValue(t); got <= seed {
		t.Fatalf("degraded entry within headroom did not advance completion gauge: got %v, want > %v", got, seed)
	}
}

// TestAgencyOffsetsRotatePerServer verifies each server rotates its own
// agency admission order independently: one server's cadence never shifts
// another's, and a server restarts from zero once its state is pruned.
func TestAgencyOffsetsRotatePerServer(t *testing.T) {
	app := newTestApplication(t)
	a := models.ObaServer{ServerName: "a", ObaBaseURL: "http://a.example.com", ObaApiKey: "k"}
	b := models.ObaServer{ServerName: "b", ObaBaseURL: "http://b.example.com", ObaApiKey: "k"}

	for _, want := range []int{0, 1, 2, 0} {
		if got := app.agencyOffsetFor(a, 3); got != want {
			t.Fatalf("server a offset = %d, want %d", got, want)
		}
	}
	// Server b is unaffected by a's calls.
	if got := app.agencyOffsetFor(b, 3); got != 0 {
		t.Fatalf("server b offset = %d, want 0 (independent rotation)", got)
	}
	if got := app.agencyOffsetFor(a, 3); got != 1 {
		t.Fatalf("server a offset = %d, want 1 (unshifted by b)", got)
	}
	if got := app.agencyOffsetFor(a, 0); got != 0 {
		t.Fatalf("non-positive agency count offset = %d, want 0", got)
	}

	// Pruning a departed server drops its counter; re-adding restarts it.
	app.pruneAgencyOffsets(func(serverKey string) bool {
		return serverKey != a.ServerKey()
	})
	if got := app.agencyOffsetFor(a, 3); got != 0 {
		t.Fatalf("re-added server a offset = %d, want 0", got)
	}
}

// TestCollectOncePreservesSharedBaseURLServerAndAgencyEntries verifies that
// server-scoped and agency-scoped entries sharing one oba_base_url run their
// per-deployment metadata check once per tick and never overwrite or retire
// each other's discovered agencies or tracked vehicles.
func TestCollectOncePreservesSharedBaseURLServerAndAgencyEntries(t *testing.T) {
	mergedRT := buildRoutedVehicleFeedProtobuf(t, []routedVehicle{
		{vehicleID: "va", routeID: "route-a"},
		{vehicleID: "vb", routeID: "route-b"},
		// Same vehicle ID observed in soloRT: RemoveVehicleFromOtherAgencies
		// in server mode must not evict solo's separately tracked vehicle.
		{vehicleID: "v-solo", routeID: "route-a"},
	})
	soloRT := buildRoutedVehicleFeedProtobuf(t, []routedVehicle{
		{vehicleID: "v-solo", routeID: "route-solo"},
	})

	var metadataRequests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/metadata.json":
			metadataRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"staticGtfsHash":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`))
		case "/vehicles-merged.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(mergedRT)
		case "/vehicles-solo.pb":
			w.Header().Set("Content-Type", "application/octet-stream")
			// #nosec G104
			w.Write(soloRT)
		case "/api/where/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a","agency-b"]}}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			// #nosec G104
			w.Write([]byte(`{"code":200,"version":2,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(http.DefaultClient.CloseIdleConnections)

	app := newTestApplication(t)
	app.ConfigService.Config.FetchInterval = 30
	baseURL := ts.URL

	serverScoped := models.ObaServer{
		ServerName:      "shared-server",
		ObaBaseURL:      baseURL,
		ObaApiKey:       "server-key",
		GtfsStaticFeeds: []string{"https://feeds.example/merged.zip"},
		GtfsRTFeeds:     []models.GtfsRTFeed{{VehiclePositionURL: baseURL + "/vehicles-merged.pb"}},
	}
	agencyScoped := models.ObaServer{
		ServerName:      "shared-solo",
		AgencyID:        "solo",
		AgencyName:      "Solo Agency",
		ObaBaseURL:      baseURL,
		ObaApiKey:       "solo-key",
		GtfsStaticFeeds: []string{"https://feeds.example/merged.zip"},
		GtfsRTFeeds:     []models.GtfsRTFeed{{VehiclePositionURL: baseURL + "/vehicles-solo.pb"}},
	}

	entries := []models.ObaServer{serverScoped, agencyScoped}
	app.ConfigService.Config.UpdateConfig(entries)
	app.GtfsService.StaticStore.SetConfiguredServers(entries)

	wholeWorld := geo.BoundingBox{MinLat: -90, MaxLat: 90, MinLon: -180, MaxLon: 180}
	for _, agencyID := range []string{"agency-a", "agency-b", "solo"} {
		key := models.ServerKey(baseURL, agencyID)
		app.GtfsService.StaticStore.Set(key, &models.StaticData{})
		app.GtfsService.BoundingBoxStore.Set(key, wholeWorld)
	}
	app.GtfsService.BoundingBoxStore.Set(serverScoped.ServerKey(), wholeWorld)
	app.GtfsService.RouteAgencyIndex.Replace(serverScoped.ServerKey(), map[string]string{
		"route-a": "agency-a",
		"route-b": "agency-b",
	}, nil, map[string]string{"agency-a": "Agency A", "agency-b": "Agency B"})
	app.GtfsService.RouteAgencyIndex.Replace(agencyScoped.ServerKey(), map[string]string{
		"route-solo": "solo",
	}, nil, map[string]string{"solo": "Solo Agency"})

	for cycle := int32(1); cycle <= 2; cycle++ {
		app.collectOnce(context.Background())

		if got := metadataRequests.Load(); got != cycle {
			t.Fatalf("after cycle %d: metadata requests = %d, want %d (once per shared deployment per tick)", cycle, got, cycle)
		}
		if got := app.MetricsService.VehicleLastSeen.Count(models.ServerKey(baseURL, "agency-a")); got != 2 {
			t.Fatalf("after cycle %d: agency-a vehicle count = %d, want 2", cycle, got)
		}
		if got := app.MetricsService.VehicleLastSeen.Count(models.ServerKey(baseURL, "agency-b")); got != 1 {
			t.Fatalf("after cycle %d: agency-b vehicle count = %d, want 1", cycle, got)
		}
		if got := app.MetricsService.VehicleLastSeen.Count(agencyScoped.ServerKey()); got != 1 {
			t.Fatalf("after cycle %d: solo vehicle count = %d, want 1", cycle, got)
		}
		if _, found := gaugeValueFor(metrics.GtfsStaticAgencyReportedByOBA, map[string]string{
			"server_url": utils.SanitizeServerURL(baseURL),
			"agency_id":  "solo",
		}); found {
			t.Fatalf("after cycle %d: server-scoped entry emitted reported-by-OBA gauge for configured agency entry", cycle)
		}
		if got, found := gaugeValueFor(metrics.RealtimeVehiclePositions, map[string]string{
			"server_url": utils.SanitizeServerURL(baseURL),
			"agency_id":  "solo",
		}); !found || got != 1 {
			t.Fatalf("after cycle %d: solo realtime vehicle positions = (%v, %v), want (1, true)", cycle, got, found)
		}
	}
}
