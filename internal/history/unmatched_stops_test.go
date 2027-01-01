package history

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/db/dbtest"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/report"
	"watchdog.onebusaway.org/internal/utils"
)

// stopServer is a server-scoped entry: it records every agency it is given.
var stopServer = models.ObaServer{
	ServerName: "Stop Transit",
	ObaBaseURL: "https://api.stop-transit.example",
}

var stopT0 = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

func stopAgency(agencyID string) models.ObaServer {
	agency := stopServer
	agency.AgencyID = agencyID
	agency.AgencyName = "Agency " + agencyID
	return agency
}

func stopAgencies(agencyIDs ...string) []models.ObaServer {
	agencies := make([]models.ObaServer, len(agencyIDs))
	for i, id := range agencyIDs {
		agencies[i] = stopAgency(id)
	}
	return agencies
}

// stopsResponse builds a response whose agencyIDs are complete and whose
// unmatched stop lists and counts are unmatched.
func stopsResponse(complete []string, unmatched map[string][]string) *metrics.OBAMetrics {
	response := &metrics.OBAMetrics{CurrentTime: stopT0.UnixMilli(), Version: 2}
	response.Data.Entry.AgencyIDs = complete
	response.Data.Entry.StopIDsUnmatched = unmatched
	counts := make(map[string]int, len(unmatched))
	for agencyID, ids := range unmatched {
		counts[agencyID] = len(ids)
	}
	response.Data.Entry.StopIDsUnmatchedCount = counts
	return response
}

// queryCounter records the SQL of every statement run on a pool, including
// BEGIN and COMMIT.
type queryCounter struct {
	mu   sync.Mutex
	sqls []string
}

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sqls = append(c.sqls, data.SQL)
	return ctx
}

func (c *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *queryCounter) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sqls = nil
}

func (c *queryCounter) count(substr string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, sql := range c.sqls {
		if strings.Contains(sql, substr) {
			n++
		}
	}
	return n
}

func newCountedHistory(t *testing.T) (*HistoryService, *pgxpool.Pool, *queryCounter) {
	t.Helper()
	counter := &queryCounter{}
	pool := newMigratedPoolWithTracer(t, counter)
	counter.reset()
	return NewHistoryService(pool, discardLogger(), "test-build", nil), pool, counter
}

func memoryEpisode(t *testing.T, h *HistoryService, agencyID, stopID string) *openEpisode {
	t.Helper()
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.open[stopKey(agencyID, stopID)]
}

type storedEpisode struct {
	stopID         string
	lastReportedAt time.Time
	closeReason    *string
	openedAt       time.Time
	closedAt       *time.Time
}

func storedEpisodes(t *testing.T, pool *pgxpool.Pool) []storedEpisode {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT s.oba_stop_id, e.last_reported_at, e.close_reason, opening.observed_at, closing.observed_at
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id
		JOIN onebusaway_metrics_response_agency oa ON oa.response_agency_id = e.first_response_agency_id
		JOIN onebusaway_metrics_response opening ON opening.response_id = oa.response_id
		LEFT JOIN onebusaway_metrics_response_agency ca ON ca.response_agency_id = e.closing_response_agency_id
		LEFT JOIN onebusaway_metrics_response closing ON closing.response_id = ca.response_id
		ORDER BY e.unmatched_stop_episode_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var episodes []storedEpisode
	for rows.Next() {
		var e storedEpisode
		if err := rows.Scan(&e.stopID, &e.lastReportedAt, &e.closeReason, &e.openedAt, &e.closedAt); err != nil {
			t.Fatal(err)
		}
		episodes = append(episodes, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return episodes
}

func onlyEpisode(t *testing.T, pool *pgxpool.Pool) storedEpisode {
	t.Helper()
	episodes := storedEpisodes(t, pool)
	if len(episodes) != 1 {
		t.Fatalf("got %d episodes, want 1: %+v", len(episodes), episodes)
	}
	return episodes[0]
}

// episodeFor returns the only stored episode of a stop.
func episodeFor(t *testing.T, pool *pgxpool.Pool, stopID string) storedEpisode {
	t.Helper()
	var found []storedEpisode
	for _, episode := range storedEpisodes(t, pool) {
		if episode.stopID == stopID {
			found = append(found, episode)
		}
	}
	if len(found) != 1 {
		t.Fatalf("got %d episodes of stop %q, want 1: %+v", len(found), stopID, found)
	}
	return found[0]
}

// withStaticVersion records a static version for stopServer, makes it current
// and publishes stops as agency "a"'s snapshot.
func withStaticVersion(t *testing.T, h *HistoryService, pool *pgxpool.Pool, store *gtfs.StaticStore, publishedAt time.Time, stops ...remoteGtfs.Stop) int64 {
	t.Helper()
	var versionID int64
	inTx(t, pool, func(q *dbgen.Queries) error {
		serverID, err := ensureServer(ctx, q, stopServer, nil)
		if err != nil {
			return err
		}
		versionID, err = q.InsertGTFSStaticVersion(ctx, dbgen.InsertGTFSStaticVersionParams{ServerID: serverID, PublishedAt: publishedAt})
		return err
	})
	store.Set(models.ServerKey(stopServer.ObaBaseURL, "a"), &models.StaticData{Stops: stops})
	h.SetStaticStore(store)
	snapshot, _ := store.Get(models.ServerKey(stopServer.ObaBaseURL, "a"))
	h.static.set(stopServer.ServerKey(), publishedAt, staticVersion{
		id:        versionID,
		snapshots: map[string]*models.StaticData{models.ServerKey(stopServer.ObaBaseURL, "a"): snapshot},
	}, nil)
	return versionID
}

func floatPtr(v float64) *float64 { return &v }

func testStop(id, name string, parent *remoteGtfs.Stop) remoteGtfs.Stop {
	return remoteGtfs.Stop{Id: id, Name: name, Type: 0, Latitude: floatPtr(47.6), Longitude: floatPtr(-122.3), Parent: parent}
}

func TestPlanStopEpisodes(t *testing.T) {
	open := map[unmatchedKey]*openEpisode{
		stopKey("a", "1"): {},
		stopKey("a", "2"): {},
		stopKey("b", "9"): {},
	}
	response := stopsResponse([]string{"a"}, map[string][]string{"a": {"1", "3", "3", ""}, "b": {"8"}})

	plan := planUnmatchedEpisodes(open, stopAgencies("a", "b", "a"), response)

	if len(plan.agencies) != 2 {
		t.Errorf("agencies = %d, want 2 without duplicates", len(plan.agencies))
	}
	if !plan.complete["a"] || plan.complete["b"] {
		t.Errorf("complete = %v, want only a", plan.complete)
	}
	if want := []unmatchedKey{stopKey("a", "3")}; !equalKeys(plan.opens, want) {
		t.Errorf("opens = %v, want %v", plan.opens, want)
	}
	if want := []unmatchedKey{stopKey("a", "2")}; !equalKeys(plan.closes, want) {
		t.Errorf("closes = %v, want %v", plan.closes, want)
	}
	if want := []unmatchedKey{stopKey("a", "1")}; !equalKeys(plan.still, want) {
		t.Errorf("still = %v, want %v", plan.still, want)
	}
}

func equalKeys(a, b []unmatchedKey) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRecordOBAMetrics_NilPoolNoop(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test-build", nil)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)
	h.Flush(ctx)
	if !h.CloseServer(ctx, stopServer.ObaBaseURL) {
		t.Error("CloseServer without storage reported a failure")
	}
}

func TestRecordOBAMetrics_Opens(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour), testStop("1", "Main St", nil))

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	episode := onlyEpisode(t, pool)
	if episode.stopID != "1" || !episode.openedAt.Equal(stopT0) || !episode.lastReportedAt.Equal(stopT0) || episode.closeReason != nil {
		t.Errorf("episode = %+v, want stop 1 open at %v", episode, stopT0)
	}
	var complete bool
	var unmatchedStops *int32
	var upstream *time.Time
	var apiVersion *int32
	if err := pool.QueryRow(ctx, `
		SELECT ra.response_complete, ra.unmatched_stop_count, r.upstream_current_time, r.api_version
		FROM onebusaway_metrics_response_agency ra
		JOIN onebusaway_metrics_response r ON r.response_id = ra.response_id`).Scan(&complete, &unmatchedStops, &upstream, &apiVersion); err != nil {
		t.Fatal(err)
	}
	if !complete || unmatchedStops == nil || *unmatchedStops != 1 {
		t.Errorf("response agency: complete=%v unmatched_stop_count=%v, want true and 1", complete, unmatchedStops)
	}
	if upstream == nil || !upstream.Equal(stopT0) || apiVersion == nil || *apiVersion != 2 {
		t.Errorf("response: upstream_current_time=%v api_version=%v", upstream, apiVersion)
	}
	var found bool
	var name *string
	if err := pool.QueryRow(ctx, `
		SELECT v.static_stop_found, v.stop_name
		FROM unmatched_stop_episode_metadata m
		JOIN stop_metadata_version v ON v.stop_metadata_version_id = m.stop_metadata_version_id`).Scan(&found, &name); err != nil {
		t.Fatal(err)
	}
	if !found || name == nil || *name != "Main St" {
		t.Errorf("metadata: found=%v name=%v, want true and Main St", found, name)
	}
}

func TestRecordOBAMetrics_StillReported(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	response := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, stopT0)
	counter.reset()

	later := stopT0.Add(30 * time.Second)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, later)

	if n := counter.count(""); n != 0 {
		t.Fatalf("still-reported poll ran %d statements, want 0", n)
	}
	if got := memoryEpisode(t, h, "a", "1").lastReportedAt; !got.Equal(later) {
		t.Errorf("last reported in memory = %v, want %v", got, later)
	}
	if got := onlyEpisode(t, pool).lastReportedAt; !got.Equal(stopT0) {
		t.Errorf("stored last_reported_at = %v, want %v until the save is due", got, stopT0)
	}
}

func TestRecordOBAMetrics_QuietPollNoDatabase(t *testing.T) {
	h, _, counter := newCountedHistory(t)
	quiet := stopsResponse([]string{"a"}, map[string][]string{})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), quiet, stopT0)
	counter.reset()

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), quiet, stopT0.Add(30*time.Second))

	if n := counter.count(""); n != 0 {
		t.Fatalf("quiet poll ran %d statements, want 0", n)
	}
}

func TestRecordOBAMetrics_LoadsOpenEpisodesOnce(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	response := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	for i := 0; i < 3; i++ {
		h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, stopT0.Add(time.Duration(i)*30*time.Second))
	}
	if n := counter.count("ListOpenUnmatchedStopEpisodesForServer"); n != 1 {
		t.Fatalf("loaded open episodes %d times, want 1", n)
	}

	// After a restart the open episode is loaded, not opened again.
	restarted := NewHistoryService(pool, discardLogger(), "test-build", nil)
	restarted.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, stopT0.Add(2*time.Minute))
	if n := count(t, pool, "unmatched_stop_episode"); n != 1 {
		t.Fatalf("got %d episodes after restart, want 1", n)
	}
	if memoryEpisode(t, restarted, "a", "1") == nil {
		t.Fatal("restarted service did not load the open episode")
	}
}

// TestRecordOBAMetrics_FailedWriteReplayedWithOwnTime: a poll whose write
// fails is replayed by the next poll, so the open and the close keep the time
// and response of the poll that saw them (#590).
func TestRecordOBAMetrics_FailedWriteReplayedWithOwnTime(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	quiet := stopsResponse([]string{"a"}, map[string][]string{})
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	h.RecordOBAMetrics(ctx, stopServer, agencies, quiet, stopT0)
	openedAt := stopT0.Add(1 * time.Minute)
	h.RecordOBAMetrics(canceled, stopServer, agencies, reported, openedAt)
	if n := count(t, pool, "unmatched_stop_episode"); n != 0 {
		t.Fatalf("failed write left %d episodes", n)
	}
	lastSeen := stopT0.Add(2 * time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, lastSeen)
	if got := onlyEpisode(t, pool).openedAt; !got.Equal(openedAt) {
		t.Fatalf("opened at %v, want the failed poll's time %v", got, openedAt)
	}

	closedAt := stopT0.Add(3 * time.Minute)
	h.RecordOBAMetrics(canceled, stopServer, agencies, quiet, closedAt)
	if onlyEpisode(t, pool).closeReason != nil {
		t.Fatal("failed write closed the episode")
	}
	h.RecordOBAMetrics(ctx, stopServer, agencies, quiet, stopT0.Add(4*time.Minute))
	episode := onlyEpisode(t, pool)
	if episode.closedAt == nil || !episode.closedAt.Equal(closedAt) {
		t.Fatalf("closed at %v, want the failed poll's time %v", episode.closedAt, closedAt)
	}
	if !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("last_reported_at = %v, want %v", episode.lastReportedAt, lastSeen)
	}
	if n := count(t, pool, "onebusaway_metrics_response"); n != 2 {
		t.Errorf("got %d responses, want the opening and the closing poll's", n)
	}
}

func TestLastReported_SavedEveryTenMinutes(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	response := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, stopT0)
	counter.reset()

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, stopT0.Add(9*time.Minute))
	if n := counter.count(""); n != 0 {
		t.Fatalf("poll before 10 minutes ran %d statements, want 0", n)
	}

	saveAt := stopT0.Add(10 * time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, saveAt)
	if n := counter.count("SaveUnmatchedStopLastReported"); n != 1 {
		t.Fatalf("save ran %d times, want 1", n)
	}
	if got := onlyEpisode(t, pool).lastReportedAt; !got.Equal(saveAt) {
		t.Errorf("stored last_reported_at = %v, want %v", got, saveAt)
	}
	if n := count(t, pool, "onebusaway_metrics_response"); n != 1 {
		t.Errorf("save wrote %d responses, want only the opening one", n)
	}
}

func TestRecordOBAMetrics_ClosesOnCompleteOmission(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{}), stopT0.Add(time.Minute))

	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != "not_reported" {
		t.Fatalf("close_reason = %v, want not_reported", episode.closeReason)
	}
	if memoryEpisode(t, h, "a", "1") != nil {
		t.Error("closed episode is still in memory")
	}
}

func TestLastReported_SavedOnClose(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, lastSeen)

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{}), stopT0.Add(2*time.Minute))

	if got := onlyEpisode(t, pool).lastReportedAt; !got.Equal(lastSeen) {
		t.Errorf("closed episode last_reported_at = %v, want %v", got, lastSeen)
	}
}

func TestCloseServer_ClosesAsAgencyRemoved(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, lastSeen)

	// A live removal closes the episode the way the startup pass does for a
	// server removed while Watchdog was down (#475).
	if !h.CloseServer(ctx, stopServer.ObaBaseURL) {
		t.Fatal("CloseServer reported a failure")
	}

	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != "agency_removed" {
		t.Errorf("close_reason = %v, want agency_removed", episode.closeReason)
	}
	if !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("stored last_reported_at = %v, want %v", episode.lastReportedAt, lastSeen)
	}
	if urls := h.TrackedServerURLs(); len(urls) != 0 {
		t.Errorf("removed server still tracked: %v", urls)
	}
}

func TestCloseServer_RetriesAfterFailedWrite(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	// The close write fails: the server stays tracked and the episode open,
	// so the next config update retries.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if h.CloseServer(canceled, stopServer.ObaBaseURL) {
		t.Fatal("CloseServer reported success although its write failed")
	}
	if urls := h.TrackedServerURLs(); len(urls) != 1 {
		t.Fatalf("tracked servers after a failed close = %v, want the removed server", urls)
	}
	// The close may have committed anyway, so memory must reload first.
	entry, _ := h.unmatched.lookup(utils.SanitizeServerURL(stopServer.ObaBaseURL))
	entry.mu.Lock()
	loaded := entry.loaded
	entry.mu.Unlock()
	if loaded {
		t.Error("entry still marked loaded after a failed close write")
	}
	if episode := onlyEpisode(t, pool); episode.closeReason != nil {
		t.Fatalf("close_reason = %q, want still open after the failed write", *episode.closeReason)
	}

	if !h.CloseServer(ctx, stopServer.ObaBaseURL) {
		t.Fatal("CloseServer retry reported a failure")
	}
	if episode := onlyEpisode(t, pool); episode.closeReason == nil || *episode.closeReason != "agency_removed" {
		t.Fatalf("close_reason = %v, want agency_removed after the retry", episode.closeReason)
	}
	if urls := h.TrackedServerURLs(); len(urls) != 0 {
		t.Errorf("removed server still tracked after the retry: %v", urls)
	}
}

func TestLastReported_SavedOnShutdown(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, lastSeen)

	h.Flush(ctx)

	if got := onlyEpisode(t, pool).lastReportedAt; !got.Equal(lastSeen) {
		t.Errorf("stored last_reported_at = %v, want %v", got, lastSeen)
	}
}

func TestRecordOBAMetrics_UnlistedAgencyClosesEpisodes(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	// "a" leaves agencyIDs: its responses are never complete again, so its
	// open episode closes against its last complete response, while the
	// incomplete response still opens nothing (#438).
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse(nil, map[string][]string{"a": {"2"}}), stopT0.Add(time.Minute))

	episode := onlyEpisode(t, pool)
	if episode.stopID != "1" {
		t.Fatalf("episode stop = %q, want 1: an incomplete response must not open episodes", episode.stopID)
	}
	if episode.closeReason == nil || *episode.closeReason != "agency_unlisted" {
		t.Fatalf("close_reason = %v, want agency_unlisted", episode.closeReason)
	}
	// The last complete response is the one that opened the episode.
	if episode.closedAt == nil || !episode.closedAt.Equal(stopT0) {
		t.Errorf("closed_at = %v, want the last complete response at %v", episode.closedAt, stopT0)
	}
	if memoryEpisode(t, h, "a", "1") != nil {
		t.Error("closed episode is still in memory")
	}
}

func TestRecordOBAMetrics_ServerModeOneResponse(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	response := stopsResponse([]string{"a", "b", "c"}, map[string][]string{"a": {"1"}, "b": {"2"}, "c": {"3"}})

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a", "b", "c"), response, stopT0)

	for table, want := range map[string]int{
		"onebusaway_metrics_response":        1,
		"onebusaway_metrics_response_agency": 3,
		"unmatched_stop_episode":             3,
	} {
		if got := count(t, pool, table); got != want {
			t.Errorf("%s has %d rows, want %d", table, got, want)
		}
	}
}

func TestRecordOBAMetrics_ServerModeUnlistedAgencyClosesEpisodes(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a", "b"), stopsResponse([]string{"a", "b"}, map[string][]string{"a": {"1"}}), stopT0)

	// OBA stops listing "a". Server-scoped collection records only the
	// agencies whose checks ran, so "a" never reaches RecordOBAMetrics
	// through the agencies argument; its open episode must still close
	// (#438).
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("b"), stopsResponse([]string{"b"}, map[string][]string{}), stopT0.Add(time.Minute))

	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != "agency_unlisted" {
		t.Fatalf("close_reason = %v, want agency_unlisted", episode.closeReason)
	}
	if memoryEpisode(t, h, "a", "1") != nil {
		t.Error("unlisted agency's closed episode is still in memory")
	}
}

func TestRecordOBAMetrics_ServerModeAllAgenciesUnlistedClose(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	// OBA lists no agency at all: server-scoped collection has no agency
	// whose checks ran, so the call carries none. The open episode must
	// still close (#438).
	h.RecordOBAMetrics(ctx, stopServer, nil, stopsResponse(nil, nil), stopT0.Add(time.Minute))

	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != "agency_unlisted" {
		t.Fatalf("close_reason = %v, want agency_unlisted", episode.closeReason)
	}
	if memoryEpisode(t, h, "a", "1") != nil {
		t.Error("closed episode is still in memory")
	}
}

func TestRecordOBAMetrics_NullCounts(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	response := stopsResponse([]string{"a", "b"}, map[string][]string{"a": {"1"}})

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a", "b"), response, stopT0)

	rows, err := pool.Query(ctx, `
		SELECT a.external_agency_id, ra.unmatched_stop_count, ra.unmatched_trip_count,
		       ra.matched_stop_count, ra.matched_trip_count
		FROM onebusaway_metrics_response_agency ra
		JOIN agency a ON a.agency_id = ra.agency_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var agencyID string
		var unmatchedStops, unmatchedTrips, matchedStops, matchedTrips *int32
		if err := rows.Scan(&agencyID, &unmatchedStops, &unmatchedTrips, &matchedStops, &matchedTrips); err != nil {
			t.Fatal(err)
		}
		if unmatchedTrips != nil || matchedStops != nil || matchedTrips != nil {
			t.Errorf("%s: absent counts are not null", agencyID)
		}
		switch agencyID {
		case "a":
			if unmatchedStops == nil || *unmatchedStops != 1 {
				t.Errorf("a: unmatched_stop_count = %v, want 1", unmatchedStops)
			}
		case "b":
			if unmatchedStops != nil {
				t.Errorf("b: unmatched_stop_count = %v, want null", *unmatchedStops)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestMetadata_Trigger1Reuse(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour), testStop("1", "Main St", nil))
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	quiet := stopsResponse([]string{"a"}, map[string][]string{})

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), quiet, stopT0.Add(time.Minute))
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), reported, stopT0.Add(2*time.Minute))

	if n := count(t, pool, "unmatched_stop_episode"); n != 2 {
		t.Fatalf("got %d episodes, want 2", n)
	}
	if n := count(t, pool, "stop_metadata_version"); n != 1 {
		t.Errorf("got %d metadata rows, want the first one reused", n)
	}
	if n := count(t, pool, "unmatched_stop_episode_metadata"); n != 2 {
		t.Errorf("got %d links, want 2", n)
	}
}

func TestMetadata_Trigger2OnlyWhenChanged(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	store := gtfs.NewStaticStore()
	withStaticVersion(t, h, pool, store, stopT0.Add(-time.Hour), testStop("1", "Main St", nil))
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	unchanged := withStaticVersion(t, h, pool, store, stopT0.Add(time.Hour), testStop("1", "Main St", nil))
	h.onStaticVersion(ctx, stopServer, unchanged)
	if n := count(t, pool, "stop_metadata_version"); n != 1 {
		t.Fatalf("unchanged facts wrote %d metadata rows, want 1", n)
	}

	renamed := withStaticVersion(t, h, pool, store, stopT0.Add(2*time.Hour), testStop("1", "Main Street", nil))
	h.onStaticVersion(ctx, stopServer, renamed)
	if n := count(t, pool, "stop_metadata_version"); n != 2 {
		t.Fatalf("changed facts left %d metadata rows, want 2", n)
	}
	if n := count(t, pool, "unmatched_stop_episode_metadata"); n != 2 {
		t.Errorf("got %d links, want 2", n)
	}
}

func TestCluster_Assignment(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	station := remoteGtfs.Stop{Id: "S1", Name: "Central Station", Type: 1, Latitude: floatPtr(47.6), Longitude: floatPtr(-122.3)}
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour), testStop("1", "Platform 1", &station))
	h.EnsureClusterScheme(ctx)

	// Stop 2 is not in the snapshot: a not-found row with no assignment.
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1", "2"}}), stopT0)

	var stationID, stationName *string
	if err := pool.QueryRow(ctx, `SELECT root_station_id, root_station_name FROM stop_cluster_assignment`).Scan(&stationID, &stationName); err != nil {
		t.Fatal(err)
	}
	if stationID == nil || *stationID != "S1" || stationName == nil || *stationName != "Central Station" {
		t.Errorf("root station = %v %v, want S1 Central Station", stationID, stationName)
	}
	for table, want := range map[string]int{
		"cluster_scheme":          1,
		"s2_cell":                 1,
		"stop_metadata_version":   2,
		"stop_cluster_assignment": 1,
	} {
		if got := count(t, pool, table); got != want {
			t.Errorf("%s has %d rows, want %d", table, got, want)
		}
	}
}

func TestCluster_NoStationNull(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour), testStop("1", "Main St", nil))

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	var stationID, stationName *string
	if err := pool.QueryRow(ctx, `SELECT root_station_id, root_station_name FROM stop_cluster_assignment`).Scan(&stationID, &stationName); err != nil {
		t.Fatal(err)
	}
	if stationID != nil || stationName != nil {
		t.Errorf("root station = %v %v, want null", stationID, stationName)
	}
}

// TestRecordOBAMetrics_ReloadsAfterCommitReportedAsFailed covers a write that
// commits in the database while the client sees an error: memory then lacks
// an episode the database has. The next open hits the one-open-episode index
// and fails; the poll after that must reload and recover.
func TestRecordOBAMetrics_ReloadsAfterCommitReportedAsFailed(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	// The commit succeeded but memory never learned of it.
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	delete(entry.open, stopKey("a", "1"))
	entry.mu.Unlock()

	// Plans an open the database already has: the write fails.
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0.Add(30*time.Second))
	if n := count(t, pool, "unmatched_stop_episode"); n != 1 {
		t.Fatalf("got %d episodes, want the original only", n)
	}

	// The next poll reloads from the database and sees the episode as open.
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, lastSeen)
	if memoryEpisode(t, h, "a", "1") == nil {
		t.Fatal("open episode not reloaded after the failed write")
	}

	// And recording works again: the omission closes it with the exact time.
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{}), stopT0.Add(2*time.Minute))
	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != "not_reported" {
		t.Fatalf("close_reason = %v, want not_reported", episode.closeReason)
	}
	if !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("last_reported_at = %v, want %v", episode.lastReportedAt, lastSeen)
	}
}

// TestRecordOBAMetrics_ReloadsAfterCloseReportedAsFailed is the close side:
// a close commits in the database while the client sees an error, so memory
// still holds the closed episode. The reload must drop it, so a later report
// of the stop opens a new episode.
func TestRecordOBAMetrics_ReloadsAfterCloseReportedAsFailed(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	key := stopKey("a", "1")
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)
	closed := memoryEpisode(t, h, "a", "1")

	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{}), stopT0.Add(time.Minute))

	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	entry.open[key] = closed
	entry.loaded = false
	entry.mu.Unlock()

	reopenedAt := stopT0.Add(2 * time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, reopenedAt)

	episodes := storedEpisodes(t, pool)
	if len(episodes) != 2 {
		t.Fatalf("got %d episodes, want the closed one and a new one: %+v", len(episodes), episodes)
	}
	if episodes[0].closeReason == nil {
		t.Error("first episode is open, want closed")
	}
	if episodes[1].closeReason != nil || !episodes[1].openedAt.Equal(reopenedAt) {
		t.Errorf("second episode = %+v, want open at %v", episodes[1], reopenedAt)
	}
	if got := memoryEpisode(t, h, "a", "1"); got == nil || got.episodeID == closed.episodeID {
		t.Error("memory still holds the closed episode")
	}
}

// TestRecordOBAMetrics_ReloadKeepsNewerLastReported covers a failed write
// after a quiet poll moved lastReportedAt past the saved value: the reload
// must keep the newer in-memory time, and the close must write it.
func TestRecordOBAMetrics_ReloadKeepsNewerLastReported(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)
	// A quiet poll: memory moves, the database keeps stopT0.
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0.Add(time.Minute))

	// Stop "2" makes the poll write; the write fails after stop "1" was
	// marked reported in memory.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	lastSeen := stopT0.Add(2 * time.Minute)
	h.RecordOBAMetrics(canceled, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1", "2"}}), lastSeen)
	if got := onlyEpisode(t, pool).lastReportedAt; !got.Equal(stopT0) {
		t.Fatalf("stored last_reported_at = %v before the reload, want %v", got, stopT0)
	}

	// The next poll reloads, replays the failed one, then closes both.
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{}), stopT0.Add(3*time.Minute))

	if got := episodeFor(t, pool, "2").openedAt; !got.Equal(lastSeen) {
		t.Errorf("stop 2 opened at %v, want the failed poll's time %v", got, lastSeen)
	}
	episode := episodeFor(t, pool, "1")
	if episode.closeReason == nil {
		t.Fatal("episode is open, want closed")
	}
	if !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("closed episode last_reported_at = %v, want %v", episode.lastReportedAt, lastSeen)
	}
}

// TestRecordOBAMetrics_ReloadIgnoresOtherEpisodeTime: when memory holds a
// closed episode under the same key as a different open episode in the
// database, the reload takes the open episode's time, not the closed one's.
func TestRecordOBAMetrics_ReloadIgnoresOtherEpisodeTime(t *testing.T) {
	h, _, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	quiet := stopsResponse([]string{"a"}, map[string][]string{})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)
	h.RecordOBAMetrics(ctx, stopServer, agencies, quiet, stopT0.Add(time.Minute))
	reopenedAt := stopT0.Add(2 * time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, reopenedAt)
	reopened := memoryEpisode(t, h, "a", "1")

	// Memory holds a stale copy of a different episode with a later time.
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	entry.open[stopKey("a", "1")] = &openEpisode{
		episodeID:      reopened.episodeID - 1,
		reportedID:     reopened.reportedID,
		agencyID:       reopened.agencyID,
		lastReportedAt: stopT0.Add(time.Hour),
	}
	entry.loaded = false
	entry.mu.Unlock()

	// A poll that still reports the stop reloads without closing anything.
	pollAt := stopT0.Add(3 * time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, pollAt)

	got := memoryEpisode(t, h, "a", "1")
	if got == nil || got.episodeID != reopened.episodeID {
		t.Fatalf("memory episode = %+v, want episode %d", got, reopened.episodeID)
	}
	if !got.lastReportedAt.Equal(pollAt) {
		t.Errorf("lastReportedAt = %v, want the still-reported poll time %v", got.lastReportedAt, pollAt)
	}
}

// failWriteAfterStillReported opens stop 1, reports it again so memory moves
// past the stored time, then fails a write. It returns the in-memory time.
func failWriteAfterStillReported(t *testing.T, h *HistoryService) time.Time {
	t.Helper()
	agencies := stopAgencies("a")
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	// Stop 2 makes the poll write; the write fails after stop 1 was marked
	// reported in memory.
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(canceled, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1", "2"}}), lastSeen)
	return lastSeen
}

func TestLastReported_FlushAfterFailedWrite(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	lastSeen := failWriteAfterStillReported(t, h)

	h.Flush(ctx)

	if got := episodeFor(t, pool, "2").openedAt; !got.Equal(lastSeen) {
		t.Errorf("stop 2 opened at %v, want the failed poll's time %v", got, lastSeen)
	}
	if got := episodeFor(t, pool, "1").lastReportedAt; !got.Equal(lastSeen) {
		t.Errorf("stored last_reported_at = %v, want %v", got, lastSeen)
	}
}

func TestLastReported_CloseServerAfterFailedWrite(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	lastSeen := failWriteAfterStillReported(t, h)

	if !h.CloseServer(ctx, stopServer.ObaBaseURL) {
		t.Fatal("CloseServer reported a failure")
	}

	if got := episodeFor(t, pool, "2").openedAt; !got.Equal(lastSeen) {
		t.Errorf("stop 2 opened at %v, want the failed poll's time %v", got, lastSeen)
	}
	episode := episodeFor(t, pool, "1")
	if !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("stored last_reported_at = %v, want %v", episode.lastReportedAt, lastSeen)
	}
	if episode.closeReason == nil || *episode.closeReason != "agency_removed" {
		t.Errorf("close_reason = %v, want agency_removed", episode.closeReason)
	}
}

func TestLastReported_FlushAfterFailedWriteLeavesClosedEpisode(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)
	stale := memoryEpisode(t, h, "a", "1")
	closedAt := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{}), closedAt)

	// A close that committed but was reported as failed: memory still holds
	// the episode, with a later time than the database.
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	entry.open[stopKey("a", "1")] = &openEpisode{
		episodeID:      stale.episodeID,
		reportedID:     stale.reportedID,
		agencyID:       stale.agencyID,
		lastReportedAt: stopT0.Add(time.Hour),
	}
	entry.loaded = false
	entry.mu.Unlock()

	h.Flush(ctx)

	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || !episode.lastReportedAt.Equal(stopT0) {
		t.Errorf("closed episode = %+v, want it unchanged (closed, last_reported_at %v)", episode, stopT0)
	}
}

func TestFlushAgencies_DropsOnlyRemovedAgency(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	// Two agency-mode entries share one base URL.
	agencyA, agencyB := stopAgency("a"), stopAgency("b")
	reportedA := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, agencyA, []models.ObaServer{agencyA}, reportedA, stopT0)
	h.RecordOBAMetrics(ctx, agencyB, []models.ObaServer{agencyB}, stopsResponse([]string{"b"}, map[string][]string{"b": {"2"}}), stopT0)
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, agencyA, []models.ObaServer{agencyA}, reportedA, lastSeen)

	// Entry "a" is removed; entry "b" stays.
	h.FlushAgencies(ctx, stopServer.ObaBaseURL, map[string]bool{"b": true})

	if memoryEpisode(t, h, "a", "1") != nil {
		t.Error("removed agency's episode is still in memory")
	}
	if memoryEpisode(t, h, "b", "2") == nil {
		t.Error("kept agency's episode was dropped")
	}
	var stored time.Time
	var closeReason *string
	if err := pool.QueryRow(ctx, `
		SELECT e.last_reported_at, e.close_reason
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id
		WHERE s.oba_stop_id = '1'`).Scan(&stored, &closeReason); err != nil {
		t.Fatal(err)
	}
	if !stored.Equal(lastSeen) {
		t.Errorf("removed agency's last_reported_at = %v, want %v saved", stored, lastSeen)
	}
	if closeReason == nil || *closeReason != "agency_removed" {
		t.Errorf("removed agency's close_reason = %v, want agency_removed", closeReason)
	}
	var keptReason *string
	if err := pool.QueryRow(ctx, `
		SELECT e.close_reason
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id
		WHERE s.oba_stop_id = '2'`).Scan(&keptReason); err != nil {
		t.Fatal(err)
	}
	if keptReason != nil {
		t.Errorf("kept agency's close_reason = %v, want still open", *keptReason)
	}

	// After a restart, the removed agency's episode stays out of memory: a
	// fresh service over the same database loads only open rows (#438).
	h2 := NewHistoryService(pool, discardLogger(), "test-build", nil)
	h2.RecordOBAMetrics(ctx, agencyB, []models.ObaServer{agencyB}, stopsResponse([]string{"b"}, map[string][]string{"b": {"2"}}), stopT0.Add(2*time.Minute))
	if memoryEpisode(t, h2, "a", "1") != nil {
		t.Error("removed agency's closed episode was reloaded after restart")
	}
	if memoryEpisode(t, h2, "b", "2") == nil {
		t.Error("kept agency's episode was not reloaded after restart")
	}
}

func TestFlushAgencies_RetriesCloseAfterFailedWrite(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	// The close write fails: the episode must stay in memory and open in the
	// database, so a later FlushAgencies can retry the close.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	h.FlushAgencies(canceled, stopServer.ObaBaseURL, map[string]bool{})

	if memoryEpisode(t, h, "a", "1") == nil {
		t.Fatal("episode dropped from memory although its close write failed")
	}
	if episode := onlyEpisode(t, pool); episode.closeReason != nil {
		t.Fatalf("close_reason = %q, want still open after the failed write", *episode.closeReason)
	}

	h.FlushAgencies(ctx, stopServer.ObaBaseURL, map[string]bool{})

	if memoryEpisode(t, h, "a", "1") != nil {
		t.Error("closed episode is still in memory after the retry")
	}
	if episode := onlyEpisode(t, pool); episode.closeReason == nil || *episode.closeReason != "agency_removed" {
		t.Fatalf("close_reason = %v, want agency_removed after the retry", episode.closeReason)
	}
}

func TestFlushAgencies_ClosesAtLastObservation(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	// A quiet poll still reports the stop: memory advances to lastSeen but
	// nothing is stored, so the agency's last stored complete response stays
	// at stopT0. The close must anchor at the last observation, so closed_at
	// does not precede last_reported_at.
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, lastSeen)

	h.FlushAgencies(ctx, stopServer.ObaBaseURL, map[string]bool{})

	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != "agency_removed" {
		t.Fatalf("close_reason = %v, want agency_removed", episode.closeReason)
	}
	if !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("last_reported_at = %v, want %v", episode.lastReportedAt, lastSeen)
	}
	if episode.closedAt == nil || !episode.closedAt.Equal(lastSeen) {
		t.Errorf("closed_at = %v, want the last complete observation at %v", episode.closedAt, lastSeen)
	}
}

func TestRecordOBAMetrics_UnlistedAgencyClosesAtLastObservation(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	// Same quiet-poll setup as TestFlushAgencies_ClosesAtLastObservation.
	lastSeen := stopT0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, lastSeen)

	// "a" leaves agencyIDs: its episode closes against the last complete
	// observation, which the quiet poll never stored.
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse(nil, nil), stopT0.Add(2*time.Minute))

	episode := onlyEpisode(t, pool)
	if episode.closeReason == nil || *episode.closeReason != "agency_unlisted" {
		t.Fatalf("close_reason = %v, want agency_unlisted", episode.closeReason)
	}
	if !episode.lastReportedAt.Equal(lastSeen) {
		t.Errorf("last_reported_at = %v, want %v", episode.lastReportedAt, lastSeen)
	}
	if episode.closedAt == nil || !episode.closedAt.Equal(lastSeen) {
		t.Errorf("closed_at = %v, want the last complete observation at %v", episode.closedAt, lastSeen)
	}
}

func TestReconcileConfiguredAgencies_ClosesRemovedBeforeFirstPoll(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencyA, agencyB := stopAgency("a"), stopAgency("b")
	h.RecordOBAMetrics(ctx, agencyA, []models.ObaServer{agencyA}, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)
	h.RecordOBAMetrics(ctx, agencyB, []models.ObaServer{agencyB}, stopsResponse([]string{"b"}, map[string][]string{"b": {"2"}}), stopT0)

	// A restart with "a" removed from the configuration: a fresh service with
	// empty memory reconciles from the database before any poll, the pass a
	// --config-file deployment would otherwise never run (#438).
	h2 := NewHistoryService(pool, discardLogger(), "test-build", nil)
	h2.ReconcileConfiguredAgencies(ctx, agencyB, map[string]bool{"b": true})

	reasonByStop := make(map[string]*string)
	for _, episode := range storedEpisodes(t, pool) {
		reasonByStop[episode.stopID] = episode.closeReason
	}
	if reason := reasonByStop["1"]; reason == nil || *reason != "agency_removed" {
		t.Errorf("removed agency's close_reason = %v, want agency_removed", reason)
	}
	if reason := reasonByStop["2"]; reason != nil {
		t.Errorf("kept agency's close_reason = %q, want still open", *reason)
	}
	if memoryEpisode(t, h2, "a", "1") != nil {
		t.Error("removed agency's closed episode is held in memory after reconciliation")
	}
	if memoryEpisode(t, h2, "b", "2") == nil {
		t.Error("kept agency's episode was not loaded by reconciliation")
	}
}

func TestFlushAgencies_Batching(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	agencies := stopAgencies("a")

	// Create unmatchedCloseBatchSize + 2 episodes (e.g. 52 stops) to cross a batch boundary.
	totalStops := unmatchedCloseBatchSize + 2
	stopIDs := make([]string, totalStops)
	for i := 0; i < totalStops; i++ {
		stopIDs[i] = fmt.Sprintf("stop-%03d", i)
	}

	reported := stopsResponse([]string{"a"}, map[string][]string{"a": stopIDs})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	if n := count(t, pool, "unmatched_stop_episode"); n != totalStops {
		t.Fatalf("opened %d episodes, want %d", n, totalStops)
	}

	counter.reset()

	// Agency "a" is removed.
	h.FlushAgencies(ctx, stopServer.ObaBaseURL, map[string]bool{})

	// 52 episodes with batch size 50 must commit across 2 separate transactions.
	if n := counter.count("GetLastCompleteResponseAgency"); n != 2 {
		t.Errorf("got %d closing batches, want 2", n)
	}

	// Verify all episodes leave memory.
	for _, stopID := range stopIDs {
		if memoryEpisode(t, h, "a", stopID) != nil {
			t.Errorf("episode for stop %s is still in memory", stopID)
		}
	}

	// Verify all episodes are closed in the database with agency_removed.
	episodes := storedEpisodes(t, pool)
	if len(episodes) != totalStops {
		t.Fatalf("got %d stored episodes, want %d", len(episodes), totalStops)
	}
	for _, ep := range episodes {
		if ep.closeReason == nil || *ep.closeReason != "agency_removed" {
			t.Errorf("episode %s closeReason = %v, want agency_removed", ep.stopID, ep.closeReason)
		}
	}
}

func TestFlushAgencies_ReloadsWhenNotLoaded(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	// Simulate an entry marked unloaded from a prior failure.
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	entry.loaded = false
	entry.mu.Unlock()

	// FlushAgencies should reload open episodes from the database and close them.
	h.FlushAgencies(ctx, stopServer.ObaBaseURL, map[string]bool{})

	if memoryEpisode(t, h, "a", "1") != nil {
		t.Error("episode is still in memory after flush")
	}
	if episode := onlyEpisode(t, pool); episode.closeReason == nil || *episode.closeReason != "agency_removed" {
		t.Fatalf("close_reason = %v, want agency_removed", episode.closeReason)
	}
}

func TestFlushAgencies_NoDepartures(t *testing.T) {
	h, _, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)

	// Keep agency "a", so departures slice is empty.
	h.FlushAgencies(ctx, stopServer.ObaBaseURL, map[string]bool{"a": true})

	if memoryEpisode(t, h, "a", "1") == nil {
		t.Error("kept episode was dropped from memory")
	}
}

func TestFlushAgencies_BatchingSharesClosingResponse(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	agencies := stopAgencies("a")

	totalStops := unmatchedCloseBatchSize + 2 // 52 stops across 2 batches
	stopIDs := make([]string, totalStops)
	for i := 0; i < totalStops; i++ {
		stopIDs[i] = fmt.Sprintf("stop-%03d", i)
	}

	reported := stopsResponse([]string{"a"}, map[string][]string{"a": stopIDs})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	if n := count(t, pool, "unmatched_stop_episode"); n != totalStops {
		t.Fatalf("opened %d episodes, want %d", n, totalStops)
	}

	// Advance last_reported_at on stop-051 (which falls into the second batch).
	newestTime := stopT0.Add(10 * time.Minute)
	lastStopKey := stopKey("a", "stop-051")
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	ep, ok := entry.open[lastStopKey]
	if !ok {
		entry.mu.Unlock()
		t.Fatal("stop-051 not found in open episodes")
	}
	ep.lastReportedAt = newestTime
	entry.mu.Unlock()

	counter.reset()

	// Agency "a" is removed.
	h.FlushAgencies(ctx, stopServer.ObaBaseURL, map[string]bool{})

	if n := counter.count("GetLastCompleteResponseAgency"); n != 2 {
		t.Errorf("got %d closing batches, want 2", n)
	}

	// Check closing responses for all 52 episodes.
	rows, err := pool.Query(ctx, `
		SELECT s.oba_stop_id, e.closing_response_agency_id, closing.observed_at
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id
		JOIN onebusaway_metrics_response_agency ca ON ca.response_agency_id = e.closing_response_agency_id
		JOIN onebusaway_metrics_response closing ON closing.response_id = ca.response_id
		ORDER BY s.oba_stop_id`)
	if err != nil {
		t.Fatalf("query closed episodes: %v", err)
	}
	defer rows.Close()

	var sharedClosingAgencyID *int64
	var countEpisodes int
	for rows.Next() {
		var stopID string
		var closingAgencyID int64
		var observedAt time.Time
		if err := rows.Scan(&stopID, &closingAgencyID, &observedAt); err != nil {
			t.Fatalf("scan episode: %v", err)
		}
		countEpisodes++
		if sharedClosingAgencyID == nil {
			sharedClosingAgencyID = &closingAgencyID
		} else if closingAgencyID != *sharedClosingAgencyID {
			t.Fatalf("stop %s closed against response_agency_id %d, want shared %d", stopID, closingAgencyID, *sharedClosingAgencyID)
		}
		if !observedAt.Equal(newestTime) {
			t.Fatalf("stop %s closed_at = %v, want newest %v", stopID, observedAt, newestTime)
		}
	}
	if countEpisodes != totalStops {
		t.Fatalf("got %d closed episodes, want %d", countEpisodes, totalStops)
	}

	if totalResponses := count(t, pool, "onebusaway_metrics_response"); totalResponses != 2 {
		t.Errorf("total responses = %d, want 2", totalResponses)
	}
}

func TestReconcileConfiguredAgencies_BatchingSharesClosingResponse(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	agencies := stopAgencies("a")

	totalStops := unmatchedCloseBatchSize + 2 // 52 stops
	stopIDs := make([]string, totalStops)
	for i := 0; i < totalStops; i++ {
		stopIDs[i] = fmt.Sprintf("stop-%03d", i)
	}

	reported := stopsResponse([]string{"a"}, map[string][]string{"a": stopIDs})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	// Advance last_reported_at on stop-051 in the database.
	newestTime := stopT0.Add(10 * time.Minute)
	_, err := pool.Exec(ctx, `
		UPDATE unmatched_stop_episode
		SET last_reported_at = $1
		WHERE reported_stop_id = (SELECT reported_stop_id FROM reported_stop WHERE oba_stop_id = 'stop-051')`,
		newestTime)
	if err != nil {
		t.Fatalf("update stop-051 last_reported_at: %v", err)
	}

	// Create a fresh HistoryService simulating startup (unloaded entry).
	hStartup := NewHistoryService(pool, discardLogger(), "test-build", nil)
	counter.reset()

	// Reconcile removing agency "a".
	if !hStartup.ReconcileConfiguredAgencies(ctx, stopServer, map[string]bool{}) {
		t.Fatal("ReconcileConfiguredAgencies failed")
	}

	// Verify all episodes share the same closing response at newestTime.
	rows, err := pool.Query(ctx, `
		SELECT s.oba_stop_id, e.closing_response_agency_id, closing.observed_at
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id
		JOIN onebusaway_metrics_response_agency ca ON ca.response_agency_id = e.closing_response_agency_id
		JOIN onebusaway_metrics_response closing ON closing.response_id = ca.response_id
		ORDER BY s.oba_stop_id`)
	if err != nil {
		t.Fatalf("query closed episodes: %v", err)
	}
	defer rows.Close()

	var sharedClosingAgencyID *int64
	var countEpisodes int
	for rows.Next() {
		var stopID string
		var closingAgencyID int64
		var observedAt time.Time
		if err := rows.Scan(&stopID, &closingAgencyID, &observedAt); err != nil {
			t.Fatalf("scan episode: %v", err)
		}
		countEpisodes++
		if sharedClosingAgencyID == nil {
			sharedClosingAgencyID = &closingAgencyID
		} else if closingAgencyID != *sharedClosingAgencyID {
			t.Fatalf("stop %s closed against response_agency_id %d, want shared %d", stopID, closingAgencyID, *sharedClosingAgencyID)
		}
		if !observedAt.Equal(newestTime) {
			t.Fatalf("stop %s closed_at = %v, want newest %v", stopID, observedAt, newestTime)
		}
	}
	if countEpisodes != totalStops {
		t.Fatalf("got %d closed episodes, want %d", countEpisodes, totalStops)
	}

	if totalResponses := count(t, pool, "onebusaway_metrics_response"); totalResponses != 2 {
		t.Errorf("total responses = %d, want 2", totalResponses)
	}
}

func TestRecordOBAMetrics_ReloadsCacheWhenSaveLastReportedMissesRows(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	ctx := context.Background()
	agencies := stopAgencies("1")

	t0 := stopT0
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"1"}, map[string][]string{"1": {"s1"}}), t0)

	// Simulate an ambiguous retention commit error: the row is gone from PostgreSQL
	// while the in-memory cache still holds it.
	if err := dbtest.Exec(pool, `DELETE FROM unmatched_stop_episode`); err != nil {
		t.Fatalf("delete episode: %v", err)
	}

	// Advance past lastReportedSaveInterval so SaveUnmatchedStopLastReported runs
	// and updates 0 rows (< len(others)), which must mark entry.loaded = false.
	t1 := t0.Add(lastReportedSaveInterval + time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"1"}, map[string][]string{"1": {"s1"}}), t1)

	entry := h.unmatched.forServer(stopServer.ObaBaseURL, stopServer)
	entry.mu.Lock()
	loaded := entry.loaded
	entry.mu.Unlock()
	if loaded {
		t.Fatal("entry.loaded = true after SaveUnmatchedStopLastReported updated 0 rows; want false")
	}

	// Next poll reloads from PostgreSQL and opens a fresh episode for s1.
	t2 := t1.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"1"}, map[string][]string{"1": {"s1"}}), t2)
	if got := count(t, pool, "unmatched_stop_episode"); got != 1 {
		t.Errorf("unmatched_stop_episode count after reload = %d, want 1", got)
	}
}

func TestRecordOBAMetrics_SaveWithoutTimeMovementKeepsCacheLoaded(t *testing.T) {
	h, _, _ := newCountedHistory(t)
	ctx := context.Background()
	agencies := stopAgencies("1")

	t0 := stopT0
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"1"}, map[string][]string{"1": {"s1"}}), t0)
	// Open a second stop at t0+1m so s1 is in `others` on the next save.
	t1 := t0.Add(time.Minute)
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"1"}, map[string][]string{"1": {"s1", "s2"}}), t1)

	// Flush saves all open episodes, then calling Flush again saves the same
	// episodes with no time movement.
	h.Flush(ctx)
	h.Flush(ctx)

	entry := h.unmatched.forServer(stopServer.ObaBaseURL, stopServer)
	entry.mu.Lock()
	loaded := entry.loaded
	entry.mu.Unlock()
	if !loaded {
		t.Fatal("entry.loaded = false after SaveUnmatchedStopLastReported with no time movement; want true")
	}
}

func TestRecordStaticVersion_BatchesLargeOpenEpisodeBacklog(t *testing.T) {
	h, pool, counter := newCountedHistory(t)
	const stopCount = unmatchedMetadataBatchSize + 10
	const tripCount = 5

	stopIDs := make([]string, 0, stopCount)
	staticStops := make([]remoteGtfs.Stop, 0, stopCount)
	for i := 1; i <= stopCount; i++ {
		id := fmt.Sprintf("s%02d", i)
		stopIDs = append(stopIDs, id)
		staticStops = append(staticStops, testStop(id, "Stop "+id, nil))
	}
	tripIDs := make([]string, 0, tripCount)
	trips := make(map[string]gtfs.TripInfo, tripCount)
	for i := 1; i <= tripCount; i++ {
		id := fmt.Sprintf("t%02d", i)
		tripIDs = append(tripIDs, id)
		trips[id] = gtfs.TripInfo{RouteID: "r1", ServiceID: "svc", BlockID: "blk"}
	}

	response := stopsResponse([]string{"a"}, map[string][]string{"a": stopIDs})
	response.Data.Entry.RealtimeTripIDsUnmatched = map[string][]string{"a": tripIDs}
	response.Data.Entry.RealtimeTripCountsUnmatched = map[string]int{"a": len(tripIDs)}
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), response, stopT0)

	store := gtfs.NewStaticStore()
	v1 := withStaticVersion(t, h, pool, store, stopT0.Add(time.Minute), staticStops...)
	withTrips(h, agencyATrips(trips))
	counter.reset()

	h.recordMetadataForVersion(ctx, stopServer, v1)

	if got := counter.count("begin"); got != 2 {
		t.Errorf("begin count = %d, want 2 batches for %d episodes", got, stopCount+tripCount)
	}
	if got := counter.count("INSERT INTO cluster_scheme"); got != 2 {
		t.Errorf("cluster_scheme inserts = %d, want 1 per batch tx", got)
	}
	if got := count(t, pool, "unmatched_stop_episode_metadata"); got != stopCount {
		t.Errorf("unmatched_stop_episode_metadata rows = %d, want %d", got, stopCount)
	}
	if got := count(t, pool, "unmatched_trip_episode_metadata"); got != tripCount {
		t.Errorf("unmatched_trip_episode_metadata rows = %d, want %d", got, tripCount)
	}
	if got := count(t, pool, "stop_cluster_assignment"); got != stopCount {
		t.Errorf("stop_cluster_assignment rows = %d, want %d", got, stopCount)
	}

	// Changing the stored snapshot without updating the recorded version's
	// snapshot pointer makes every lookup mismatch and skips opening a tx.
	store.Set(models.ServerKey(stopServer.ObaBaseURL, "a"), &models.StaticData{})
	counter.reset()
	h.recordMetadataForVersion(ctx, stopServer, v1)
	if got := counter.count("begin"); got != 0 {
		t.Errorf("begin count after snapshot mismatch = %d, want 0", got)
	}
}

// cancelingBeginner cancels the caller's context just before beginning the
// transaction, as a shutdown landing during a trigger 2 batch does.
type cancelingBeginner struct {
	cancel context.CancelFunc
	db     txBeginner
}

func (b cancelingBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	b.cancel()
	return b.db.Begin(ctx)
}

// pendingTriggerTwo returns a history with an open episode and a newer
// recorded version, so trigger 2 has a metadata row to write.
func pendingTriggerTwo(t *testing.T) (*HistoryService, *pgxpool.Pool, int64) {
	t.Helper()
	h, pool, _ := newCountedHistory(t)
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"s1"}}), stopT0)
	version := withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(time.Minute), testStop("s1", "Stop s1", nil))
	return h, pool, version
}

func TestTriggerTwo_ShutdownDuringWriteIsNotReported(t *testing.T) {
	h, pool, version := pendingTriggerTwo(t)
	rec := report.CaptureSentry(t)
	tags := publicationTags(stopServer)
	before := failureCount(t, unmatchedMetadataStep, tags)
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	h.recordMetadataWithDB(cancelCtx, cancelingBeginner{cancel: cancel, db: pool}, stopServer, version)

	if events := rec.Events(); len(events) != 0 {
		t.Errorf("Sentry events = %d, want none for a canceled context", len(events))
	}
	if got := failureCount(t, unmatchedMetadataStep, tags) - before; got != 0 {
		t.Errorf("write failures counted = %v, want 0", got)
	}
}

func TestTriggerTwo_WriteFailureWithLiveContextIsReported(t *testing.T) {
	h, _, version := pendingTriggerTwo(t)
	rec := report.CaptureSentry(t)
	tags := publicationTags(stopServer)
	before := failureCount(t, unmatchedMetadataStep, tags)

	h.recordMetadataWithDB(ctx, failingBeginner{}, stopServer, version)

	events := rec.Events()
	if len(events) != 1 {
		t.Fatalf("Sentry events = %d, want 1", len(events))
	}
	if got := events[0].Tags["server_name"]; got != stopServer.ServerName {
		t.Errorf("server_name tag = %q, want %q", got, stopServer.ServerName)
	}
	if got := failureCount(t, unmatchedMetadataStep, tags) - before; got != 1 {
		t.Errorf("write failures counted = %v, want 1", got)
	}
}

func TestLoadOpenEpisodes_CanceledContextIsNotReported(t *testing.T) {
	h, _, _ := newCountedHistory(t)
	rec := report.CaptureSentry(t)
	tags := publicationTags(stopServer)
	before := failureCount(t, unmatchedLoadStep, tags)
	baseURL := utils.SanitizeServerURL(stopServer.ObaBaseURL)
	entry := h.unmatched.forServer(baseURL, stopServer)
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if h.loadOpenEpisodes(canceled, stopServer, baseURL, entry, stopT0) {
		t.Fatal("load succeeded with a canceled context")
	}

	if events := rec.Events(); len(events) != 0 {
		t.Errorf("Sentry events = %d, want none for a canceled context", len(events))
	}
	if got := failureCount(t, unmatchedLoadStep, tags) - before; got != 0 {
		t.Errorf("load failures counted = %v, want 0", got)
	}
}

func TestLoadOpenEpisodes_ExpiredDeadlineIsReported(t *testing.T) {
	h, _, _ := newCountedHistory(t)
	rec := report.CaptureSentry(t)
	tags := publicationTags(stopServer)
	before := failureCount(t, unmatchedLoadStep, tags)
	baseURL := utils.SanitizeServerURL(stopServer.ObaBaseURL)
	entry := h.unmatched.forServer(baseURL, stopServer)
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if h.loadOpenEpisodes(expired, stopServer, baseURL, entry, stopT0) {
		t.Fatal("load succeeded with an expired deadline")
	}

	if events := rec.Events(); len(events) != 1 {
		t.Errorf("Sentry events = %d, want 1 for an expired deadline", len(events))
	}
	if got := failureCount(t, unmatchedLoadStep, tags) - before; got != 1 {
		t.Errorf("load failures counted = %v, want 1", got)
	}
}

func TestRootStationName_CycleGuard(t *testing.T) {
	a := remoteGtfs.Stop{Id: "a", Name: "A"}
	b := remoteGtfs.Stop{Id: "b", Name: "B", Parent: &a}
	a.Parent = &b
	if got := rootStationName(a, "missing-station"); got != nil {
		t.Fatalf("rootStationName on cycle = %v, want nil", *got)
	}
}

func TestRecordOBAMetrics_ClustersStationPlatformAndBoardingArea(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	station := remoteGtfs.Stop{Id: "S1", Name: "Central Station", Type: remoteGtfs.StopType_Station}
	platform := remoteGtfs.Stop{
		Id:        "P1",
		Name:      "Platform 1",
		Type:      remoteGtfs.StopType_Platform,
		Latitude:  floatPtr(47.6),
		Longitude: floatPtr(-122.3),
		Parent:    &station,
	}
	boarding := remoteGtfs.Stop{
		Id:        "B1",
		Name:      "Boarding Area 1",
		Type:      remoteGtfs.StopType_BoardingArea,
		Latitude:  floatPtr(47.6),
		Longitude: floatPtr(-122.3),
		Parent:    &platform,
	}
	withStaticVersion(t, h, pool, gtfs.NewStaticStore(), stopT0.Add(-time.Hour), station, platform, boarding)

	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"P1", "B1"}}), stopT0)

	if got := count(t, pool, "stop_cluster_assignment"); got != 2 {
		t.Fatalf("stop_cluster_assignment rows = %d, want 2 (platform + boarding area)", got)
	}
	rows, err := pool.Query(ctx, `SELECT root_station_id, root_station_name FROM stop_cluster_assignment`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var stationID, stationName *string
		if err := rows.Scan(&stationID, &stationName); err != nil {
			t.Fatal(err)
		}
		if stationID == nil || *stationID != "S1" || stationName == nil || *stationName != "Central Station" {
			t.Errorf("root station = (%v, %v), want (S1, Central Station)", stationID, stationName)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// Shutdown stops trigger 2 on the publication path, not the version write.
func TestStaticVersionObserver_Shutdown(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	// With no static version yet, only trigger 2 can write this metadata.
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), stopT0)
	store := gtfs.NewStaticStore()
	store.Set(models.ServerKey(stopServer.ObaBaseURL, "a"), &models.StaticData{Stops: []remoteGtfs.Stop{testStop("1", "Main St", nil)}})
	h.SetStaticStore(store)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	h.SetShutdownContext(canceled)

	h.StaticVersionObserver()(gtfs.StaticVersionPublication{
		Server:      stopServer,
		PublishedAt: stopT0.Add(time.Hour),
		Feeds:       []gtfs.StaticFeedContent{{URL: testFeedURL, ContentSHA256: hashOf("feed")}},
		Agencies:    []gtfs.StaticPublishedAgency{{AgencyID: "a", AgencyName: "Agency a"}},
	})

	if _, ok := h.CurrentStaticVersion(stopServer.ServerKey()); !ok {
		t.Error("static version was not recorded")
	}
	if n := count(t, pool, "stop_metadata_version"); n != 0 {
		t.Errorf("got %d metadata rows, want 0", n)
	}
}
