package history

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// queuedPoll is a poll for the compaction tests: agency "a" of stopServer
// reporting stops.
func queuedPoll(at time.Duration, stops ...string) pendingPoll {
	return newPendingPoll(stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{"a": stops}), stopT0.Add(at))
}

func queuedTimes(entry *serverEpisodes) []time.Duration {
	times := make([]time.Duration, len(entry.pending))
	for i, poll := range entry.pending {
		times[i] = poll.observedAt.Sub(stopT0)
	}
	return times
}

// repeatedTimes returns the repeat time of each queued poll that has one.
func repeatedTimes(entry *serverEpisodes) []time.Duration {
	var times []time.Duration
	for _, poll := range entry.pending {
		if !poll.repeatedAt.IsZero() {
			times = append(times, poll.repeatedAt.Sub(stopT0))
		}
	}
	return times
}

func equalDurations(a, b []time.Duration) bool {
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

// TestEnqueuePoll_StoresRepeatOnce: a poll that reports the same IDs as the
// one before it only moves that poll's repeat time, so the queue grows with
// changes, not with the length of an outage.
func TestEnqueuePoll_StoresRepeatOnce(t *testing.T) {
	h := &HistoryService{logger: discardLogger()}
	entry := &serverEpisodes{}
	h.enqueuePoll(entry, queuedPoll(0, "1"))
	h.enqueuePoll(entry, queuedPoll(time.Minute, "1"))
	h.enqueuePoll(entry, queuedPoll(2*time.Minute, "1"))
	h.enqueuePoll(entry, queuedPoll(3*time.Minute, "1", "2"))
	h.enqueuePoll(entry, queuedPoll(4*time.Minute, "2", "1"))
	h.enqueuePoll(entry, queuedPoll(5*time.Minute, "2", "1"))

	// 0: first, repeated until 2m; 3m: the change, repeated until 5m. The
	// order of IDs in a response is not a change.
	want := []time.Duration{0, 3 * time.Minute}
	if got := queuedTimes(entry); !equalDurations(got, want) {
		t.Fatalf("queued polls at %v, want %v", got, want)
	}
	wantRepeated := []time.Duration{2 * time.Minute, 5 * time.Minute}
	if got := repeatedTimes(entry); !equalDurations(got, wantRepeated) {
		t.Errorf("polls repeated until %v, want %v", got, wantRepeated)
	}
}

// TestEnqueuePoll_KeepsOnlyWhatReplayReads: a queued poll drops the parts of
// the response that recording it never reads, including other agencies.
func TestEnqueuePoll_KeepsOnlyWhatReplayReads(t *testing.T) {
	h := &HistoryService{logger: discardLogger()}
	entry := &serverEpisodes{}
	response := stopsResponse([]string{"a", "b"}, map[string][]string{"a": {"1"}, "b": {"2"}})
	response.Code, response.Text = 200, "OK"
	response.Data.Entry.ScheduledTripsCount = map[string]int{"a": 3}
	response.Data.Entry.StopIDsMatchedCount = map[string]int{"a": 4, "b": 5}
	h.enqueuePoll(entry, newPendingPoll(stopServer, stopAgencies("a"), response, stopT0))

	want := stopsResponse([]string{"a", "b"}, map[string][]string{"a": {"1"}})
	want.Data.Entry.StopIDsMatchedCount = map[string]int{"a": 4}
	want.Data.Entry.RealtimeTripIDsUnmatched = map[string][]string{}
	want.Data.Entry.RealtimeTripCountsUnmatched = map[string]int{}
	want.Data.Entry.RealtimeTripCountsMatched = map[string]int{}
	if got := entry.pending[0].response; !reflect.DeepEqual(got, want) {
		t.Errorf("queued response = %+v, want %+v", got, want)
	}
}

// TestEnqueuePoll_ComparesPerEntry: agency-mode entries of one base URL share
// a queue, so a poll is compared with the previous poll of its own entry.
func TestEnqueuePoll_ComparesPerEntry(t *testing.T) {
	h := &HistoryService{logger: discardLogger()}
	entry := &serverEpisodes{}
	poll := func(agencyID string, at time.Duration) pendingPoll {
		server := stopAgency(agencyID)
		return newPendingPoll(server, []models.ObaServer{server}, stopsResponse([]string{agencyID}, map[string][]string{agencyID: {"1"}}), stopT0.Add(at))
	}
	for i := 0; i < 5; i++ {
		h.enqueuePoll(entry, poll("a", time.Duration(2*i)*time.Minute))
		h.enqueuePoll(entry, poll("b", time.Duration(2*i+1)*time.Minute))
	}
	want := []time.Duration{0, time.Minute}
	if got := queuedTimes(entry); !equalDurations(got, want) {
		t.Fatalf("queued polls at %v, want %v", got, want)
	}
	wantRepeated := []time.Duration{8 * time.Minute, 9 * time.Minute}
	if got := repeatedTimes(entry); !equalDurations(got, wantRepeated) {
		t.Errorf("polls repeated until %v, want %v", got, wantRepeated)
	}
}

// TestEnqueuePoll_ServerPollBetweenBreaksRepeat: a server-scoped poll in
// between touches every agency's episodes, so the agency-mode poll after it
// is not a repeat, and the same holds the other way round.
func TestEnqueuePoll_ServerPollBetweenBreaksRepeat(t *testing.T) {
	h := &HistoryService{logger: discardLogger()}
	entry := &serverEpisodes{}
	agency := stopAgency("b")
	agencyPoll := func(at time.Duration) pendingPoll {
		return newPendingPoll(agency, []models.ObaServer{agency}, stopsResponse([]string{"b"}, map[string][]string{"b": {"1"}}), stopT0.Add(at))
	}
	serverPoll := func(at time.Duration) pendingPoll {
		return newPendingPoll(stopServer, stopAgencies("a"), stopsResponse([]string{"a"}, map[string][]string{}), stopT0.Add(at))
	}
	for i := 0; i < 3; i++ {
		h.enqueuePoll(entry, serverPoll(time.Duration(2*i)*time.Minute))
		h.enqueuePoll(entry, agencyPoll(time.Duration(2*i+1)*time.Minute))
	}
	for i, poll := range entry.pending {
		if !poll.repeatedAt.IsZero() {
			t.Errorf("poll %d at %v marked as a repeat across a poll of the other scope", i, poll.observedAt.Sub(stopT0))
		}
	}
	if len(entry.pending) != 6 {
		t.Fatalf("queue holds %d polls, want all 6", len(entry.pending))
	}
}

// TestRecordOBAMetrics_MixedScopesReplayKeepsEpisodes: a server-scoped entry
// that doesn't list agency b and an agency-mode entry for b share one base
// URL. Each server poll closes the episode the agency poll before it opened,
// so replaying the outage must store two episodes, as recording every poll
// in order would, not one episode across both.
func TestRecordOBAMetrics_MixedScopesReplayKeepsEpisodes(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agency := stopAgency("b")
	agencyPoll := stopsResponse([]string{"b"}, map[string][]string{"b": {"1"}})
	serverPoll := stopsResponse([]string{"a"}, map[string][]string{})
	down, cancel := context.WithCancel(ctx)
	cancel()

	at := func(minutes int) time.Time { return stopT0.Add(time.Duration(minutes) * time.Minute) }
	h.RecordOBAMetrics(down, stopServer, stopAgencies("a"), serverPoll, at(0))
	h.RecordOBAMetrics(down, agency, []models.ObaServer{agency}, agencyPoll, at(1))
	h.RecordOBAMetrics(down, stopServer, stopAgencies("a"), serverPoll, at(2))
	h.RecordOBAMetrics(down, agency, []models.ObaServer{agency}, agencyPoll, at(3))
	h.RecordOBAMetrics(down, stopServer, stopAgencies("a"), serverPoll, at(4))
	h.RecordOBAMetrics(ctx, stopServer, stopAgencies("a"), serverPoll, at(5))

	episodes := storedEpisodes(t, pool)
	if len(episodes) != 2 {
		t.Fatalf("got %d episodes, want 2, one per agency poll: %+v", len(episodes), episodes)
	}
	for i, episode := range episodes {
		opened := at(2*i + 1)
		if !episode.openedAt.Equal(opened) {
			t.Errorf("episode %d opened at %v, want %v", i, episode.openedAt, opened)
		}
		if episode.closeReason == nil || *episode.closeReason != "agency_unlisted" {
			t.Errorf("episode %d close_reason = %v, want agency_unlisted", i, episode.closeReason)
		}
	}
}

// TestEnqueuePoll_DropsOldestWhenFull: past the bound the oldest poll is
// dropped and counted.
func TestEnqueuePoll_DropsOldestWhenFull(t *testing.T) {
	h := &HistoryService{logger: discardLogger()}
	entry := &serverEpisodes{}
	tags := publicationTags(stopServer)
	counter := metrics.InvestigationHistoryWriteFailures.WithLabelValues(unmatchedPollDroppedStep, tags.serverName, tags.serverURL)
	before := testutil.ToFloat64(counter)

	for i := 0; i <= maxPendingPolls+1; i++ {
		h.enqueuePoll(entry, queuedPoll(time.Duration(i)*time.Minute, fmt.Sprint(i)))
	}

	if len(entry.pending) != maxPendingPolls {
		t.Fatalf("queue holds %d polls, want %d", len(entry.pending), maxPendingPolls)
	}
	if first := entry.pending[0].observedAt.Sub(stopT0); first != 2*time.Minute {
		t.Errorf("oldest queued poll at %v, want 2m after the two oldest were dropped", first)
	}
	if got := testutil.ToFloat64(counter) - before; got != 2 {
		t.Errorf("counted %v dropped polls, want 2", got)
	}
}

// TestRecordOBAMetrics_OutageLeavesNoGap: an ID that appears and disappears
// while the database is unreachable is recorded with the times of the polls
// that saw it once the database is back.
func TestRecordOBAMetrics_OutageLeavesNoGap(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	quiet := stopsResponse([]string{"a"}, map[string][]string{})
	down, cancel := context.WithCancel(ctx)
	cancel()

	h.RecordOBAMetrics(ctx, stopServer, agencies, quiet, stopT0)
	for i := 1; i <= 5; i++ {
		h.RecordOBAMetrics(down, stopServer, agencies, reported, stopT0.Add(time.Duration(i)*time.Minute))
	}
	for i := 6; i <= 8; i++ {
		h.RecordOBAMetrics(down, stopServer, agencies, quiet, stopT0.Add(time.Duration(i)*time.Minute))
	}
	if n := count(t, pool, "unmatched_stop_episode"); n != 0 {
		t.Fatalf("got %d episodes during the outage, want 0", n)
	}
	h.RecordOBAMetrics(ctx, stopServer, agencies, quiet, stopT0.Add(9*time.Minute))

	episode := onlyEpisode(t, pool)
	if !episode.openedAt.Equal(stopT0.Add(time.Minute)) {
		t.Errorf("opened at %v, want the first poll that reported it", episode.openedAt)
	}
	if episode.closedAt == nil || !episode.closedAt.Equal(stopT0.Add(6*time.Minute)) {
		t.Errorf("closed at %v, want the first poll that omitted it", episode.closedAt)
	}
	if !episode.lastReportedAt.Equal(stopT0.Add(5 * time.Minute)) {
		t.Errorf("last_reported_at = %v, want the last poll that reported it", episode.lastReportedAt)
	}
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	if len(entry.pending) != 0 {
		t.Errorf("%d polls still pending after the database came back", len(entry.pending))
	}
}

// TestRecordOBAMetrics_ReplayOfCommittedPollWritesNothing: a poll whose
// commit reached the database although the client saw an error is replayed
// against the reloaded episodes and writes nothing.
func TestRecordOBAMetrics_ReplayOfCommittedPollWritesNothing(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	// The write committed, but the client was told it failed.
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	entry.loaded = false
	entry.pending = []pendingPoll{newPendingPoll(stopServer, agencies, reported, stopT0)}
	entry.mu.Unlock()

	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0.Add(time.Minute))

	if episode := onlyEpisode(t, pool); !episode.openedAt.Equal(stopT0) {
		t.Errorf("opened at %v, want %v", episode.openedAt, stopT0)
	}
	if n := count(t, pool, "onebusaway_metrics_response"); n != 1 {
		t.Errorf("got %d responses, want the original only", n)
	}
}

// TestRecordOBAMetrics_RejectedWriteNotQueued: a write the database refuses
// would fail the same way every time, so it is not queued; the next poll
// reloads and records the difference, as before #590.
func TestRecordOBAMetrics_RejectedWriteNotQueued(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)

	// Memory forgets the episode, so the next poll plans an open the
	// database refuses with a unique violation.
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	delete(entry.open, stopKey("a", "1"))
	entry.mu.Unlock()
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0.Add(time.Minute))

	entry.mu.Lock()
	pending, loaded := len(entry.pending), entry.loaded
	entry.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d polls queued after a rejected write, want 0", pending)
	}
	if loaded {
		t.Fatal("entry still loaded after a failed write")
	}
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0.Add(2*time.Minute))
	if n := count(t, pool, "unmatched_stop_episode"); n != 1 {
		t.Errorf("got %d episodes, want the original only", n)
	}
}

// TestLastReported_FailedSaveRetriedNextPoll: a failed 10-minute save is
// retried by the next poll instead of waiting for another interval.
func TestLastReported_FailedSaveRetriedNextPoll(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	down, cancel := context.WithCancel(ctx)
	cancel()

	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0)
	saveAt := stopT0.Add(lastReportedSaveInterval)
	h.RecordOBAMetrics(down, stopServer, agencies, reported, saveAt)
	if got := onlyEpisode(t, pool).lastReportedAt; !got.Equal(stopT0) {
		t.Fatalf("stored last_reported_at = %v after the failed save, want %v", got, stopT0)
	}

	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, saveAt.Add(30*time.Second))
	if got := onlyEpisode(t, pool).lastReportedAt; !got.Equal(saveAt) {
		t.Errorf("stored last_reported_at = %v, want the failed save's %v", got, saveAt)
	}
}

// TestStaticVersion_FailedWriteRetried: a static version whose write failed
// is recorded by RetryStaticVersion and becomes current.
func TestStaticVersion_FailedWriteRetried(t *testing.T) {
	pool := newMigratedPool(t)
	h := NewHistoryService(pool, discardLogger(), "test-build", nil)
	down, cancel := context.WithCancel(ctx)
	cancel()

	h.recordStaticVersion(down, testPublication("feed-v1", time.Now().UTC()))
	if _, ok := h.CurrentStaticVersion(testServer.ServerKey()); ok {
		t.Fatal("a version is current after a failed write")
	}

	h.RetryStaticVersion(ctx, testServer)
	if got := count(t, pool, "gtfs_static_version"); got != 1 {
		t.Fatalf("gtfs_static_version has %d rows after the retry, want 1", got)
	}
	if _, ok := h.CurrentStaticVersion(testServer.ServerKey()); !ok {
		t.Fatal("no current version after the retry")
	}
	if _, ok := h.pendingStatic.get(testServer.ServerKey()); ok {
		t.Error("publication still pending after it committed")
	}
}

// TestStaticVersion_NewerPublicationReplacesPending: a newer publication
// that commits makes the older failed one moot.
func TestStaticVersion_NewerPublicationReplacesPending(t *testing.T) {
	pool := newMigratedPool(t)
	h := NewHistoryService(pool, discardLogger(), "test-build", nil)
	down, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Now().UTC()

	h.recordStaticVersion(down, testPublication("feed-v1", now))
	h.StaticVersionObserver()(testPublication("feed-v2", now.Add(time.Minute)))
	current, ok := h.CurrentStaticVersion(testServer.ServerKey())
	if !ok {
		t.Fatal("no current version")
	}

	h.RetryStaticVersion(ctx, testServer)
	if got := count(t, pool, "gtfs_static_version"); got != 1 {
		t.Fatalf("gtfs_static_version has %d rows, want the newer version only", got)
	}
	if after, _ := h.CurrentStaticVersion(testServer.ServerKey()); after != current {
		t.Errorf("current version changed from %d to %d after the retry", current, after)
	}
}

// TestStaticVersion_RejectedWriteNotRetried: a publication the database
// refuses would fail on every tick, so it is not kept.
func TestStaticVersion_RejectedWriteNotRetried(t *testing.T) {
	pool := newMigratedPool(t)
	h := NewHistoryService(pool, discardLogger(), "test-build", nil)
	// A latitude outside [-90, 90] fails the schema's CHECK constraint.
	failing := testPublication("feed-v1", time.Now().UTC())
	failing.BoundingBoxes[models.ServerKey(testServer.ObaBaseURL, "1")] = geo.BoundingBox{MinLat: 0, MaxLat: 123.4, MinLon: 0, MaxLon: 1}
	h.StaticVersionObserver()(failing)

	if _, ok := h.pendingStatic.get(testServer.ServerKey()); ok {
		t.Fatal("rejected publication kept for retry")
	}
}

// TestRecordOBAMetrics_TimedOutPollDroppedAfterLimit: a poll whose write
// times out on every attempt is dropped after maxPollTimeouts attempts, so
// the polls behind it drain instead of waiting for good. The reload before
// the next poll then records the change with that poll's time, as before
// #590.
func TestRecordOBAMetrics_TimedOutPollDroppedAfterLimit(t *testing.T) {
	h, pool, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	reported := stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}})
	quiet := stopsResponse([]string{"a"}, map[string][]string{})
	stuck := stopT0.Add(time.Minute)
	h.failPollWrite = func(observedAt time.Time) error {
		if observedAt.Equal(stuck) {
			return fmt.Errorf("insert: %w", context.DeadlineExceeded)
		}
		return nil
	}
	tags := publicationTags(stopServer)
	dropped := metrics.InvestigationHistoryWriteFailures.WithLabelValues(unmatchedPollDroppedStep, tags.serverName, tags.serverURL)
	before := testutil.ToFloat64(dropped)

	h.RecordOBAMetrics(ctx, stopServer, agencies, quiet, stopT0)
	for i := 1; i <= maxPollTimeouts; i++ {
		h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0.Add(time.Duration(i)*time.Minute))
	}
	h.RecordOBAMetrics(ctx, stopServer, agencies, reported, stopT0.Add(time.Duration(maxPollTimeouts+1)*time.Minute))

	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	entry.mu.Lock()
	pending := len(entry.pending)
	entry.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d polls still pending, want the queue drained", pending)
	}
	if got := testutil.ToFloat64(dropped) - before; got != 1 {
		t.Errorf("counted %v dropped polls, want 1", got)
	}
	// The stuck poll's newest repeat outlives it, so it records the open with
	// its own time: the last poll before the drop.
	want := stopT0.Add(time.Duration(maxPollTimeouts) * time.Minute)
	if episode := onlyEpisode(t, pool); !episode.openedAt.Equal(want) {
		t.Errorf("opened at %v, want %v", episode.openedAt, want)
	}
}

// TestRecordOBAMetrics_TimeoutCountedOnlyWithFullBudget: a poll that times
// out after earlier polls in the same replay used part of its time is not
// charged for it, and a database that cannot be reached is never counted as
// a timeout.
func TestRecordOBAMetrics_TimeoutCountedOnlyWithFullBudget(t *testing.T) {
	h, _, _ := newCountedHistory(t)
	agencies := stopAgencies("a")
	first := stopT0.Add(time.Minute)
	second := stopT0.Add(2 * time.Minute)
	unreachable := true
	h.failPollWrite = func(observedAt time.Time) error {
		switch {
		case observedAt.Equal(first) && unreachable:
			return &net.OpError{Op: "dial", Err: errors.New("connection refused")}
		case observedAt.Equal(second):
			return context.DeadlineExceeded
		}
		return nil
	}
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	head := func() pendingPoll {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		if len(entry.pending) == 0 {
			t.Fatal("queue is empty")
		}
		return entry.pending[0]
	}

	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{}), stopT0)
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), first)
	for i := 0; i < maxPollTimeouts+1; i++ {
		h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"1"}}), first)
	}
	if poll := head(); !poll.observedAt.Equal(first) || poll.timeouts != 0 {
		t.Fatalf("head poll at %v with %d timeouts, want the unreachable poll with none", poll.observedAt, poll.timeouts)
	}

	// The database is back: the first poll commits, then the second, which
	// is not the head of this replay, times out.
	unreachable = false
	h.RecordOBAMetrics(ctx, stopServer, agencies, stopsResponse([]string{"a"}, map[string][]string{"a": {"2"}}), second)
	if poll := head(); !poll.observedAt.Equal(second) || poll.timeouts != 0 {
		t.Fatalf("head poll at %v with %d timeouts, want the second poll with none", poll.observedAt, poll.timeouts)
	}
}

func TestTimeoutWriteError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"deadline", fmt.Errorf("insert: %w", context.DeadlineExceeded), true},
		{"statement timeout", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "57014"}), true},
		{"begin statement timeout", &beginTxError{err: &pgconn.PgError{Code: "57014"}}, true},
		{"admin shutdown", &pgconn.PgError{Code: "57P01"}, false},
		{"begin deadline", &beginTxError{err: context.DeadlineExceeded}, false},
		{"canceled", context.Canceled, false},
		{"connect error", &pgconn.ConnectError{}, false},
		{"connection refused", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := timeoutWriteError(tt.err); got != tt.want {
				t.Errorf("timeoutWriteError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestPendingStatic_NewerCommitSupersedesRetry: a retry of an older
// publication that fails after a newer one committed is not kept again.
func TestPendingStatic_NewerCommitSupersedesRetry(t *testing.T) {
	p := newPendingStatic()
	now := time.Now().UTC()
	older := testPublication("feed-v1", now)
	p.keep(older, nil)
	// The retry of older is in flight while newer commits.
	p.clear(testServer.ServerKey(), now.Add(time.Minute))
	p.keep(older, nil)
	if _, ok := p.get(testServer.ServerKey()); ok {
		t.Fatal("older publication kept after a newer one committed")
	}
	newest := testPublication("feed-v3", now.Add(2*time.Minute))
	p.keep(newest, nil)
	if _, ok := p.get(testServer.ServerKey()); !ok {
		t.Fatal("publication newer than the committed one not kept")
	}
}

// TestPendingStatic_RejectedNewerDropsOlder: a rejected publication
// supersedes an older one still waiting, but not a newer one.
func TestPendingStatic_RejectedNewerDropsOlder(t *testing.T) {
	p := newPendingStatic()
	now := time.Now().UTC()
	p.keep(testPublication("feed-v1", now), nil)
	p.drop(testPublication("feed-v2", now.Add(time.Minute)))
	if _, ok := p.get(testServer.ServerKey()); ok {
		t.Fatal("older publication still pending after a newer one was rejected")
	}
	p.keep(testPublication("feed-v3", now.Add(2*time.Minute)), nil)
	p.drop(testPublication("feed-v2", now.Add(time.Minute)))
	if _, ok := p.get(testServer.ServerKey()); !ok {
		t.Fatal("newer publication dropped when an older one was rejected")
	}
}

func TestRetryableWriteError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"canceled", fmt.Errorf("begin transaction: %w", context.Canceled), true},
		{"deadline", context.DeadlineExceeded, true},
		{"network", &net.OpError{Op: "read", Err: errors.New("connection reset")}, true},
		{"connection exception", &pgconn.PgError{Code: "08006"}, true},
		{"serialization failure", &pgconn.PgError{Code: "40001"}, true},
		{"admin shutdown", &pgconn.PgError{Code: "57P01"}, true},
		{"protocol violation", &pgconn.PgError{Code: "08P01"}, false},
		{"unique violation", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505"}), false},
		{"check violation", &pgconn.PgError{Code: "23514"}, false},
		{"our own error", errors.New("empty ID"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := retryableWriteError(tt.err); got != tt.want {
				t.Errorf("retryableWriteError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
