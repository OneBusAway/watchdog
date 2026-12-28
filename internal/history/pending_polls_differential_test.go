package history

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

const differentialSequences = 200

// sequencePoll is one successful fetch of a generated sequence.
type sequencePoll struct {
	server   models.ObaServer
	agencies []models.ObaServer
	response *metrics.OBAMetrics
	at       time.Time
}

func (p sequencePoll) String() string {
	entry := p.response.Data.Entry
	scope := "server"
	if !p.server.IsServerScoped() {
		scope = "agency " + p.server.AgencyID
	}
	return fmt.Sprintf("+%v %s: listed %v stops %v trips %v",
		p.at.Sub(stopT0), scope, entry.AgencyIDs, entry.StopIDsUnmatched, entry.RealtimeTripIDsUnmatched)
}

// generatePolls returns a random sequence in which a server-scoped entry and
// the agency entry of "b" may share one base URL. Entries often repeat their
// last report, IDs come and go, and agencies leave agencyIDs. The last poll
// lists every agency with nothing unmatched, so it closes every episode and
// their last_reported_at can be compared.
func generatePolls(r *rand.Rand) []sequencePoll {
	agency := stopAgency("b")
	mixed := r.IntN(2) == 0
	// Stays under maxPendingPolls: past it, the two runs may differ.
	length := 3 + r.IntN(20)

	pick := func(ids ...string) []string {
		var out []string
		for _, id := range ids {
			if r.IntN(3) == 0 {
				out = append(out, id)
			}
		}
		return out
	}
	report := func(agencyIDs []string) *metrics.OBAMetrics {
		var listed []string
		stops := map[string][]string{}
		trips := map[string][]string{}
		for _, id := range agencyIDs {
			if r.IntN(8) == 0 {
				continue // the agency left agencyIDs
			}
			listed = append(listed, id)
			stops[id] = pick("s1", "s2")
			trips[id] = pick("t1", "t2")
		}
		response := stopsResponse(listed, stops)
		response.Data.Entry.RealtimeTripIDsUnmatched = trips
		response.Data.Entry.RealtimeTripCountsUnmatched = map[string]int{}
		response.Data.Entry.StopIDsMatchedCount = map[string]int{}
		response.Data.Entry.RealtimeTripCountsMatched = map[string]int{}
		for _, id := range listed {
			response.Data.Entry.RealtimeTripCountsUnmatched[id] = len(trips[id])
			response.Data.Entry.StopIDsMatchedCount[id] = 10
			response.Data.Entry.RealtimeTripCountsMatched[id] = 20
		}
		return response
	}

	var polls []sequencePoll
	last := map[bool]sequencePoll{}
	at := stopT0
	for i := 0; i < length; i++ {
		at = at.Add(time.Duration(1+r.IntN(8)) * 30 * time.Second)
		fromAgency := mixed && r.IntN(2) == 0
		poll, seen := last[fromAgency]
		if !seen || r.IntN(2) == 0 {
			if fromAgency {
				poll = sequencePoll{server: agency, agencies: []models.ObaServer{agency}, response: report([]string{"b"})}
			} else {
				response := report([]string{"a", "b"})
				// A server-scoped entry records the agencies OBA lists.
				poll = sequencePoll{server: stopServer, agencies: stopAgencies(response.Data.Entry.AgencyIDs...), response: response}
			}
		}
		last[fromAgency] = poll
		response := *poll.response
		response.CurrentTime = at.UnixMilli()
		poll.response, poll.at = &response, at
		polls = append(polls, poll)
	}
	quiet := stopsResponse([]string{"a", "b"}, map[string][]string{})
	return append(polls, sequencePoll{server: stopServer, agencies: stopAgencies("a", "b"), response: quiet, at: at.Add(time.Minute)})
}

// recordSequence records polls on an empty database and returns what it holds
// afterwards. With outage set, every poll but the last finds the database
// unreachable and is replayed by the last one.
func recordSequence(t *testing.T, pool *pgxpool.Pool, polls []sequencePoll, outage bool) (episodes, responses []string) {
	t.Helper()
	if _, err := pool.Exec(ctx, "TRUNCATE onebusaway_server RESTART IDENTITY CASCADE"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	down, cancel := context.WithCancel(ctx)
	cancel()
	h := NewHistoryService(pool, discardLogger(), "test-build", nil)
	for i, poll := range polls {
		pollCtx := ctx
		if outage && i < len(polls)-1 {
			pollCtx = down
		}
		h.RecordOBAMetrics(pollCtx, poll.server, poll.agencies, poll.response, poll.at)
	}
	entry := h.unmatched.forServer(utils.SanitizeServerURL(stopServer.ObaBaseURL), stopServer)
	if len(entry.pending) != 0 {
		t.Fatalf("%d polls still pending", len(entry.pending))
	}

	episodes = queryRows(t, pool, `
		SELECT concat_ws(' ', 'stop', a.external_agency_id, s.oba_stop_id, 'opened', opening.observed_at,
			'closed', closing.observed_at, e.close_reason, 'last', e.last_reported_at)
		FROM unmatched_stop_episode e
		JOIN reported_stop s ON s.reported_stop_id = e.reported_stop_id
		JOIN agency a ON a.agency_id = e.agency_id
		JOIN onebusaway_metrics_response_agency oa ON oa.response_agency_id = e.first_response_agency_id
		JOIN onebusaway_metrics_response opening ON opening.response_id = oa.response_id
		LEFT JOIN onebusaway_metrics_response_agency ca ON ca.response_agency_id = e.closing_response_agency_id
		LEFT JOIN onebusaway_metrics_response closing ON closing.response_id = ca.response_id
		UNION ALL
		SELECT concat_ws(' ', 'trip', a.external_agency_id, s.oba_trip_id, 'opened', opening.observed_at,
			'closed', closing.observed_at, e.close_reason, 'last', e.last_reported_at)
		FROM unmatched_trip_episode e
		JOIN reported_trip s ON s.reported_trip_id = e.reported_trip_id
		JOIN agency a ON a.agency_id = e.agency_id
		JOIN onebusaway_metrics_response_agency oa ON oa.response_agency_id = e.first_response_agency_id
		JOIN onebusaway_metrics_response opening ON opening.response_id = oa.response_id
		LEFT JOIN onebusaway_metrics_response_agency ca ON ca.response_agency_id = e.closing_response_agency_id
		LEFT JOIN onebusaway_metrics_response closing ON closing.response_id = ca.response_id
		ORDER BY 1`)
	responses = queryRows(t, pool, `
		SELECT concat_ws(' ', r.observed_at, r.upstream_current_time, r.api_version, a.external_agency_id,
			ra.response_complete, ra.unmatched_stop_count, ra.unmatched_trip_count,
			ra.matched_stop_count, ra.matched_trip_count)
		FROM onebusaway_metrics_response r
		JOIN onebusaway_metrics_response_agency ra ON ra.response_id = r.response_id
		JOIN agency a ON a.agency_id = ra.agency_id
		ORDER BY 1`)
	return episodes, responses
}

func queryRows(t *testing.T, pool *pgxpool.Pool, sql string) []string {
	t.Helper()
	rows, err := pool.Query(ctx, sql)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPendingPolls_ReplayMatchesRecordingEveryPoll: replaying the compacted
// queue after an outage stores the same history as recording every poll with
// the database available.
func TestPendingPolls_ReplayMatchesRecordingEveryPoll(t *testing.T) {
	pool := newMigratedPool(t)
	for seed := uint64(1); seed <= differentialSequences; seed++ {
		polls := generatePolls(rand.New(rand.NewPCG(seed, 0)))
		wantEpisodes, wantResponses := recordSequence(t, pool, polls, false)
		gotEpisodes, gotResponses := recordSequence(t, pool, polls, true)
		episodesDiffer := !slices.Equal(gotEpisodes, wantEpisodes)
		if !episodesDiffer && slices.Equal(gotResponses, wantResponses) {
			continue
		}
		for _, poll := range polls {
			t.Log(poll)
		}
		if episodesDiffer {
			t.Errorf("episodes after replay:\n%s\nwant:\n%s", strings.Join(gotEpisodes, "\n"), strings.Join(wantEpisodes, "\n"))
		} else {
			t.Errorf("responses after replay:\n%s\nwant:\n%s", strings.Join(gotResponses, "\n"), strings.Join(wantResponses, "\n"))
		}
		t.Fatalf("seed %d", seed)
	}
}
