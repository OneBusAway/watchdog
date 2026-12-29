package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"watchdog.onebusaway.org/internal/config"
	"watchdog.onebusaway.org/internal/db/dbtest"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/history"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
)

// fakeOBAMetricsRecorder stands in for HistoryService and records each call.
type fakeOBAMetricsRecorder struct {
	mu    sync.Mutex
	calls []recordedOBAMetrics
}

type recordedOBAMetrics struct {
	server     models.ObaServer
	agencyIDs  []string
	response   *metrics.OBAMetrics
	observedAt time.Time
}

func (f *fakeOBAMetricsRecorder) RecordOBAMetrics(_ context.Context, server models.ObaServer, agencies []models.ObaServer, response *metrics.OBAMetrics, observedAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, len(agencies))
	for i, agency := range agencies {
		ids[i] = agency.AgencyID
	}
	sort.Strings(ids)
	f.calls = append(f.calls, recordedOBAMetrics{server: server, agencyIDs: ids, response: response, observedAt: observedAt})
}

func (f *fakeOBAMetricsRecorder) recorded() []recordedOBAMetrics {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedOBAMetrics(nil), f.calls...)
}

// agencyModeOBA serves current-time and a metrics.json with the given status
// and body.
func agencyModeOBA(t *testing.T, status int, metricsBody string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "current-time"):
			_, _ = w.Write([]byte(`{"code":200,"currentTime":1234567890000,"text":"OK","version":2,"data":{"entry":{"readableTime":"Test Time"}}}`))
		case r.URL.Path == "/api/where/metrics.json":
			w.WriteHeader(status)
			_, _ = w.Write([]byte(metricsBody))
		default:
			_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestCollector_NotCalledOnFailure(t *testing.T) {
	ts := agencyModeOBA(t, http.StatusInternalServerError, `{}`)
	app := newTestApplication(t)
	recorder := &fakeOBAMetricsRecorder{}
	app.obaMetricsHistory = recorder

	server := models.ObaServer{
		ServerName: "failing",
		AgencyID:   "agency-x",
		AgencyName: "Agency X",
		ObaBaseURL: ts.URL,
		ObaApiKey:  "test-key",
	}
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{server})
	app.CollectMetricsForServer(context.Background(), server)

	if calls := recorder.recorded(); len(calls) != 0 {
		t.Fatalf("a failed fetch recorded history %d times, want 0", len(calls))
	}
}

func TestRecordOBAMetricsHistoryRequiresConfiguredServer(t *testing.T) {
	app := newTestApplication(t)
	recorder := &fakeOBAMetricsRecorder{}
	app.obaMetricsHistory = recorder

	configured := models.ObaServer{ServerName: "configured", ObaBaseURL: "https://configured.example.org", AgencyID: "a"}
	unconfigured := models.ObaServer{ServerName: "unconfigured", ObaBaseURL: "https://unconfigured.example.org", AgencyID: "b"}
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{configured})
	response := &metrics.OBAMetrics{CurrentTime: time.Now().UnixMilli(), Version: 2}
	ctx := context.Background()

	app.recordOBAMetricsHistory(ctx, unconfigured, []models.ObaServer{unconfigured}, response, time.Now())
	if calls := recorder.recorded(); len(calls) != 0 {
		t.Fatalf("unconfigured server recorded history %d times, want 0", len(calls))
	}

	app.recordOBAMetricsHistory(ctx, configured, []models.ObaServer{configured}, response, time.Now())
	if calls := recorder.recorded(); len(calls) != 1 {
		t.Fatalf("configured server recorded history %d times, want 1", len(calls))
	}
}

func TestCollector_AgencyModeRecordsResponse(t *testing.T) {
	ts := agencyModeOBA(t, http.StatusOK, `{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-x"],"stopIDsUnmatched":{"agency-x":["s1"]}}}}`)
	app := newTestApplication(t)
	recorder := &fakeOBAMetricsRecorder{}
	app.obaMetricsHistory = recorder
	server := models.ObaServer{
		ServerName: "agency-mode",
		AgencyID:   "agency-x",
		AgencyName: "Agency X",
		ObaBaseURL: ts.URL,
		ObaApiKey:  "test-key",
	}
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{server})

	before := time.Now().UTC()
	app.CollectMetricsForServer(context.Background(), server)

	calls := recorder.recorded()
	if len(calls) != 1 {
		t.Fatalf("recorded history %d times, want 1", len(calls))
	}
	call := calls[0]
	if len(call.agencyIDs) != 1 || call.agencyIDs[0] != "agency-x" {
		t.Errorf("agencies = %v, want [agency-x]", call.agencyIDs)
	}
	if call.response == nil || len(call.response.Data.Entry.StopIDsUnmatched["agency-x"]) != 1 {
		t.Errorf("recorded response does not carry the fetched stop IDs: %+v", call.response)
	}
	if call.observedAt.Before(before) {
		t.Errorf("observedAt = %v, want the receive time (after %v)", call.observedAt, before)
	}
}

func TestCollector_ServerModeRecordsOncePerTick(t *testing.T) {
	var metricsCalls int
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/where/metrics.json" {
			mu.Lock()
			metricsCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":200,"version":2,"data":{"entry":{"agencyIDs":["agency-a","agency-b"]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"data":{"list":[],"entry":{"readableTime":"now"}}}`))
	}))
	t.Cleanup(ts.Close)

	app := newTestApplication(t)
	recorder := &fakeOBAMetricsRecorder{}
	app.obaMetricsHistory = recorder
	server := models.ObaServer{ServerName: "multi", ObaBaseURL: ts.URL, ObaApiKey: "test-key"}
	app.ConfigService.Config.UpdateConfig([]models.ObaServer{server})
	for _, agencyID := range []string{"agency-a", "agency-b"} {
		app.GtfsService.StaticStore.Set(models.ServerKey(ts.URL, agencyID), &models.StaticData{})
	}
	scope := config.ResolveScope(server, app.GtfsService.StaticStore, app.GtfsService.RouteAgencyIndex)
	if _, ok := scope.(config.ServerScope); !ok {
		t.Fatalf("expected a ServerScope, got %T", scope)
	}

	app.collectForScope(context.Background(), context.Background(), server, scope)

	calls := recorder.recorded()
	if len(calls) != 1 {
		t.Fatalf("recorded history %d times, want once per server per tick", len(calls))
	}
	if got := calls[0].agencyIDs; len(got) != 2 || got[0] != "agency-a" || got[1] != "agency-b" {
		t.Errorf("agencies = %v, want [agency-a agency-b]", got)
	}
	if calls[0].server.ServerName != "multi" || calls[0].observedAt.IsZero() {
		t.Errorf("call = %+v, want the server entry and the probe's receive time", calls[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if metricsCalls != 1 {
		t.Errorf("metrics.json fetched %d times, want 1", metricsCalls)
	}
}

func TestFlushHistory_NoStorageReturnsImmediately(t *testing.T) {
	app := newTestApplication(t)
	app.HistoryService = history.NewHistoryService(nil, app.Logger, "test", nil)
	app.InvestigationDB = nil

	// An in-flight collection cycle holds collectMu.
	app.collectMu.Lock()
	defer app.collectMu.Unlock()

	done := make(chan struct{})
	go func() {
		app.FlushHistory()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("FlushHistory waited on collectMu with storage disabled")
	}
}

type pausedOBAMetricsRecorder struct {
	*history.HistoryService
	agencyID string
	entered  chan time.Time
	resume   chan struct{}
}

func (r *pausedOBAMetricsRecorder) RecordOBAMetrics(ctx context.Context, server models.ObaServer, agencies []models.ObaServer, response *metrics.OBAMetrics, observedAt time.Time) {
	if server.AgencyID == r.agencyID {
		r.entered <- observedAt
		<-r.resume
	}
	r.HistoryService.RecordOBAMetrics(ctx, server, agencies, response, observedAt)
}

func TestConfigRefreshFlushWaitsForHistoryRecording(t *testing.T) {
	for _, removeServer := range []bool{false, true} {
		name := "agency"
		if removeServer {
			name = "server"
		}
		t.Run(name, func(t *testing.T) {
			pool := dbtest.NewMigratedPool(t)
			sentry := report.CaptureSentry(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ts := agencyModeOBA(t, http.StatusOK, `{"code":200,"version":2,"data":{"entry":{"agencyIDs":["removed","kept"],"stopIDsUnmatched":{"removed":["s1"]}}}}`)
			removed := models.ObaServer{ObaBaseURL: ts.URL, ServerName: "Removed", ObaApiKey: "test-key", AgencyID: "removed", AgencyName: "Removed"}
			kept := models.ObaServer{ObaBaseURL: ts.URL, ServerName: "Kept", ObaApiKey: "test-key", AgencyID: "kept", AgencyName: "Kept"}
			if removeServer {
				kept.ObaBaseURL = agencyModeOBA(t, http.StatusOK, `{"code":200,"version":2,"data":{"entry":{"agencyIDs":["kept"]}}}`).URL
			}
			cfg := config.NewConfig(4000, "testing", []models.ObaServer{removed, kept})
			app := New(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), ts.Client(), "test", nil, pool, nil, nil)
			initial := &metrics.OBAMetrics{}
			initial.Data.Entry.AgencyIDs = []string{"removed"}
			initial.Data.Entry.StopIDsUnmatched = map[string][]string{"removed": {"s1"}}
			app.HistoryService.RecordOBAMetrics(ctx, removed, []models.ObaServer{removed}, initial, time.Now().Add(-time.Second).UTC())

			recorder := &pausedOBAMetricsRecorder{
				HistoryService: app.HistoryService,
				agencyID:       removed.AgencyID,
				entered:        make(chan time.Time, 1),
				resume:         make(chan struct{}),
			}
			app.obaMetricsHistory = recorder
			release := sync.OnceFunc(func() { close(recorder.resume) })
			defer release()
			tickDone := make(chan struct{})
			go func() {
				defer close(tickDone)
				app.collectOnce(ctx)
			}()
			var observedAt time.Time
			select {
			case observedAt = <-recorder.entered:
			case <-ctx.Done():
				t.Fatal("old tick did not reach RecordOBAMetrics")
			}

			updated := []models.ObaServer{kept}
			cfg.UpdateConfig(updated)
			refreshStarted, refreshDone := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(refreshDone)
				close(refreshStarted)
				app.OnConfigUpdated(ctx, updated)
			}()
			<-refreshStarted
			select {
			case <-refreshDone:
				t.Error("refresh finished while the old tick was paused in RecordOBAMetrics")
			case <-time.After(100 * time.Millisecond):
			}
			release()
			select {
			case <-refreshDone:
			case <-ctx.Done():
				t.Fatal("refresh did not finish after the tick was released")
			}
			select {
			case <-tickDone:
			case <-ctx.Done():
				t.Fatal("collection tick did not finish")
			}

			rows, err := pool.Query(ctx, `SELECT close_reason, last_reported_at FROM unmatched_stop_episode`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var reason *string
			var lastReported time.Time
			if !rows.Next() {
				t.Fatalf("expected one episode, query error = %v", rows.Err())
			}
			if err := rows.Scan(&reason, &lastReported); err != nil {
				t.Fatal(err)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("expected exactly one episode, query error = %v", rows.Err())
			}
			if want := observedAt.Truncate(time.Microsecond); !lastReported.Equal(want) {
				t.Errorf("last_reported_at = %v, want final observation %v", lastReported, want)
			}
			if removeServer {
				for _, url := range app.HistoryService.TrackedServerURLs() {
					if url == removed.ObaBaseURL {
						t.Error("old tick recreated the removed server's history entry")
					}
				}
			}
			// A removed server closes its episodes like a removed agency,
			// so the investigation API does not report them open (#475).
			if reason == nil || *reason != "agency_removed" {
				t.Errorf("removed %s's close_reason = %v, want agency_removed", name, reason)
			}
			for _, event := range sentry.Events() {
				for _, exception := range event.Exception {
					if strings.Contains(exception.Value, "write investigation history") {
						t.Errorf("unexpected Sentry history failure: %s", exception.Value)
					}
				}
			}
		})
	}
}

func TestReconcileHistoryAtStartup_MixedAndAgencyOnlyBaseURLs(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	mixed := models.ObaServer{ObaBaseURL: "https://mixed.example.org", ServerName: "Mixed"}
	mixedB := models.ObaServer{ObaBaseURL: "https://mixed.example.org", ServerName: "Mixed", AgencyID: "b", AgencyName: "Agency b"}
	only := models.ObaServer{ObaBaseURL: "https://only.example.org", ServerName: "Only", AgencyID: "c", AgencyName: "Agency c"}
	removed := models.ObaServer{ObaBaseURL: "https://only.example.org", ServerName: "Only", AgencyID: "d", AgencyName: "Agency d"}
	departed := models.ObaServer{ObaBaseURL: "https://departed.example.org", ServerName: "Departed", AgencyID: "e", AgencyName: "Agency e"}

	response := func(agencyIDs []string, unmatched map[string][]string) *metrics.OBAMetrics {
		r := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
		r.Data.Entry.AgencyIDs = agencyIDs
		r.Data.Entry.StopIDsUnmatched = unmatched
		return r
	}

	// Open episodes before the "restart": "a" recorded by the server-scoped
	// entry and "b" by the agency-mode entry on the mixed base URL, "c" and
	// "d" on the agency-only base URL, whose configuration then drops "d".
	hs := history.NewHistoryService(pool, logger, "test", nil)
	hs.RecordOBAMetrics(ctx, mixed, []models.ObaServer{{AgencyID: "a", AgencyName: "Agency a"}}, response([]string{"a"}, map[string][]string{"a": {"1"}}), t0)
	hs.RecordOBAMetrics(ctx, mixedB, []models.ObaServer{mixedB}, response([]string{"b"}, map[string][]string{"b": {"2"}}), t0)
	hs.RecordOBAMetrics(ctx, only, []models.ObaServer{only}, response([]string{"c"}, map[string][]string{"c": {"3"}}), t0)
	hs.RecordOBAMetrics(ctx, removed, []models.ObaServer{removed}, response([]string{"d"}, map[string][]string{"d": {"4"}}), t0)
	hs.RecordOBAMetrics(ctx, departed, []models.ObaServer{departed}, response([]string{"e"}, map[string][]string{"e": {"5"}}), t0)

	// A fresh service over the same database reconciles the startup
	// configuration: the mixed base URL keeps a server-scoped entry plus
	// agency-mode "b", so none of its agencies may close; the agency-only
	// base URL keeps "c", so "d" closes as removed (#438).
	app := newTestApplication(t)
	app.HistoryService = history.NewHistoryService(pool, logger, "test", nil)
	app.InvestigationDB = pool
	app.ReconcileHistoryAtStartup(ctx, []models.ObaServer{mixed, mixedB, only})

	rows, err := pool.Query(ctx, `
		SELECT s.oba_stop_id, e.close_reason
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	reasonByStop := make(map[string]*string)
	for rows.Next() {
		var stopID string
		var reason *string
		if err := rows.Scan(&stopID, &reason); err != nil {
			t.Fatal(err)
		}
		reasonByStop[stopID] = reason
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(reasonByStop) != 5 {
		t.Fatalf("got %d episodes, want 5", len(reasonByStop))
	}
	for _, stopID := range []string{"1", "2", "3"} {
		if reason := reasonByStop[stopID]; reason != nil {
			t.Errorf("stop %s close_reason = %q, want still open", stopID, *reason)
		}
	}
	for _, stopID := range []string{"4", "5"} {
		if reason := reasonByStop[stopID]; reason == nil || *reason != "agency_removed" {
			t.Errorf("stop %s close_reason = %v, want agency_removed", stopID, reason)
		}
	}
}

func TestReconcileHistoryAtStartup_WaitsForValidConfig(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	removed := models.ObaServer{ObaBaseURL: "https://removed.example.org", ServerName: "Removed", AgencyID: "removed", AgencyName: "Removed"}
	kept := models.ObaServer{ObaBaseURL: "https://kept.example.org", ServerName: "Kept"}
	response := &metrics.OBAMetrics{}
	response.Data.Entry.AgencyIDs = []string{removed.AgencyID}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{removed.AgencyID: {"s1"}}
	history.NewHistoryService(pool, logger, "test", nil).RecordOBAMetrics(ctx, removed, []models.ObaServer{removed}, response, time.Now().UTC())

	cfg := config.NewConfig(4000, "testing", nil)
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)
	app.ReconcileHistoryAtStartup(ctx, nil)
	app.OnConfigUpdated(ctx, nil)
	const openEpisodes = `SELECT count(*) FROM unmatched_stop_episode WHERE closing_response_agency_id IS NULL`
	if got := dbtest.ID(t, pool, openEpisodes); got != 1 {
		t.Fatalf("open episodes after empty config = %d, want 1", got)
	}

	updated := []models.ObaServer{kept}
	cfg.UpdateConfig(updated)
	app.OnConfigUpdated(ctx, updated)
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE close_reason = 'agency_removed'`); got != 1 {
		t.Errorf("episodes closed after first valid refresh = %d, want 1", got)
	}
}

func TestReconcileHistoryAtStartup_RetriesAfterDatabaseFailure(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	departed := models.ObaServer{ObaBaseURL: "https://departed.example.org", ServerName: "Departed", AgencyID: "d", AgencyName: "Departed"}
	kept := models.ObaServer{ObaBaseURL: "https://kept.example.org", ServerName: "Kept"}
	response := &metrics.OBAMetrics{}
	response.Data.Entry.AgencyIDs = []string{departed.AgencyID}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{departed.AgencyID: {"s1"}}
	history.NewHistoryService(pool, logger, "test", nil).RecordOBAMetrics(ctx, departed, []models.ObaServer{departed}, response, time.Now().UTC())

	servers := []models.ObaServer{kept}
	cfg := config.NewConfig(4000, "testing", servers)
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)

	// The startup pass fails on the database, so the departed server's
	// episode is still open and the pass stays pending (#475).
	failed, cancel := context.WithCancel(ctx)
	cancel()
	app.ReconcileHistoryAtStartup(failed, servers)
	const openEpisodes = `SELECT count(*) FROM unmatched_stop_episode WHERE closing_response_agency_id IS NULL`
	if got := dbtest.ID(t, pool, openEpisodes); got != 1 {
		t.Fatalf("open episodes after the failed startup pass = %d, want 1", got)
	}

	app.OnConfigUpdated(ctx, servers)
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE close_reason = 'agency_removed'`); got != 1 {
		t.Errorf("episodes closed after the next refresh = %d, want 1", got)
	}
}

func TestConfigRefresh_ClosesUnpolledRemovedServer(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	scoped := models.ObaServer{ObaBaseURL: "https://scoped.example.org", ServerName: "Scoped"}
	kept := models.ObaServer{ObaBaseURL: "https://kept.example.org", ServerName: "Kept"}
	response := &metrics.OBAMetrics{}
	response.Data.Entry.AgencyIDs = []string{"a"}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"s1"}}
	history.NewHistoryService(pool, logger, "test", nil).RecordOBAMetrics(ctx, scoped, []models.ObaServer{{AgencyID: "a", AgencyName: "Agency a"}}, response, time.Now().UTC())

	// After the restart the server-scoped server is configured but nothing
	// has recorded it, so history holds no entry for it.
	initial := []models.ObaServer{scoped, kept}
	cfg := config.NewConfig(4000, "testing", initial)
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)
	app.ReconcileHistoryAtStartup(ctx, initial)
	if urls := app.HistoryService.TrackedServerURLs(); len(urls) != 0 {
		t.Fatalf("tracked servers before any poll = %v, want none", urls)
	}

	updated := []models.ObaServer{kept}
	cfg.UpdateConfig(updated)
	app.OnConfigUpdated(ctx, updated)
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE close_reason = 'agency_removed'`); got != 1 {
		t.Errorf("episodes closed after removing the unpolled server = %d, want 1", got)
	}
	if urls := app.HistoryService.TrackedServerURLs(); len(urls) != 0 {
		t.Errorf("tracked servers after the close = %v, want none", urls)
	}
}

// fakeVehicleRecorder stands in for HistoryService and records each snapshot.
type fakeVehicleRecorder struct {
	mu        sync.Mutex
	snapshots []*models.RealtimeData
	servers   []models.ObaServer
}

func (f *fakeVehicleRecorder) RecordVehiclePositions(_ context.Context, server models.ObaServer, snapshot *models.RealtimeData, _ metrics.VehicleAttributor, _ *geo.BoundingBoxStore, _ *metrics.VehicleLastSeen) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.servers = append(f.servers, server)
	f.snapshots = append(f.snapshots, snapshot)
}

func TestCollectVehicleMetrics_RecordsTheSnapshotOnce(t *testing.T) {
	app := newTestApplication(t)
	recorder := &fakeVehicleRecorder{}
	app.vehicleHistory = recorder
	server := app.ConfigService.Config.Servers[0]
	snapshot := &models.RealtimeData{ObservationAt: time.Now().UTC()}
	app.MetricsService.RealtimeStore.Set(server.ServerKey(), snapshot)

	app.collectVehicleMetrics(context.Background(), server, nil, app.MetricsService.RouteAgencyIndex)

	if len(recorder.snapshots) != 1 || recorder.snapshots[0] != snapshot || recorder.servers[0].ServerKey() != server.ServerKey() {
		t.Fatalf("recorded %d snapshots, want the stored snapshot once", len(recorder.snapshots))
	}
}

func TestCollectVehicleMetrics_NoSnapshotNoRecording(t *testing.T) {
	app := newTestApplication(t)
	recorder := &fakeVehicleRecorder{}
	app.vehicleHistory = recorder

	unfetched := models.ObaServer{ServerName: "unfetched", ObaBaseURL: "https://unfetched.example", AgencyID: "x"}
	app.collectVehicleMetrics(context.Background(), unfetched, nil, app.MetricsService.RouteAgencyIndex)

	if len(recorder.snapshots) != 0 {
		t.Fatalf("recorded %d snapshots without realtime data", len(recorder.snapshots))
	}
}

type beginDeadlines struct {
	mu        sync.Mutex
	deadlines []time.Time
}

func (d *beginDeadlines) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(data.SQL, "begin") {
		deadline, _ := ctx.Deadline()
		d.mu.Lock()
		d.deadlines = append(d.deadlines, deadline)
		d.mu.Unlock()
	}
	return ctx
}

func (d *beginDeadlines) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (d *beginDeadlines) list() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.deadlines...)
}

func (d *beginDeadlines) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadlines = nil
}

func TestFlushRemovedServerHistory_BacklogAcrossMultipleBatches(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	removed := models.ObaServer{
		ObaBaseURL: "https://removed-backlog.example.org",
		ServerName: "RemovedBacklog",
		AgencyID:   "agency-a",
		AgencyName: "Agency A",
	}
	kept := models.ObaServer{
		ObaBaseURL: "https://kept.example.org",
		ServerName: "Kept",
		AgencyID:   "agency-b",
		AgencyName: "Agency B",
	}

	// Create 52 stops (exceeding unmatchedCloseBatchSize = 50 so it spans multiple batches).
	const totalStops = 52
	stopIDs := make([]string, totalStops)
	for i := 0; i < totalStops; i++ {
		stopIDs[i] = fmt.Sprintf("stop-%03d", i)
	}

	response := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
	response.Data.Entry.AgencyIDs = []string{"agency-a"}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"agency-a": stopIDs}

	tracer := &beginDeadlines{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	hs := history.NewHistoryService(tracedPool, logger, "test", nil)
	hs.RecordOBAMetrics(context.Background(), removed, []models.ObaServer{removed}, response, t0)

	const openEpisodesQuery = `SELECT count(*) FROM unmatched_stop_episode WHERE closing_response_agency_id IS NULL`
	if got := dbtest.ID(t, tracedPool, openEpisodesQuery); got != totalStops {
		t.Fatalf("opened episodes = %d, want %d", got, totalStops)
	}

	tracer.reset()

	appCfg := config.NewConfig(4000, "testing", []models.ObaServer{removed, kept})
	app := New(context.Background(), appCfg, logger, &http.Client{}, "test", nil, tracedPool, nil, nil)
	app.HistoryService = hs

	// Update configuration keeping only "kept", removing "removed".
	updated := []models.ObaServer{kept}
	appCfg.UpdateConfig(updated)
	app.OnConfigUpdated(context.Background(), updated)

	deadlines := tracer.list()
	if len(deadlines) != 2 {
		t.Fatalf("recorded %d transaction deadlines, want 2", len(deadlines))
	}
	if !deadlines[1].After(deadlines[0]) {
		t.Fatalf("second batch deadline %v is not after first batch deadline %v", deadlines[1], deadlines[0])
	}

	// All 52 episodes across all batches must close in this single refresh pass.
	if got := dbtest.ID(t, tracedPool, openEpisodesQuery); got != 0 {
		t.Fatalf("remaining open episodes after refresh = %d, want 0", got)
	}
}

func TestReconcileUnmatchedStopsAtStartup_BacklogAcrossMultipleBatches(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	removed := models.ObaServer{
		ObaBaseURL: "https://startup-backlog.example.org",
		ServerName: "StartupBacklog",
		AgencyID:   "agency-a",
		AgencyName: "Agency A",
	}
	kept := models.ObaServer{
		ObaBaseURL: "https://kept.example.org",
		ServerName: "Kept",
		AgencyID:   "agency-b",
		AgencyName: "Agency B",
	}

	const totalStops = 52
	stopIDs := make([]string, totalStops)
	for i := 0; i < totalStops; i++ {
		stopIDs[i] = fmt.Sprintf("stop-%03d", i)
	}

	response := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
	response.Data.Entry.AgencyIDs = []string{"agency-a"}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"agency-a": stopIDs}

	tracer := &beginDeadlines{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	// Open 52 episodes in the database.
	hs := history.NewHistoryService(tracedPool, logger, "test", nil)
	hs.RecordOBAMetrics(context.Background(), removed, []models.ObaServer{removed}, response, t0)

	const openEpisodesQuery = `SELECT count(*) FROM unmatched_stop_episode WHERE closing_response_agency_id IS NULL`
	if got := dbtest.ID(t, tracedPool, openEpisodesQuery); got != totalStops {
		t.Fatalf("opened episodes = %d, want %d", got, totalStops)
	}

	tracer.reset()

	// Simulate Watchdog startup with a secondary New(...) instance over the same pool:
	// in-memory state is empty and "removed" was removed while Watchdog was down.
	appCfg := config.NewConfig(4000, "testing", []models.ObaServer{kept})
	app := New(context.Background(), appCfg, logger, &http.Client{}, "test", nil, tracedPool, nil, nil)
	app.HistoryService = history.NewHistoryService(tracedPool, logger, "test", nil)

	if !app.reconcileUnmatchedEpisodesAtStartup(context.Background(), []models.ObaServer{kept}) {
		t.Fatal("reconcileUnmatchedEpisodesAtStartup reported failure")
	}

	deadlines := tracer.list()
	if len(deadlines) != 2 {
		t.Fatalf("recorded %d transaction deadlines, want 2", len(deadlines))
	}
	if !deadlines[1].After(deadlines[0]) {
		t.Fatalf("second batch deadline %v is not after first batch deadline %v", deadlines[1], deadlines[0])
	}

	// All 52 episodes across all batches must close during startup reconciliation.
	if got := dbtest.ID(t, tracedPool, openEpisodesQuery); got != 0 {
		t.Fatalf("remaining open episodes after startup reconcile = %d, want 0", got)
	}
}

func TestReconcileUnmatchedStopsAtStartup_FailsOnCancelledContext(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.NewConfig(4000, "testing", nil)
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)
	app.HistoryService = history.NewHistoryService(pool, logger, "test", nil)
	app.InvestigationDB = pool

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	server := models.ObaServer{
		ObaBaseURL: "https://fail.example.org",
		ServerName: "FailServer",
		AgencyID:   "agency-fail",
		AgencyName: "Agency Fail",
	}

	if app.reconcileUnmatchedEpisodesAtStartup(canceledCtx, []models.ObaServer{server}) {
		t.Fatal("reconcileUnmatchedEpisodesAtStartup succeeded on cancelled context, want false")
	}
}

func TestReconcileHistoryAtStartup_RetriesVehicleCloseAfterDatabaseFailure(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	feedURL := "https://departed-vehicle.example.org/vehicles.pb"
	departed := models.ObaServer{
		ObaBaseURL: "https://departed-vehicle.example.org",
		ServerName: "Departed",
		AgencyID:   "d",
		AgencyName: "Departed",
		GtfsRTFeeds: []models.GtfsRTFeed{{
			VehiclePositionURL: feedURL,
		}},
	}
	kept := models.ObaServer{ObaBaseURL: "https://kept.example.org", ServerName: "Kept"}

	lat, lon := float32(0), float32(0)
	at := time.Now().UTC().Add(-time.Minute)
	sourceTime := at.Add(-10 * time.Second)
	status := gtfsrt.VehiclePosition_IN_TRANSIT_TO
	snapshot := &models.RealtimeData{
		ObservationAt: at,
		Vehicles: []models.RealtimeVehicle{{
			FeedID: "0",
			Vehicle: remoteGtfs.Vehicle{
				ID:                &remoteGtfs.VehicleID{ID: "bus-1"},
				Position:          &remoteGtfs.Position{Latitude: &lat, Longitude: &lon},
				Timestamp:         &sourceTime,
				CurrentStatus:     &status,
				Trip:              &remoteGtfs.Trip{ID: remoteGtfs.TripID{ID: "trip-1", RouteID: "route-1"}},
				IsEntityInMessage: true,
			},
		}},
		Feeds: []models.RealtimeFeed{{
			FeedID:             "0",
			FeedURL:            feedURL,
			FullDataset:        true,
			SourceKey:          models.FeedSourceKey(feedURL),
			ReportedVehicleIDs: map[string]struct{}{"bus-1": {}},
		}},
	}
	boxes := geo.NewBoundingBoxStore()
	boxes.Set(departed.ServerKey(), geo.BoundingBox{MinLat: 47, MaxLat: 48, MinLon: -123, MaxLon: -122})
	history.NewHistoryService(pool, logger, "test", nil).RecordVehiclePositions(ctx, departed, snapshot, metrics.NewVehicleAttributor(departed, nil, nil), boxes, nil)

	servers := []models.ObaServer{kept}
	cfg := config.NewConfig(4000, "testing", servers)
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)

	// Run ReconcileHistoryAtStartup with a live context so the unmatched-stop
	// pass succeeds, while injecting a canceled context only into the vehicle
	// pass. That isolates the vehicle-close failure propagation: without it,
	// historyStartupPending would remain false here.
	app.reconcileVehicleEpisodesHook = func(_ context.Context, s []models.ObaServer) bool {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return app.HistoryService.ReconcileOpenVehicleEpisodes(failed, s)
	}
	app.ReconcileHistoryAtStartup(ctx, servers)
	const openVehicleEpisodes = `SELECT count(*) FROM vehicle_anomaly_episode WHERE closing_response_id IS NULL`
	if got := dbtest.ID(t, pool, openVehicleEpisodes); got != 1 {
		t.Fatalf("open vehicle episodes after failed startup pass = %d, want 1", got)
	}
	if !app.historyStartupPending {
		t.Fatal("historyStartupPending = false after failed vehicle startup pass, want true")
	}

	// Clearing the hook lets the next refresh close the episode and clear pending.
	app.reconcileVehicleEpisodesHook = nil
	app.OnConfigUpdated(ctx, servers)
	if got := dbtest.ID(t, pool, openVehicleEpisodes); got != 0 {
		t.Errorf("open vehicle episodes after next refresh = %d, want 0", got)
	}
	if app.historyStartupPending {
		t.Error("historyStartupPending = true after successful refresh, want false")
	}

	// Verify the refresh path itself also sets historyStartupPending if
	// vehicle reconciliation fails during OnConfigUpdated.
	history.NewHistoryService(pool, logger, "test", nil).RecordVehiclePositions(ctx, departed, snapshot, metrics.NewVehicleAttributor(departed, nil, nil), boxes, nil)
	app.reconcileVehicleEpisodesHook = func(_ context.Context, s []models.ObaServer) bool {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return app.HistoryService.ReconcileOpenVehicleEpisodes(failed, s)
	}
	app.OnConfigUpdated(ctx, servers)
	if got := dbtest.ID(t, pool, openVehicleEpisodes); got != 1 {
		t.Fatalf("open vehicle episodes after failed refresh = %d, want 1", got)
	}
	if !app.historyStartupPending {
		t.Fatal("historyStartupPending = false after failed refresh vehicle pass, want true")
	}

	app.reconcileVehicleEpisodesHook = nil
	app.OnConfigUpdated(ctx, servers)
	if got := dbtest.ID(t, pool, openVehicleEpisodes); got != 0 {
		t.Errorf("open vehicle episodes after retry refresh = %d, want 0", got)
	}
	if app.historyStartupPending {
		t.Error("historyStartupPending = true after retry refresh, want false")
	}
}

func TestFlushRemovedServerHistory_MixedBaseURLAgencyRemoved(t *testing.T) {
	for _, bundleCoversB := range []bool{true, false} {
		name := "covered_takeover"
		if !bundleCoversB {
			name = "uncovered_closes"
		}
		t.Run(name, func(t *testing.T) {
			pool := dbtest.NewMigratedPool(t)
			ctx := context.Background()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

			const baseURL = "https://mixed-flush.example.org"
			mixed := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed"}
			mixedB := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed", AgencyID: "b", AgencyName: "Agency b"}

			response := func(agencyIDs []string, unmatched map[string][]string) *metrics.OBAMetrics {
				r := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
				r.Data.Entry.AgencyIDs = agencyIDs
				r.Data.Entry.StopIDsUnmatched = unmatched
				return r
			}

			// Both entries initially configured in Watchdog.
			cfg := config.NewConfig(4000, "testing", []models.ObaServer{mixed, mixedB})
			app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)

			// Open stop "1" under server-scoped "a", and stop "2" under agency-scoped "b".
			app.HistoryService.RecordOBAMetrics(ctx, mixed, []models.ObaServer{{AgencyID: "a", AgencyName: "Agency a"}}, response([]string{"a"}, map[string][]string{"a": {"1"}}), t0)
			app.HistoryService.RecordOBAMetrics(ctx, mixedB, []models.ObaServer{mixedB}, response([]string{"b"}, map[string][]string{"b": {"2"}}), t0)

			// Seed static data for agency "a".
			app.GtfsService.StaticStore.Set(models.ServerKey(baseURL, "a"), &models.StaticData{})

			// Seed the leftover "b" static key in both refresh subtests (covered and
			// uncovered) from when agency-scoped "b" was configured (#592).
			app.GtfsService.StaticStore.Set(models.ServerKey(baseURL, "b"), &models.StaticData{})

			if bundleCoversB {
				// The server-scoped bundle covers "b": both "a" and "b" are declared.
				app.GtfsService.RouteAgencyIndex.Replace(mixed.ServerKey(), nil, nil, map[string]string{"a": "Agency a", "b": "Agency b"})
			} else {
				// The server-scoped bundle does not cover "b": only agency "a" is declared.
				app.GtfsService.RouteAgencyIndex.Replace(mixed.ServerKey(), nil, nil, map[string]string{"a": "Agency a"})
			}

			// Remove mixedB (agency "b"), keeping only mixed through the real OnConfigUpdated flow.
			updated := []models.ObaServer{mixed}
			cfg.UpdateConfig(updated)
			app.OnConfigUpdated(ctx, updated)

			rows, err := pool.Query(ctx, `
				SELECT s.oba_stop_id, e.close_reason
				FROM unmatched_stop_episode e
				JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			reasonByStop := make(map[string]*string)
			for rows.Next() {
				var stopID string
				var reason *string
				if err := rows.Scan(&stopID, &reason); err != nil {
					t.Fatal(err)
				}
				reasonByStop[stopID] = reason
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}

			// Stop "1" (agency "a", still covered by server-scoped entry) must remain open.
			if reason := reasonByStop["1"]; reason != nil {
				t.Errorf("stop 1 close_reason = %q, want still open", *reason)
			}
			if bundleCoversB {
				// Stop "2" (agency "b", covered by server-scoped bundle) stays open via takeover.
				if reason := reasonByStop["2"]; reason != nil {
					t.Errorf("stop 2 close_reason = %q, want still open (takeover)", *reason)
				}
			} else {
				// Stop "2" (agency "b", not covered by server-scoped bundle) closes as agency_removed.
				if reason := reasonByStop["2"]; reason == nil || *reason != "agency_removed" {
					t.Errorf("stop 2 close_reason = %v, want agency_removed", reason)
				}
			}
		})
	}
}

func TestReconcileHistoryAtStartup_MixedBaseURLAgencyRemoved(t *testing.T) {
	for _, bundleCoversB := range []bool{true, false} {
		name := "covered_takeover"
		if !bundleCoversB {
			name = "uncovered_closes"
		}
		t.Run(name, func(t *testing.T) {
			pool := dbtest.NewMigratedPool(t)
			ctx := context.Background()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

			const baseURL = "https://mixed-startup.example.org"
			mixed := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed"}
			mixedB := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed", AgencyID: "b", AgencyName: "Agency b"}

			response := func(agencyIDs []string, unmatched map[string][]string) *metrics.OBAMetrics {
				r := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
				r.Data.Entry.AgencyIDs = agencyIDs
				r.Data.Entry.StopIDsUnmatched = unmatched
				return r
			}

			hs := history.NewHistoryService(pool, logger, "test", nil)
			hs.RecordOBAMetrics(ctx, mixed, []models.ObaServer{{AgencyID: "a", AgencyName: "Agency a"}}, response([]string{"a"}, map[string][]string{"a": {"1"}}), t0)
			hs.RecordOBAMetrics(ctx, mixedB, []models.ObaServer{mixedB}, response([]string{"b"}, map[string][]string{"b": {"2"}}), t0)

			// Startup with only mixed configured (agency "b" was removed while down).
			// StaticStore is initially empty, reproducing production startup state.
			cfg := config.NewConfig(4000, "testing", []models.ObaServer{mixed})
			app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)

			app.ReconcileHistoryAtStartup(ctx, []models.ObaServer{mixed})

			// Without static data, server-scoped reconciliation is deferred.
			if !app.historyStartupPending {
				t.Fatal("historyStartupPending = false after startup with empty StaticStore, want true")
			}

			queryReasons := func() map[string]*string {
				rows, err := pool.Query(ctx, `
					SELECT s.oba_stop_id, e.close_reason
					FROM unmatched_stop_episode e
					JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id`)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				reasons := make(map[string]*string)
				for rows.Next() {
					var stopID string
					var reason *string
					if err := rows.Scan(&stopID, &reason); err != nil {
						t.Fatal(err)
					}
					reasons[stopID] = reason
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				return reasons
			}

			// Both episodes must remain open before static data loads.
			initialReasons := queryReasons()
			if reason := initialReasons["1"]; reason != nil {
				t.Fatalf("before static publication: stop 1 close_reason = %q, want open", *reason)
			}
			if reason := initialReasons["2"]; reason != nil {
				t.Fatalf("before static publication: stop 2 close_reason = %q, want open", *reason)
			}

			// Static bundle arrives for the server-scoped entry.
			app.GtfsService.StaticStore.Set(models.ServerKey(baseURL, "a"), &models.StaticData{})
			agencyNames := map[string]string{"a": "Agency a"}
			if bundleCoversB {
				app.GtfsService.StaticStore.Set(models.ServerKey(baseURL, "b"), &models.StaticData{})
				agencyNames["b"] = "Agency b"
			}
			app.GtfsService.RouteAgencyIndex.Replace(mixed.ServerKey(), nil, nil, agencyNames)

			// Static version publication hook triggers retry of startup reconciliation.
			app.GtfsService.VersionObserver(gtfs.StaticVersionPublication{Server: mixed})

			if app.historyStartupPending {
				t.Error("historyStartupPending = true after static publication, want false")
			}

			finalReasons := queryReasons()
			if reason := finalReasons["1"]; reason != nil {
				t.Errorf("stop 1 close_reason = %q, want still open", *reason)
			}
			if bundleCoversB {
				// Takeover: server-scoped entry still covers "b", so episode stays open.
				if reason := finalReasons["2"]; reason != nil {
					t.Errorf("stop 2 close_reason = %q, want still open (takeover)", *reason)
				}
			} else {
				// Departure: "b" is not covered by server-scoped bundle, closes as agency_removed.
				if reason := finalReasons["2"]; reason == nil || *reason != "agency_removed" {
					t.Errorf("stop 2 close_reason = %v, want agency_removed", reason)
				}
			}
		})
	}
}

func TestReconcileHistoryAtStartup_AgencyScopedSnapshotPresentServerScopedNotLoaded(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	const baseURL = "https://startup-ordering.example.org"
	mixed := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed"}
	mixedA := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed", AgencyID: "a", AgencyName: "Agency a"}

	response := func(agencyIDs []string, unmatched map[string][]string) *metrics.OBAMetrics {
		r := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
		r.Data.Entry.AgencyIDs = agencyIDs
		r.Data.Entry.StopIDsUnmatched = unmatched
		return r
	}

	hs := history.NewHistoryService(pool, logger, "test", nil)
	// Open stop "1" under agency-scoped "a", and stop "2" under server-scoped "b".
	hs.RecordOBAMetrics(ctx, mixedA, []models.ObaServer{mixedA}, response([]string{"a", "b"}, map[string][]string{"a": {"1"}}), t0)
	hs.RecordOBAMetrics(ctx, mixed, []models.ObaServer{{AgencyID: "b", AgencyName: "Agency b"}}, response([]string{"a", "b"}, map[string][]string{"b": {"2"}}), t0)

	// Both entries configured in Watchdog.
	cfg := config.NewConfig(4000, "testing", []models.ObaServer{mixed, mixedA})
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)

	// Agency-scoped entry X/a's bundle publishes first: its snapshot is present
	// in StaticStore, but the server-scoped bundle has NOT loaded yet (#592).
	app.GtfsService.StaticStore.Set(models.ServerKey(baseURL, "a"), &models.StaticData{})
	app.GtfsService.RouteAgencyIndex.Replace(mixedA.ServerKey(), nil, nil, map[string]string{"a": "Agency a"})

	app.ReconcileHistoryAtStartup(ctx, []models.ObaServer{mixed, mixedA})

	// Server-scoped bundle is not loaded, so reconciliation must stay pending.
	if !app.historyStartupPending {
		t.Fatal("historyStartupPending = false, want true when server-scoped bundle has not loaded")
	}

	rows, err := pool.Query(ctx, `
		SELECT s.oba_stop_id, e.close_reason
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var stopID string
		var reason *string
		if err := rows.Scan(&stopID, &reason); err != nil {
			t.Fatal(err)
		}
		if reason != nil {
			t.Fatalf("stop %s close_reason = %q, want still open (must not close while server-scoped static pending)", stopID, *reason)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestFlushRemovedServerHistory_PureServerScopedSkipsFlushOnBundleDrop(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	const baseURL = "https://pure-scoped.example.org"
	scoped := models.ObaServer{ObaBaseURL: baseURL, ServerName: "PureScoped"}

	response := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
	response.Data.Entry.AgencyIDs = []string{"a", "c"}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"c": {"stop-c"}}

	cfg := config.NewConfig(4000, "testing", []models.ObaServer{scoped})
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)
	app.HistoryService.RecordOBAMetrics(ctx, scoped, []models.ObaServer{
		{AgencyID: "a", AgencyName: "Agency a"},
		{AgencyID: "c", AgencyName: "Agency c"},
	}, response, t0)

	// New bundle drops "c", leaving only "a".
	app.GtfsService.RouteAgencyIndex.Replace(scoped.ServerKey(), nil, nil, map[string]string{"a": "Agency a"})

	// Refresh on pure server-scoped URL must not close "c" as agency_removed.
	app.OnConfigUpdated(ctx, []models.ObaServer{scoped})
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE closing_response_agency_id IS NULL`); got != 1 {
		t.Fatalf("open episodes after pure server-scoped refresh = %d, want 1", got)
	}
}

func TestServerScopedAgencies_UsesDeclaredSetWithoutSnapshotKey(t *testing.T) {
	cfg := config.NewConfig(4000, "testing", nil)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, nil, nil, nil)

	const baseURL = "https://declared-only.example.org"
	scoped := models.ObaServer{ObaBaseURL: baseURL, ServerName: "DeclaredOnly"}
	// Only "a" has a StaticStore entry; "b" is declared in RouteAgencyIndex without a StaticStore key.
	app.GtfsService.StaticStore.Set(models.ServerKey(baseURL, "a"), &models.StaticData{})
	app.GtfsService.RouteAgencyIndex.Replace(scoped.ServerKey(), nil, nil, map[string]string{
		"a": "Agency a",
		"b": "Agency b",
	})

	got, ok := app.serverScopedAgencies(scoped, func(string) bool { return false })
	if !ok {
		t.Fatal("serverScopedAgencies returned ok=false, want true")
	}
	if !got["a"] || !got["b"] || len(got) != 2 {
		t.Fatalf("serverScopedAgencies = %v, want {a: true, b: true}", got)
	}
}

func TestFlushRemovedServerHistory_SharedToServerScopedRetriesFailedFlush(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	const baseURL = "https://shared-retry.example.org"
	mixed := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed"}
	mixedB := models.ObaServer{ObaBaseURL: baseURL, ServerName: "Mixed", AgencyID: "b", AgencyName: "Agency b"}

	response := func(agencyIDs []string, unmatched map[string][]string) *metrics.OBAMetrics {
		r := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
		r.Data.Entry.AgencyIDs = agencyIDs
		r.Data.Entry.StopIDsUnmatched = unmatched
		return r
	}

	cfg := config.NewConfig(4000, "testing", []models.ObaServer{mixed, mixedB})
	app := New(context.Background(), cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)
	app.HistoryService.RecordOBAMetrics(ctx, mixed, []models.ObaServer{{AgencyID: "a", AgencyName: "Agency a"}}, response([]string{"a"}, map[string][]string{"a": {"1"}}), t0)
	app.HistoryService.RecordOBAMetrics(ctx, mixedB, []models.ObaServer{mixedB}, response([]string{"b"}, map[string][]string{"b": {"2"}}), t0)
	app.GtfsService.RouteAgencyIndex.Replace(mixed.ServerKey(), nil, nil, map[string]string{"a": "Agency a"})

	// Remove the last agency-scoped entry while the DB flush fails (canceled ctx).
	updated := []models.ObaServer{mixed}
	cfg.UpdateConfig(updated)
	failedCtx, cancel := context.WithCancel(ctx)
	cancel()
	app.OnConfigUpdated(failedCtx, updated)

	if !app.agencyScopedBaseURLs[baseURL] {
		t.Fatal("agencyScopedBaseURLs[baseURL] cleared on failed flush, want retained for retry")
	}
	if !app.historyStartupPending {
		t.Fatal("historyStartupPending = false after failed flush, want true")
	}
	const openEpisodes = `SELECT count(*) FROM unmatched_stop_episode WHERE closing_response_agency_id IS NULL`
	if got := dbtest.ID(t, pool, openEpisodes); got != 2 {
		t.Fatalf("open episodes after failed flush = %d, want 2", got)
	}

	// Next refresh with a live context must retry FlushAgencies and close stop "2".
	app.OnConfigUpdated(ctx, updated)
	if app.agencyScopedBaseURLs[baseURL] {
		t.Error("agencyScopedBaseURLs[baseURL] still set after successful flush, want cleared")
	}
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE close_reason = 'agency_removed'`); got != 1 {
		t.Errorf("agency_removed episodes after retry = %d, want 1", got)
	}
}

type sqlCancelTracer struct {
	substring string
	enabled   atomic.Bool
}

func (s *sqlCancelTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if s.enabled.Load() && strings.Contains(data.SQL, s.substring) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled
	}
	return ctx
}

func (s *sqlCancelTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestFlushRemovedServerHistory_RemovedServerRetriesFailedClose(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	removed := models.ObaServer{
		ObaBaseURL: "https://removed-close.example.org",
		ServerName: "RemovedClose",
		AgencyID:   "a",
		AgencyName: "Agency A",
	}
	kept := models.ObaServer{
		ObaBaseURL: "https://kept-close.example.org",
		ServerName: "KeptClose",
		AgencyID:   "b",
		AgencyName: "Agency B",
	}

	tracer := &sqlCancelTracer{substring: "INSERT INTO onebusaway_metrics_response"}
	tracer.enabled.Store(true)
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	response := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
	response.Data.Entry.AgencyIDs = []string{"a"}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"stop-1"}}

	hs := history.NewHistoryService(tracedPool, logger, "test", nil)
	// Fails the initial write, leaving the poll buffered in memory (entry.pending)
	// and no open rows in PostgreSQL yet so ReconcileRemovedServers sees nothing.
	hs.RecordOBAMetrics(ctx, removed, []models.ObaServer{removed}, response, t0)

	appCfg := config.NewConfig(4000, "testing", []models.ObaServer{removed, kept})
	app := New(ctx, appCfg, logger, &http.Client{}, "test", nil, tracedPool, nil, nil)
	app.HistoryService = hs

	updated := []models.ObaServer{kept}
	appCfg.UpdateConfig(updated)
	app.OnConfigUpdated(ctx, updated)

	if !app.historyStartupPending {
		t.Fatal("historyStartupPending = false after failed CloseServer, want true")
	}
	if urls := app.HistoryService.TrackedServerURLs(); len(urls) != 1 || urls[0] != removed.ObaBaseURL {
		t.Fatalf("tracked servers after failed CloseServer = %v, want [%s]", urls, removed.ObaBaseURL)
	}

	// Next refresh with the fault cleared drains the pending poll and closes it cleanly.
	tracer.enabled.Store(false)
	app.OnConfigUpdated(ctx, updated)

	// Retry also runs startup reconciliation for the configured agency-scoped server
	// (`kept`), which registers an empty entry; only `removed` must be evicted.
	for _, url := range app.HistoryService.TrackedServerURLs() {
		if url == removed.ObaBaseURL {
			t.Errorf("removed server %q still tracked after retry", removed.ObaBaseURL)
		}
	}
	if app.historyStartupPending {
		t.Errorf("historyStartupPending = true after retry, want false")
	}
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE close_reason = 'agency_removed'`); got != 1 {
		t.Errorf("agency_removed episodes after retry = %d, want 1", got)
	}
}

func TestFlushRemovedServerHistory_RemovedServerRetryPreservesPendingWithOpenEpisodes(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)

	removed := models.ObaServer{
		ObaBaseURL: "https://removed-open-retry.example.org",
		ServerName: "RemovedOpenRetry",
		AgencyID:   "a",
		AgencyName: "Agency A",
	}
	kept := models.ObaServer{
		ObaBaseURL: "https://kept-open-retry.example.org",
		ServerName: "KeptOpenRetry",
		AgencyID:   "b",
		AgencyName: "Agency B",
	}

	tracer := &sqlCancelTracer{substring: "INSERT INTO onebusaway_metrics_response"}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	hs := history.NewHistoryService(tracedPool, logger, "test", nil)

	// Persist an open episode at t0 so ReconcileRemovedServers sees it later.
	firstResp := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
	firstResp.Data.Entry.AgencyIDs = []string{"a"}
	firstResp.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"stop-1"}}
	hs.RecordOBAMetrics(ctx, removed, []models.ObaServer{removed}, firstResp, t0)

	// Buffer a later poll at t1 while writes fail.
	tracer.enabled.Store(true)
	pendingResp := &metrics.OBAMetrics{CurrentTime: t1.UnixMilli(), Version: 2}
	pendingResp.Data.Entry.AgencyIDs = []string{"a"}
	pendingResp.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"stop-1", "stop-2"}}
	hs.RecordOBAMetrics(ctx, removed, []models.ObaServer{removed}, pendingResp, t1)

	appCfg := config.NewConfig(4000, "testing", []models.ObaServer{removed, kept})
	app := New(ctx, appCfg, logger, &http.Client{}, "test", nil, tracedPool, nil, nil)
	app.HistoryService = hs

	// Remove the server while the write fault is active -> CloseServer fails once,
	// ReconcileRemovedServers skips the tracked entry, and entry.pending stays intact.
	updated := []models.ObaServer{kept}
	appCfg.UpdateConfig(updated)
	app.OnConfigUpdated(ctx, updated)
	if !app.historyStartupPending {
		t.Fatal("historyStartupPending = false after failed CloseServer, want true")
	}
	foundRemoved := false
	for _, url := range app.HistoryService.TrackedServerURLs() {
		if url == removed.ObaBaseURL {
			foundRemoved = true
		}
	}
	if !foundRemoved {
		t.Fatalf("removed server %q dropped while pending drain still failing", removed.ObaBaseURL)
	}
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE close_reason = 'agency_removed'`); got != 0 {
		t.Fatalf("agency_removed episodes before recovery = %d, want 0", got)
	}

	// Next refresh recovers: startup reconciliation skips the tracked entry rather than
	// dropping entry.pending, and CloseServer drains stop-2 before closing both episodes.
	tracer.enabled.Store(false)
	app.OnConfigUpdated(ctx, updated)

	for _, url := range app.HistoryService.TrackedServerURLs() {
		if url == removed.ObaBaseURL {
			t.Errorf("removed server %q still tracked after retry", removed.ObaBaseURL)
		}
	}
	if app.historyStartupPending {
		t.Errorf("historyStartupPending = true after retry, want false")
	}

	rows, err := pool.Query(ctx, `
		SELECT s.oba_stop_id, e.close_reason
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	reasonByStop := make(map[string]*string)
	for rows.Next() {
		var stopID string
		var reason *string
		if err := rows.Scan(&stopID, &reason); err != nil {
			t.Fatal(err)
		}
		reasonByStop[stopID] = reason
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(reasonByStop) != 2 {
		t.Fatalf("got %d episodes, want 2 (%v)", len(reasonByStop), reasonByStop)
	}
	for _, stopID := range []string{"stop-1", "stop-2"} {
		reason := reasonByStop[stopID]
		if reason == nil || *reason != "agency_removed" {
			t.Errorf("%s close_reason = %v, want agency_removed", stopID, reason)
		}
	}
}

func TestReconcileHistoryAtStartup_RemovedServerRetriesOnStaticPublicationAfterFailure(t *testing.T) {
	pool := dbtest.NewMigratedPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	removed := models.ObaServer{
		ObaBaseURL: "https://removed-startup-static.example.org",
		ServerName: "RemovedStartupStatic",
		AgencyID:   "a",
		AgencyName: "Agency A",
	}
	kept := models.ObaServer{
		ObaBaseURL: "https://kept-startup-static.example.org",
		ServerName: "KeptStartupStatic",
	}

	response := &metrics.OBAMetrics{CurrentTime: t0.UnixMilli(), Version: 2}
	response.Data.Entry.AgencyIDs = []string{"a"}
	response.Data.Entry.StopIDsUnmatched = map[string][]string{"a": {"stop-1"}}
	history.NewHistoryService(pool, logger, "test", nil).RecordOBAMetrics(ctx, removed, []models.ObaServer{removed}, response, t0)

	servers := []models.ObaServer{kept}
	cfg := config.NewConfig(4000, "testing", servers)
	app := New(ctx, cfg, logger, &http.Client{}, "test", nil, pool, nil, nil)

	// Startup pass fails: removed must not stay tracked in memory, and startup
	// reconciliation remains pending.
	failedCtx, cancel := context.WithCancel(ctx)
	cancel()
	app.ReconcileHistoryAtStartup(failedCtx, servers)
	if !app.historyStartupPending {
		t.Fatal("historyStartupPending = false after failed startup pass, want true")
	}
	for _, url := range app.HistoryService.TrackedServerURLs() {
		if url == removed.ObaBaseURL {
			t.Fatalf("removed server %q left tracked after failed ReconcileRemovedServers", removed.ObaBaseURL)
		}
	}
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE closing_response_agency_id IS NULL`); got != 1 {
		t.Fatalf("open episodes after failed startup pass = %d, want 1", got)
	}

	// Under --config-file there is no refresh loop calling CloseServer; a static
	// bundle publication retries startup reconciliation and must close removed.
	app.GtfsService.VersionObserver(gtfs.StaticVersionPublication{Server: kept})

	if app.historyStartupPending {
		t.Errorf("historyStartupPending = true after static publication retry, want false")
	}
	for _, url := range app.HistoryService.TrackedServerURLs() {
		if url == removed.ObaBaseURL {
			t.Errorf("removed server %q still tracked after static publication retry", removed.ObaBaseURL)
		}
	}
	if got := dbtest.ID(t, pool, `SELECT count(*) FROM unmatched_stop_episode WHERE close_reason = 'agency_removed'`); got != 1 {
		t.Errorf("agency_removed episodes after static publication retry = %d, want 1", got)
	}
}
