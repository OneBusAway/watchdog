package history

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"log/slog"
	"sort"
	"time"

	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
)

// Polls that could not be recorded are kept in memory and replayed, in order
// and each with its own time, once the database is reachable again (#590).
//
// A queued poll holds only what a replay reads from its response: the server
// time, the API version, the agency IDs and, for each recorded agency, the
// unmatched stop and trip IDs and the matched and unmatched counts.
//
// The queue is compacted: a poll that reports the same IDs as the previous
// poll of its configured entry is not queued. The previous one keeps the time
// of the newest such repeat. A repeat writes nothing but last_reported_at (a
// response row is stored only when an episode opens or closes), and the
// replay records it again at that time once its change is committed. The
// queue therefore grows with the number of changes during an outage, not
// with its length.
//
// That holds only while nothing else changes the open episodes between the
// two polls. Every entry of one base URL shares them, and a server-scoped
// poll closes the episodes of any agency it doesn't list, so a poll from
// another entry in between can make the second poll write after all. Two
// polls are therefore compared only when no poll in between touches the
// same episodes: a server-scoped poll touches every agency of its base URL,
// an agency-mode poll only its own agency, which no other entry shares. When
// a server-scoped entry and an agency entry share a base URL and their polls
// alternate, every poll is queued. A looser rule could drop a poll that the
// other entry's poll made necessary; the database would still be corrected by
// the next poll, one poll late, but the strict rule is kept.
//
// History is exact while the queue has room. A poll dropped from a full queue
// takes its repeats with it: what it reported is recorded with the time of a
// later poll, or not at all when it was gone by then. A poll dropped because
// the database rejected it or its write kept timing out leaves its newest
// repeat queued.
//
// Replay always starts from a reload of the open episodes, so a poll whose
// commit reached the database even though the client saw an error finds
// nothing left to change and writes nothing. One replay has writeTimeout in
// all, so a long queue can take several polls to empty. A failed
// last_reported_at save is not a queue entry: the next recorded poll retries
// it.
//
// Pending polls live in memory only: a restart loses them, as it did before
// they were kept at all. Whether to spill them to disk during a long outage
// is an open question.

// maxPollTimeouts bounds how often a pending poll's own write may run out of
// time before the poll is dropped. Compaction keeps the queue short, so the
// queue bound alone would never remove a poll too large to commit within
// writeTimeout, and every poll behind it would wait for good. Once dropped,
// the reload before the next poll records its changes with that poll's time,
// as for any failed write before #590. A database that cannot be reached at
// all is not a timeout and never counts here.
const maxPollTimeouts = 3

// maxPendingPolls bounds the queue of one server. When it is full the oldest
// poll is dropped and counted, and the reload-and-compare that starts every
// replay records what it changed with a later poll's time.
const maxPendingPolls = 100

// unmatchedPollDroppedStep names a pending poll dropped from a full queue, or
// after maxPollTimeouts timeouts, in logs and the write failure counter.
const unmatchedPollDroppedStep = "unmatched_poll_dropped"

// pendingPoll is one OBA metrics response waiting to be recorded.
type pendingPoll struct {
	server   models.ObaServer
	agencies []models.ObaServer
	// response is trimmed by trimResponse once the poll is queued.
	response   *metrics.OBAMetrics
	observedAt time.Time
	// scope is the configured entry the poll came from. Agency-mode entries
	// of one base URL share a queue, so polls are compared per entry.
	scope string
	// fingerprint covers everything planning reads from the response.
	fingerprint [sha256.Size]byte
	// repeatedAt is the time of the newest later poll of this entry that
	// reported the same IDs, or zero when there was none.
	repeatedAt time.Time
	// timeouts counts the attempts whose own write ran out of time.
	timeouts int
}

func newPendingPoll(server models.ObaServer, agencies []models.ObaServer, response *metrics.OBAMetrics, observedAt time.Time) pendingPoll {
	return pendingPoll{
		server:     server,
		agencies:   agencies,
		response:   response,
		observedAt: observedAt,
		scope:      server.ServerKey(),
	}
}

// trimResponse returns a copy of response holding only what recording it for
// agencies reads. Server-scoped replay can add agencies that are missing from
// agencyIDs; OBA reports nothing about those.
func trimResponse(agencies []models.ObaServer, response *metrics.OBAMetrics) *metrics.OBAMetrics {
	trimmed := &metrics.OBAMetrics{CurrentTime: response.CurrentTime, Version: response.Version}
	from, to := &response.Data.Entry, &trimmed.Data.Entry
	to.AgencyIDs = from.AgencyIDs
	to.StopIDsUnmatched = onlyAgencies(from.StopIDsUnmatched, agencies)
	to.RealtimeTripIDsUnmatched = onlyAgencies(from.RealtimeTripIDsUnmatched, agencies)
	to.StopIDsUnmatchedCount = onlyAgencies(from.StopIDsUnmatchedCount, agencies)
	to.RealtimeTripCountsUnmatched = onlyAgencies(from.RealtimeTripCountsUnmatched, agencies)
	to.StopIDsMatchedCount = onlyAgencies(from.StopIDsMatchedCount, agencies)
	to.RealtimeTripCountsMatched = onlyAgencies(from.RealtimeTripCountsMatched, agencies)
	return trimmed
}

// onlyAgencies returns the entries of values that belong to agencies.
func onlyAgencies[V any](values map[string]V, agencies []models.ObaServer) map[string]V {
	out := make(map[string]V, len(agencies))
	for _, agency := range agencies {
		if value, ok := values[agency.AgencyID]; ok {
			out[agency.AgencyID] = value
		}
	}
	return out
}

// pollFingerprint hashes what planUnmatchedEpisodes and
// withUnlistedOpenAgencies read from a response: the agencies it is recorded
// for, the agencies OBA lists, and the unmatched IDs of each recorded agency.
// Two polls with the same fingerprint plan the same changes against the same
// open episodes.
func pollFingerprint(agencies []models.ObaServer, response *metrics.OBAMetrics) [sha256.Size]byte {
	h := sha256.New()
	entry := response.Data.Entry
	writeStrings(h, sortedCopy(entry.AgencyIDs))
	ids := make([]string, 0, len(agencies))
	for _, agency := range agencies {
		ids = append(ids, agency.AgencyID)
	}
	ids = sortedCopy(ids)
	writeStrings(h, ids)
	for _, id := range ids {
		writeStrings(h, sortedCopy(entry.StopIDsUnmatched[id]))
		writeStrings(h, sortedCopy(entry.RealtimeTripIDsUnmatched[id]))
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// writeStrings writes a length-prefixed list, so different lists never hash
// the same.
func writeStrings(h hash.Hash, values []string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(values)))
	h.Write(n[:])
	for _, value := range values {
		binary.BigEndian.PutUint64(n[:], uint64(len(value)))
		h.Write(n[:])
		h.Write([]byte(value))
	}
}

func sortedCopy(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

// enqueuePoll adds poll to entry's queue, or only its time when it repeats
// the previous poll of its configured entry, and drops the oldest poll when
// the queue is over maxPendingPolls.
func (h *HistoryService) enqueuePoll(entry *serverEpisodes, poll pendingPoll) {
	// Trimmed and hashed only here, so a poll recorded straight away costs
	// nothing.
	poll.response = trimResponse(poll.agencies, poll.response)
	poll.fingerprint = pollFingerprint(poll.agencies, poll.response)
	for i := len(entry.pending) - 1; i >= 0; i-- {
		other := &entry.pending[i]
		if other.scope == poll.scope {
			if other.fingerprint == poll.fingerprint {
				other.repeatedAt = poll.observedAt
				return
			}
			break
		}
		if other.server.IsServerScoped() || poll.server.IsServerScoped() {
			// other may change the open episodes poll would plan against,
			// so poll is not a repeat even if it reports the same IDs.
			break
		}
	}
	entry.pending = append(entry.pending, poll)
	for len(entry.pending) > maxPendingPolls {
		h.dropOldestPoll(entry)
	}
}

// finishHeadPoll is done with the change reported by the poll at the head of
// entry's queue. When that poll was repeated, the newest repeat stays at the
// head, to be recorded with its own time; otherwise the poll is removed.
func finishHeadPoll(entry *serverEpisodes) {
	head := &entry.pending[0]
	if head.repeatedAt.IsZero() {
		removeHeadPoll(entry)
		return
	}
	head.observedAt, head.repeatedAt, head.timeouts = head.repeatedAt, time.Time{}, 0
}

func removeHeadPoll(entry *serverEpisodes) {
	entry.pending[0] = pendingPoll{}
	entry.pending = entry.pending[1:]
}

// dropOldestPoll makes room in a full queue, dropping the oldest poll
// together with its repeats.
func (h *HistoryService) dropOldestPoll(entry *serverEpisodes) {
	h.reportDroppedPoll(entry.pending[0], "Dropped a pending investigation history poll from a full queue")
	removeHeadPoll(entry)
}

// reportDroppedPoll logs a dropped poll and counts it under
// unmatchedPollDroppedStep.
func (h *HistoryService) reportDroppedPoll(dropped pendingPoll, message string) {
	tags := publicationTags(dropped.server)
	logger := h.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn(message,
		"step", unmatchedPollDroppedStep,
		"server_name", tags.serverName,
		"observed_at", dropped.observedAt,
		"timeouts", dropped.timeouts,
		"queue_size", maxPendingPolls)
	metrics.InvestigationHistoryWriteFailures.WithLabelValues(unmatchedPollDroppedStep, tags.serverName, tags.serverURL).Inc()
}
