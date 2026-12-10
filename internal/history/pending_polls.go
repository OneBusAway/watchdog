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
// The queue is compacted: a poll is kept only when the unmatched IDs it
// reports differ from the previous poll of the same configured entry, plus
// that entry's newest poll. A poll that reports the same IDs as the one
// before it writes nothing when it is recorded normally (a response row is
// stored only when an episode opens or closes), so dropping it loses nothing
// that would have been stored; keeping the newest one still carries its time
// into last_reported_at. The queue therefore grows with the number of changes
// during an outage, not with its length.
//
// That holds only while nothing else changes the open episodes between the
// two polls. Every entry of one base URL shares them, and a server-scoped
// poll closes the episodes of any agency it doesn't list, so a poll from
// another entry in between can make the second poll write after all. Two
// polls are therefore compared only when no poll in between touches the
// same episodes: a server-scoped poll touches every agency of its base URL,
// an agency-mode poll only its own agency, which no other entry shares.
//
// Replay always starts from a reload of the open episodes, so a poll whose
// commit reached the database even though the client saw an error finds
// nothing left to change and writes nothing.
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
	server     models.ObaServer
	agencies   []models.ObaServer
	response   *metrics.OBAMetrics
	observedAt time.Time
	// scope is the configured entry the poll came from. Agency-mode entries
	// of one base URL share a queue, so polls are compared per entry.
	scope string
	// fingerprint covers everything planning reads from the response.
	fingerprint [sha256.Size]byte
	// repeat marks a poll that reports the same IDs as the poll of its
	// entry before it; only the newest such poll is kept.
	repeat bool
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

// enqueuePoll adds poll to entry's queue, compacting it, and drops the oldest
// poll when the queue is over maxPendingPolls.
func (h *HistoryService) enqueuePoll(entry *serverEpisodes, poll pendingPoll) {
	// Hashed only here, so a poll recorded straight away costs nothing.
	poll.fingerprint = pollFingerprint(poll.agencies, poll.response)
	last := -1
	for i := len(entry.pending) - 1; i >= 0; i-- {
		other := entry.pending[i]
		if other.scope == poll.scope {
			last = i
			break
		}
		if other.server.IsServerScoped() || poll.server.IsServerScoped() {
			// other may change the open episodes poll would plan against,
			// so poll is not a repeat even if it reports the same IDs.
			break
		}
	}
	if last >= 0 && entry.pending[last].fingerprint == poll.fingerprint {
		poll.repeat = true
		if entry.pending[last].repeat {
			// Only the newest repeat is kept; the poll before it that
			// reported the change stays.
			entry.pending = append(entry.pending[:last], entry.pending[last+1:]...)
		}
	}
	entry.pending = append(entry.pending, poll)
	for len(entry.pending) > maxPendingPolls {
		h.dropOldestPoll(entry)
	}
}

func (h *HistoryService) dropOldestPoll(entry *serverEpisodes) {
	h.dropHeadPoll(entry, "Dropped a pending investigation history poll from a full queue")
}

// dropHeadPoll removes the poll at the head of entry's queue, logging and
// counting it under unmatchedPollDroppedStep.
func (h *HistoryService) dropHeadPoll(entry *serverEpisodes, message string) {
	dropped := entry.pending[0]
	entry.pending[0] = pendingPoll{}
	entry.pending = entry.pending[1:]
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
