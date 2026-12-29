package history

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// Steps name these writes in logs, Sentry and the write failure counter.
const (
	obaMetricsStep             = "oba_metrics"
	unmatchedLoadStep          = "unmatched_episode_load"
	unmatchedFlushStep         = "unmatched_episode_flush"
	unmatchedMetadataStep      = "unmatched_metadata"
	lastReportedSaveInterval   = 10 * time.Minute
	unmatchedCloseBatchSize    = 50
	unmatchedMetadataBatchSize = 50
)

// unmatchedKind is the kind of identifier OBA reported as unmatched. Stops
// come from stopIDsUnmatched and trips from realtimeTripIDsUnmatched; both
// follow the same episode rules and differ only in their tables and static
// facts.
type unmatchedKind uint8

const (
	unmatchedStop unmatchedKind = iota
	unmatchedTrip
)

func (k unmatchedKind) String() string {
	if k == unmatchedTrip {
		return "trip"
	}
	return "stop"
}

// unmatchedKey identifies a reported stop or trip by the IDs OBA uses. The ID
// is stored exactly as OBA reported it.
type unmatchedKey struct {
	agencyID string
	kind     unmatchedKind
	id       string
}

func stopKey(agencyID, stopID string) unmatchedKey {
	return unmatchedKey{agencyID: agencyID, kind: unmatchedStop, id: stopID}
}

func tripKey(agencyID, tripID string) unmatchedKey {
	return unmatchedKey{agencyID: agencyID, kind: unmatchedTrip, id: tripID}
}

func (k unmatchedKey) less(other unmatchedKey) bool {
	if k.agencyID != other.agencyID {
		return k.agencyID < other.agencyID
	}
	if k.kind != other.kind {
		return k.kind < other.kind
	}
	return k.id < other.id
}

func sortKeys(keys []unmatchedKey) {
	sort.Slice(keys, func(i, j int) bool { return keys[i].less(keys[j]) })
}

type removedDeparture struct {
	key     unmatchedKey
	episode *openEpisode
}

// openEpisode is an open unmatched_stop_episode or unmatched_trip_episode row
// held in memory.
type openEpisode struct {
	kind      unmatchedKind
	episodeID int64
	// reportedID is the reported_stop_id or reported_trip_id.
	reportedID int64
	// agencyID is the agency row's ID, not OBA's agency ID.
	agencyID int64
	// lastReportedAt is the time of the last poll that reported the ID. It
	// is saved at most every lastReportedSaveInterval, and exactly when the
	// episode closes.
	lastReportedAt time.Time
}

// serverEpisodes is one server's open unmatched episodes, stops and trips
// together, so one response records both in one transaction. mu serializes
// every change to them: polls, flushes and static version triggers.
type serverEpisodes struct {
	mu sync.Mutex
	// server is the entry last seen for this base URL; it tags flush writes.
	server models.ObaServer
	loaded bool
	open   map[unmatchedKey]*openEpisode
	// savedAt is when every open episode's last_reported_at was last
	// written, measured with observedAt.
	savedAt time.Time
	// saveRetry is set when a write that saved last_reported_at failed, so
	// the next recorded poll saves again instead of waiting for the next
	// interval.
	saveRetry bool
	// pending are the polls not recorded yet, oldest first (pending_polls.go).
	pending []pendingPoll
}

// openEpisodes holds the open unmatched episodes of every server, keyed by
// the sanitized base URL.
type openEpisodes struct {
	mu      sync.Mutex
	servers map[string]*serverEpisodes
}

func newOpenEpisodes() *openEpisodes {
	return &openEpisodes{servers: make(map[string]*serverEpisodes)}
}

// forServer returns the server's entry, creating an unloaded one if needed.
func (o *openEpisodes) forServer(baseURL string, server models.ObaServer) *serverEpisodes {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, ok := o.servers[baseURL]
	if !ok {
		entry = &serverEpisodes{server: server, open: make(map[unmatchedKey]*openEpisode)}
		o.servers[baseURL] = entry
	}
	return entry
}

// lookup returns the server's entry without creating one.
func (o *openEpisodes) lookup(baseURL string) (*serverEpisodes, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, ok := o.servers[baseURL]
	return entry, ok
}

// removeEntry drops the server's entry if it is still entry.
func (o *openEpisodes) removeEntry(baseURL string, entry *serverEpisodes) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.servers[baseURL] == entry {
		delete(o.servers, baseURL)
	}
}

func (o *openEpisodes) all() []*serverEpisodes {
	o.mu.Lock()
	defer o.mu.Unlock()
	entries := make([]*serverEpisodes, 0, len(o.servers))
	for _, entry := range o.servers {
		entries = append(entries, entry)
	}
	return entries
}

// dropEpisodes removes the given episode IDs of one kind from the in-memory
// cache. Stop and trip episode IDs come from different tables, so the kind
// keeps one table's deletions from dropping the other's episodes.
func (o *openEpisodes) dropEpisodes(kind unmatchedKind, deletedIDs []int64) {
	if o == nil || len(deletedIDs) == 0 {
		return
	}
	deleted := make(map[int64]bool, len(deletedIDs))
	for _, id := range deletedIDs {
		deleted[id] = true
	}
	for _, entry := range o.all() {
		entry.mu.Lock()
		for key, ep := range entry.open {
			if ep.kind == kind && deleted[ep.episodeID] {
				delete(entry.open, key)
			}
		}
		entry.mu.Unlock()
	}
}

func (o *openEpisodes) dropStopEpisodes(deletedIDs []int64) {
	o.dropEpisodes(unmatchedStop, deletedIDs)
}

func (o *openEpisodes) dropTripEpisodes(deletedIDs []int64) {
	o.dropEpisodes(unmatchedTrip, deletedIDs)
}

func (o *openEpisodes) baseURLs() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	urls := make([]string, 0, len(o.servers))
	for url := range o.servers {
		urls = append(urls, url)
	}
	sort.Strings(urls)
	return urls
}

// TrackedServerURLs returns the sanitized base URLs whose open episodes are
// held in memory. app.OnConfigUpdated flushes those no longer configured.
func (h *HistoryService) TrackedServerURLs() []string {
	if h == nil || h.unmatched == nil {
		return nil
	}
	return h.unmatched.baseURLs()
}

// Close reasons for unmatched episodes. 'not_reported' is a complete
// response that no longer reports the ID; the other two close an episode
// whose agency disappeared, against the agency's last complete response
// (migrations 00004 and 00008).
const (
	closeReasonNotReported    = "not_reported"
	closeReasonAgencyUnlisted = "agency_unlisted"
	closeReasonAgencyRemoved  = "agency_removed"
)

// unmatchedEpisodePlan is what one response changes for one server.
type unmatchedEpisodePlan struct {
	// agencies are the agencies the response is recorded for, without
	// duplicates.
	agencies []models.ObaServer
	// complete holds the agencies whose IDs appear in agencyIDs. Only they
	// open or close episodes.
	complete map[string]bool
	// unlisted holds the recorded agencies missing from agencyIDs. OBA no
	// longer tracks them, so their open episodes close: no later response of
	// theirs is complete, and they would never close otherwise.
	unlisted map[string]bool
	// unlistedCloses are the open episodes closed because their agency left
	// agencyIDs, sorted like closes.
	unlistedCloses []unmatchedKey
	opens          []unmatchedKey
	closes         []unmatchedKey
	still          []unmatchedKey
}

// withUnlistedOpenAgencies appends a synthetic recorded entry for every
// agency that has an open episode but is missing from both the response's
// agencyIDs and the recorded agencies. Server-scoped collection records only
// the agencies OBA still reports, so without these an agency that leaves
// agencyIDs would never be marked unlisted and its open episodes would never
// close (#438). An agency OBA still lists is never synthesized: when its
// checks did not run this tick its episodes stay untouched, exactly as
// before. The synthetic entries carry no agency name; ensureAgency keeps the
// existing name when the caller has none.
func withUnlistedOpenAgencies(agencies []models.ObaServer, response *metrics.OBAMetrics, open map[unmatchedKey]*openEpisode) []models.ObaServer {
	reported := make(map[string]bool, len(response.Data.Entry.AgencyIDs))
	for _, id := range response.Data.Entry.AgencyIDs {
		reported[id] = true
	}
	recorded := make(map[string]bool, len(agencies))
	for _, agency := range agencies {
		recorded[agency.AgencyID] = true
	}
	var missing []string
	for key := range open {
		if !reported[key.agencyID] && !recorded[key.agencyID] {
			missing = append(missing, key.agencyID)
			recorded[key.agencyID] = true
		}
	}
	if len(missing) == 0 {
		return agencies
	}
	sort.Strings(missing)
	out := make([]models.ObaServer, 0, len(agencies)+len(missing))
	out = append(out, agencies...)
	for _, id := range missing {
		out = append(out, models.ObaServer{AgencyID: id})
	}
	return out
}

// reportedUnmatched returns the IDs a response reports as unmatched for an
// agency, per kind, exactly as OBA sent them.
//
// OBA attributes the unmatched trips of a feed to every agency that feed
// covers, so the same trip ID can open an episode under several agencies.
// Watchdog records what OBA reported rather than guessing the owner.
func reportedUnmatched(response *metrics.OBAMetrics, agencyID string) map[unmatchedKind][]string {
	entry := response.Data.Entry
	return map[unmatchedKind][]string{
		unmatchedStop: entry.StopIDsUnmatched[agencyID],
		unmatchedTrip: entry.RealtimeTripIDsUnmatched[agencyID],
	}
}

// planUnmatchedEpisodes compares a response with the open episodes in memory.
func planUnmatchedEpisodes(open map[unmatchedKey]*openEpisode, agencies []models.ObaServer, response *metrics.OBAMetrics) unmatchedEpisodePlan {
	entry := response.Data.Entry
	reportedAgencies := make(map[string]bool, len(entry.AgencyIDs))
	for _, id := range entry.AgencyIDs {
		reportedAgencies[id] = true
	}

	plan := unmatchedEpisodePlan{complete: make(map[string]bool), unlisted: make(map[string]bool)}
	seenAgencies := make(map[string]bool, len(agencies))
	reported := make(map[unmatchedKey]bool)
	for _, agency := range agencies {
		if agency.AgencyID == "" || seenAgencies[agency.AgencyID] {
			continue
		}
		seenAgencies[agency.AgencyID] = true
		plan.agencies = append(plan.agencies, agency)
		if !reportedAgencies[agency.AgencyID] {
			plan.unlisted[agency.AgencyID] = true
			continue
		}
		plan.complete[agency.AgencyID] = true
		ids := reportedUnmatched(response, agency.AgencyID)
		for _, kind := range []unmatchedKind{unmatchedStop, unmatchedTrip} {
			for _, id := range ids[kind] {
				key := unmatchedKey{agencyID: agency.AgencyID, kind: kind, id: id}
				// An empty ID is not an identity (errEmptyID).
				if id == "" || reported[key] {
					continue
				}
				reported[key] = true
				if _, ok := open[key]; ok {
					plan.still = append(plan.still, key)
				} else {
					plan.opens = append(plan.opens, key)
				}
			}
		}
	}
	for key := range open {
		if plan.complete[key.agencyID] && !reported[key] {
			plan.closes = append(plan.closes, key)
		}
	}
	// Episodes of unlisted agencies close separately from closes: no complete
	// response of theirs exists to close them against.
	for key := range open {
		if plan.unlisted[key.agencyID] {
			plan.unlistedCloses = append(plan.unlistedCloses, key)
		}
	}
	sortKeys(plan.unlistedCloses)
	sortKeys(plan.closes)
	return plan
}

// RecordOBAMetrics records one OBA metrics response for one server: its
// unmatched stops (stopIDsUnmatched) and unmatched trips
// (realtimeTripIDsUnmatched), in one transaction. server is the configured
// entry; agencies are the agencies the response is recorded for (the
// configured agency in agency mode, the agencies whose checks ran in server
// mode). observedAt is when Watchdog received the response.
//
// Server-scoped collection records only agencies OBA still reports, so an
// agency that leaves agencyIDs never appears in agencies. For a server-scoped
// entry the open episodes themselves supply those agencies: any episode whose
// agency is missing from agencyIDs closes as agency_unlisted, including when
// OBA stops listing every agency and agencies is empty (#438).
//
// Call it only after a successful fetch: a failed fetch says nothing about
// which IDs were reported. A response that opens or closes nothing, when the
// 10-minute save is not due, does not touch the database.
func (h *HistoryService) RecordOBAMetrics(ctx context.Context, server models.ObaServer, agencies []models.ObaServer, response *metrics.OBAMetrics, observedAt time.Time) {
	if h == nil || h.pool == nil || response == nil {
		return
	}
	if len(agencies) == 0 && !server.IsServerScoped() {
		return
	}
	baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
	if baseURL == "" {
		return
	}
	// write bounds the transaction, but the queries run on the context fn
	// captures, so bound that too.
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()

	entry := h.unmatched.forServer(baseURL, server)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.server = server

	poll := newPendingPoll(server, agencies, response, observedAt)
	if len(entry.pending) == 0 && entry.loaded {
		if result := h.recordPoll(ctx, entry, poll); result.retryable() {
			// Replayed from the next poll on, after a reload (#590).
			if result == writeTimedOut {
				poll.timeouts++
			}
			h.enqueuePoll(entry, poll)
		}
		return
	}
	h.enqueuePoll(entry, poll)
	h.drainPendingLocked(ctx, baseURL, entry)
}

// drainPendingLocked reloads entry's open episodes when needed, then records
// its pending polls in order, each with its own time and response. It stops
// at the first poll whose write may pass later, which stays first in the
// queue for the next call, and reports whether the queue is now empty. A poll
// the database rejected is dropped instead: it would fail the same way every
// time and hold back the polls behind it, so the reload before the next poll
// records its changes with that poll's time, as before #590. entry.mu must be
// held.
func (h *HistoryService) drainPendingLocked(ctx context.Context, baseURL string, entry *serverEpisodes) bool {
	if len(entry.pending) == 0 {
		return true
	}
	// The whole replay shares one write timeout, so a database that is
	// still down cannot hold up collection or a config update for longer
	// than a single write would. Queries run on the context recordPoll's
	// writes capture, so bound that one.
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	first := true
	for len(entry.pending) > 0 {
		poll := entry.pending[0]
		// A recorded poll can leave entry unloaded too, when its save found
		// fewer open rows than memory holds.
		if !entry.loaded && !h.loadOpenEpisodes(ctx, poll.server, baseURL, entry, poll.observedAt) {
			return false
		}
		switch h.recordPoll(ctx, entry, poll) {
		case writeRetryable:
			return false
		case writeTimedOut:
			// Count it only against the poll that had this replay's whole
			// budget; one further down may have run out of time because of
			// the polls before it. The replay stops either way, since its
			// time is spent.
			if first {
				entry.pending[0].timeouts++
				if entry.pending[0].timeouts >= maxPollTimeouts {
					h.dropHeadPoll(entry, "Dropped a pending investigation history poll whose write keeps timing out")
				}
			}
			return false
		}
		first = false
		entry.pending[0] = pendingPoll{}
		entry.pending = entry.pending[1:]
	}
	entry.pending = nil
	return true
}

// recordPoll records one poll against entry's open episodes, which must be
// loaded. After a failed write entry is marked not loaded, because the commit
// may have reached the database even though the client saw an error.
// entry.mu must be held.
func (h *HistoryService) recordPoll(ctx context.Context, entry *serverEpisodes, poll pendingPoll) writeResult {
	server, agencies, response, observedAt := poll.server, poll.agencies, poll.response, poll.observedAt
	if server.IsServerScoped() {
		agencies = withUnlistedOpenAgencies(agencies, response, entry.open)
	}

	plan := planUnmatchedEpisodes(entry.open, agencies, response)
	for _, key := range plan.still {
		entry.open[key].lastReportedAt = observedAt
	}

	closing := make(map[unmatchedKey]bool, len(plan.closes)+len(plan.unlistedCloses))
	for _, key := range plan.closes {
		closing[key] = true
	}
	for _, key := range plan.unlistedCloses {
		closing[key] = true
	}
	// others are the episodes that stay open and were open before this
	// poll; the 10-minute save covers them.
	others := make([]*openEpisode, 0, len(entry.open))
	for key, episode := range entry.open {
		if !closing[key] {
			others = append(others, episode)
		}
	}
	saveDue := len(entry.open) > 0 && (entry.saveRetry || observedAt.Sub(entry.savedAt) >= lastReportedSaveInterval)

	if len(plan.opens) == 0 && len(plan.closes) == 0 && len(plan.unlistedCloses) == 0 && !saveDue {
		return writeCommitted
	}

	var (
		opened    map[unmatchedKey]*openEpisode
		savedRows int64
	)
	result := h.writeOutcome(ctx, obaMetricsStep, publicationTags(server), func(q *dbgen.Queries) error {
		opened = nil
		savedRows = 0
		if h.failPollWrite != nil {
			if err := h.failPollWrite(observedAt); err != nil {
				return err
			}
		}
		if len(plan.opens) > 0 || len(plan.closes) > 0 || len(plan.unlistedCloses) > 0 {
			var err error
			opened, err = h.recordEpisodeChanges(ctx, q, server, plan, entry.open, response, observedAt)
			if err != nil {
				return err
			}
		}
		if saveDue {
			var err error
			savedRows, err = saveLastReported(ctx, q, others)
			return err
		}
		return nil
	})
	if result != writeCommitted {
		// The commit may have reached the database even though the client
		// saw an error, so memory can no longer be trusted: the replay
		// reloads open episodes first, and a poll that did commit then
		// finds nothing left to change.
		entry.loaded = false
		entry.saveRetry = entry.saveRetry || saveDue
		return result
	}
	entry.saveRetry = false
	for key, episode := range opened {
		entry.open[key] = episode
	}
	for _, key := range plan.closes {
		delete(entry.open, key)
	}
	for _, key := range plan.unlistedCloses {
		delete(entry.open, key)
	}
	// With no episode open before this poll, everything open now was
	// written exactly, so the save clock restarts too.
	if saveDue || len(others) == 0 {
		entry.savedAt = observedAt
	}
	// If the save updated fewer rows than expected (e.g. an episode was
	// deleted by retention after an ambiguous commit error), reload open
	// episodes on the next poll so stale cache entries are dropped.
	if saveDue && savedRows < int64(len(others)) {
		entry.loaded = false
	}
	return writeCommitted
}

// loadOpenEpisodes replaces entry's open episodes with the server's open
// unmatched-stop and unmatched-trip episodes in the database. It reports
// whether it succeeded; on failure entry is unchanged and stays unloaded, and
// the next call tries again.
func (h *HistoryService) loadOpenEpisodes(ctx context.Context, server models.ObaServer, baseURL string, entry *serverEpisodes, now time.Time) bool {
	loadCtx, loadCancel := context.WithTimeout(ctx, writeTimeout)
	defer loadCancel()
	q := dbgen.New(h.pool)
	stopRows, err := q.ListOpenUnmatchedStopEpisodesForServer(loadCtx, baseURL)
	if err != nil {
		reportWriteFailure(h.logger, unmatchedLoadStep, publicationTags(server), fmt.Errorf("load open unmatched-stop episodes: %w", err))
		return false
	}
	tripRows, err := q.ListOpenUnmatchedTripEpisodesForServer(loadCtx, baseURL)
	if err != nil {
		reportWriteFailure(h.logger, unmatchedLoadStep, publicationTags(server), fmt.Errorf("load open unmatched-trip episodes: %w", err))
		return false
	}
	// Replace memory, not merge into it: after a failed write it may hold an
	// episode the database has already closed. But a quiet poll may have
	// moved an episode's lastReportedAt past the value last saved, so keep
	// the later time when memory still holds the same episode.
	previous := entry.open
	entry.open = make(map[unmatchedKey]*openEpisode, len(stopRows)+len(tripRows))
	add := func(key unmatchedKey, loaded openEpisode) {
		if old, ok := previous[key]; ok && old.episodeID == loaded.episodeID && old.lastReportedAt.After(loaded.lastReportedAt) {
			loaded.lastReportedAt = old.lastReportedAt
		}
		entry.open[key] = &loaded
	}
	for _, row := range stopRows {
		add(stopKey(row.ExternalAgencyID, row.ObaStopID), openEpisode{
			kind:           unmatchedStop,
			episodeID:      row.UnmatchedStopEpisodeID,
			reportedID:     row.ReportedStopID,
			agencyID:       row.AgencyID,
			lastReportedAt: row.LastReportedAt,
		})
	}
	for _, row := range tripRows {
		add(tripKey(row.ExternalAgencyID, row.ObaTripID), openEpisode{
			kind:           unmatchedTrip,
			episodeID:      row.UnmatchedTripEpisodeID,
			reportedID:     row.ReportedTripID,
			agencyID:       row.AgencyID,
			lastReportedAt: row.LastReportedAt,
		})
	}
	entry.loaded = true
	entry.savedAt = now
	return true
}

// recordEpisodeChanges writes the response, its agency rows, the opened
// episodes with their metadata, and the closes. It returns the opened
// episodes, which the caller adds to memory once the transaction commits.
func (h *HistoryService) recordEpisodeChanges(ctx context.Context, q *dbgen.Queries, server models.ObaServer, plan unmatchedEpisodePlan, open map[unmatchedKey]*openEpisode, response *metrics.OBAMetrics, observedAt time.Time) (map[unmatchedKey]*openEpisode, error) {
	serverID, err := ensureServer(ctx, q, server, h.resolver)
	if err != nil {
		return nil, err
	}

	var upstreamTime *time.Time
	if response.CurrentTime > 0 {
		t := time.UnixMilli(response.CurrentTime).UTC()
		upstreamTime = &t
	}
	apiVersion := int32(response.Version)
	responseID, err := q.InsertOBAMetricsResponse(ctx, dbgen.InsertOBAMetricsResponseParams{
		ServerID:            serverID,
		ObservedAt:          observedAt,
		UpstreamCurrentTime: upstreamTime,
		ApiVersion:          &apiVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("server %q: insert metrics response: %w", server.ServerName, err)
	}

	entry := response.Data.Entry
	agencyIDs := make(map[string]int64, len(plan.agencies))
	responseAgencyIDs := make(map[string]int64, len(plan.agencies))
	for _, agency := range plan.agencies {
		agencyID, err := ensureAgency(ctx, q, serverID, server.ServerName, agency.AgencyID, agency.AgencyName)
		if err != nil {
			return nil, err
		}
		responseAgencyID, err := q.InsertOBAMetricsResponseAgency(ctx, dbgen.InsertOBAMetricsResponseAgencyParams{
			ResponseID:         responseID,
			AgencyID:           agencyID,
			ResponseComplete:   plan.complete[agency.AgencyID],
			UnmatchedStopCount: countFor(entry.StopIDsUnmatchedCount, agency.AgencyID),
			UnmatchedTripCount: countFor(entry.RealtimeTripCountsUnmatched, agency.AgencyID),
			MatchedStopCount:   countFor(entry.StopIDsMatchedCount, agency.AgencyID),
			MatchedTripCount:   countFor(entry.RealtimeTripCountsMatched, agency.AgencyID),
		})
		if err != nil {
			return nil, fmt.Errorf("server %q: insert metrics response agency %q: %w", server.ServerName, agency.AgencyID, err)
		}
		agencyIDs[agency.AgencyID] = agencyID
		responseAgencyIDs[agency.AgencyID] = responseAgencyID
	}

	version, hasVersion := h.static.currentVersion(server.ServerKey())
	stops := newStaticStopIndex(h.staticStore, server)
	trips := h.newStaticTripIndex(server)
	opened := make(map[unmatchedKey]*openEpisode, len(plan.opens))

	// Separate stop and trip opens so trips can be batched; batching keeps
	// the shared transaction fast so trip spikes commit within writeTimeout.
	var stopOpens, tripOpens []unmatchedKey
	for _, key := range plan.opens {
		if key.kind == unmatchedTrip {
			tripOpens = append(tripOpens, key)
		} else {
			stopOpens = append(stopOpens, key)
		}
	}

	schemeEnsured := false
	for _, key := range stopOpens {
		episode, err := openUnmatchedEpisode(ctx, q, key, agencyIDs[key.agencyID], responseAgencyIDs[key.agencyID], observedAt)
		if err != nil {
			return nil, fmt.Errorf("server %q: %w", server.ServerName, err)
		}
		// While a newer snapshot is visible but its version is not recorded
		// yet, link nothing; trigger 2 adds the link.
		if hasVersion {
			if err := linkOpenedMetadata(ctx, q, version, episode, key, stops, trips, &schemeEnsured); err != nil {
				return nil, fmt.Errorf("server %q: metadata for unmatched %s %q: %w", server.ServerName, key.kind, key.id, err)
			}
		}
		opened[key] = episode
	}

	if err := openBatchUnmatchedTrips(ctx, q, server, tripOpens, agencyIDs, responseAgencyIDs, observedAt, version, hasVersion, trips, opened); err != nil {
		return nil, err
	}

	var closeItems []closeEpisodeItem
	for _, key := range plan.closes {
		closeItems = append(closeItems, closeEpisodeItem{
			episode:   open[key],
			closingID: responseAgencyIDs[key.agencyID],
			reason:    closeReasonNotReported,
		})
	}
	if err := batchCloseEpisodes(ctx, q, closeItems); err != nil {
		return nil, fmt.Errorf("server %q: %w", server.ServerName, err)
	}
	// Unlisted agencies have no complete response in this poll to close
	// against, so their episodes close against their last complete one.
	if len(plan.unlistedCloses) > 0 {
		episodes := make([]*openEpisode, 0, len(plan.unlistedCloses))
		for _, key := range plan.unlistedCloses {
			episodes = append(episodes, open[key])
		}
		if err := closeDisappearedAgencyEpisodes(ctx, q, serverID, episodes, nil, closeReasonAgencyUnlisted); err != nil {
			return nil, fmt.Errorf("server %q: close unmatched episodes of unlisted agencies: %w", server.ServerName, err)
		}
	}
	return opened, nil
}

type reportedTripKey struct {
	agencyID int64
	tripID   string
}

func openBatchUnmatchedTrips(
	ctx context.Context,
	q *dbgen.Queries,
	server models.ObaServer,
	keys []unmatchedKey,
	agencyIDs map[string]int64,
	responseAgencyIDs map[string]int64,
	observedAt time.Time,
	version staticVersion,
	hasVersion bool,
	trips *staticTripIndex,
	opened map[unmatchedKey]*openEpisode,
) error {
	if len(keys) == 0 {
		return nil
	}
	const chunkSize = 1000
	for i := 0; i < len(keys); i += chunkSize {
		end := i + chunkSize
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[i:end]
		if err := openTripChunk(ctx, q, server, chunk, agencyIDs, responseAgencyIDs, observedAt, version, hasVersion, trips, opened); err != nil {
			return err
		}
	}
	return nil
}

// ensureReportedTripIDs ensures reported_trip rows exist for the given pairs
// and returns their IDs. It retries missing trips once with a fresh statement
// snapshot to handle concurrent first-insert races under READ COMMITTED (#326, #597).
func ensureReportedTripIDs(
	ctx context.Context,
	q *dbgen.Queries,
	agencyIDs []int64,
	tripIDs []string,
) (map[reportedTripKey]int64, error) {
	if len(agencyIDs) != len(tripIDs) {
		return nil, fmt.Errorf("ensureReportedTripIDs: length mismatch: %d agencies, %d trips", len(agencyIDs), len(tripIDs))
	}
	if len(agencyIDs) == 0 {
		return make(map[reportedTripKey]int64), nil
	}

	reportedRows, err := q.EnsureReportedTrips(ctx, dbgen.EnsureReportedTripsParams{
		AgencyIds:  agencyIDs,
		ObaTripIds: tripIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("ensure reported trips: %w", err)
	}
	reportedMap := make(map[reportedTripKey]int64, len(reportedRows))
	for _, r := range reportedRows {
		reportedMap[reportedTripKey{agencyID: r.AgencyID, tripID: r.ObaTripID}] = r.ReportedTripID
	}

	// Retry missing trips once with a fresh statement snapshot to handle
	// concurrent first-insert races under READ COMMITTED (#326, #597).
	var missingAgencyIDs []int64
	var missingTripIDs []string
	for i := range tripIDs {
		k := reportedTripKey{agencyID: agencyIDs[i], tripID: tripIDs[i]}
		if _, ok := reportedMap[k]; !ok {
			missingAgencyIDs = append(missingAgencyIDs, agencyIDs[i])
			missingTripIDs = append(missingTripIDs, tripIDs[i])
		}
	}
	if len(missingAgencyIDs) > 0 {
		secondRows, err := q.GetReportedTrips(ctx, dbgen.GetReportedTripsParams{
			AgencyIds:  missingAgencyIDs,
			ObaTripIds: missingTripIDs,
		})
		if err != nil {
			return nil, fmt.Errorf("retry missing reported trips: %w", err)
		}
		for _, r := range secondRows {
			reportedMap[reportedTripKey{agencyID: r.AgencyID, tripID: r.ObaTripID}] = r.ReportedTripID
		}
	}
	return reportedMap, nil
}

func openTripChunk(
	ctx context.Context,
	q *dbgen.Queries,
	server models.ObaServer,
	chunk []unmatchedKey,
	agencyIDs map[string]int64,
	responseAgencyIDs map[string]int64,
	observedAt time.Time,
	version staticVersion,
	hasVersion bool,
	trips *staticTripIndex,
	opened map[unmatchedKey]*openEpisode,
) error {
	agencyIDsList := make([]int64, len(chunk))
	tripIDsList := make([]string, len(chunk))
	for j, key := range chunk {
		agencyIDsList[j] = agencyIDs[key.agencyID]
		tripIDsList[j] = key.id
	}
	reportedMap, err := ensureReportedTripIDs(ctx, q, agencyIDsList, tripIDsList)
	if err != nil {
		return fmt.Errorf("server %q: %w", server.ServerName, err)
	}
	reportedTripIDs := make([]int64, len(chunk))
	tripAgencyIDs := make([]int64, len(chunk))
	firstRespAgencyIDs := make([]int64, len(chunk))
	observedAts := make([]time.Time, len(chunk))
	for j, key := range chunk {
		aID := agencyIDs[key.agencyID]
		repID, ok := reportedMap[reportedTripKey{agencyID: aID, tripID: key.id}]
		if !ok {
			return fmt.Errorf("server %q: missing reported trip ID for %s/%s", server.ServerName, key.agencyID, key.id)
		}
		reportedTripIDs[j] = repID
		tripAgencyIDs[j] = aID
		firstRespAgencyIDs[j] = responseAgencyIDs[key.agencyID]
		observedAts[j] = observedAt
	}
	episodeRows, err := q.InsertUnmatchedTripEpisodes(ctx, dbgen.InsertUnmatchedTripEpisodesParams{
		ReportedTripIds:        reportedTripIDs,
		AgencyIds:              tripAgencyIDs,
		FirstResponseAgencyIds: firstRespAgencyIDs,
		LastReportedAts:        observedAts,
	})
	if err != nil {
		return fmt.Errorf("server %q: insert unmatched trip episodes: %w", server.ServerName, err)
	}
	episodeMap := make(map[int64]int64, len(episodeRows))
	for _, ep := range episodeRows {
		episodeMap[ep.ReportedTripID] = ep.UnmatchedTripEpisodeID
	}
	for j, key := range chunk {
		repID := reportedTripIDs[j]
		epID := episodeMap[repID]
		opened[key] = &openEpisode{
			kind:           unmatchedTrip,
			agencyID:       tripAgencyIDs[j],
			reportedID:     repID,
			episodeID:      epID,
			lastReportedAt: observedAt,
		}
	}

	if !hasVersion {
		return nil
	}

	type tripMetaLookup struct {
		episode *openEpisode
		facts   tripFacts
	}
	var needMeta []tripMetaLookup
	for _, key := range chunk {
		lookup, ok := trips.lookup(version, key.agencyID, key.id)
		if !ok {
			continue
		}
		needMeta = append(needMeta, tripMetaLookup{
			episode: opened[key],
			facts:   tripFactsFor(lookup),
		})
	}
	if len(needMeta) == 0 {
		return nil
	}

	repIDs := make([]int64, len(needMeta))
	for j, m := range needMeta {
		repIDs[j] = m.episode.reportedID
	}
	existingRows, err := q.GetNewestTripMetadataForTrips(ctx, repIDs)
	if err != nil {
		return fmt.Errorf("server %q: get newest trip metadata: %w", server.ServerName, err)
	}
	existingMap := make(map[int64]dbgen.TripMetadataVersion, len(existingRows))
	for _, r := range existingRows {
		existingMap[r.ReportedTripID] = r
	}

	var (
		insertStaticIDs []int64
		insertAgencyIDs []int64
		insertRepIDs    []int64
		insertFounds    []bool
		insertRoutes    []string
		insertServices  []string
		insertBlocks    []string
	)
	metadataIDByReported := make(map[int64]int64, len(needMeta))
	for _, m := range needMeta {
		rID := m.episode.reportedID
		if exist, ok := existingMap[rID]; ok && tripFactsFromRow(exist).equal(m.facts) {
			metadataIDByReported[rID] = exist.TripMetadataVersionID
		} else {
			insertStaticIDs = append(insertStaticIDs, version.id)
			insertAgencyIDs = append(insertAgencyIDs, m.episode.agencyID)
			insertRepIDs = append(insertRepIDs, rID)
			insertFounds = append(insertFounds, m.facts.found)
			insertRoutes = append(insertRoutes, stringFromPtr(m.facts.routeID))
			insertServices = append(insertServices, stringFromPtr(m.facts.serviceID))
			insertBlocks = append(insertBlocks, stringFromPtr(m.facts.blockID))
		}
	}

	if len(insertRepIDs) > 0 {
		newRows, err := q.InsertTripMetadataVersions(ctx, dbgen.InsertTripMetadataVersionsParams{
			GtfsStaticVersionIds: insertStaticIDs,
			AgencyIds:            insertAgencyIDs,
			ReportedTripIds:      insertRepIDs,
			StaticTripFounds:     insertFounds,
			RouteIds:             insertRoutes,
			ServiceIds:           insertServices,
			BlockIds:             insertBlocks,
		})
		if err != nil {
			return fmt.Errorf("server %q: insert trip metadata versions: %w", server.ServerName, err)
		}
		for _, r := range newRows {
			metadataIDByReported[r.ReportedTripID] = r.TripMetadataVersionID
		}
	}

	linkEpisodeIDs := make([]int64, len(needMeta))
	linkMetaIDs := make([]int64, len(needMeta))
	linkRepIDs := make([]int64, len(needMeta))
	linkAgencyIDs := make([]int64, len(needMeta))
	for j, m := range needMeta {
		rID := m.episode.reportedID
		linkEpisodeIDs[j] = m.episode.episodeID
		linkMetaIDs[j] = metadataIDByReported[rID]
		linkRepIDs[j] = rID
		linkAgencyIDs[j] = m.episode.agencyID
	}
	if err := q.LinkUnmatchedTripEpisodeMetadatas(ctx, dbgen.LinkUnmatchedTripEpisodeMetadatasParams{
		UnmatchedTripEpisodeIds: linkEpisodeIDs,
		TripMetadataVersionIds:  linkMetaIDs,
		ReportedTripIds:         linkRepIDs,
		AgencyIds:               linkAgencyIDs,
	}); err != nil {
		return fmt.Errorf("server %q: link trip episode metadatas: %w", server.ServerName, err)
	}
	return nil
}

func stringFromPtr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// openUnmatchedEpisode records the reported identity and opens its episode.
func openUnmatchedEpisode(ctx context.Context, q *dbgen.Queries, key unmatchedKey, agencyID, responseAgencyID int64, observedAt time.Time) (*openEpisode, error) {
	episode := &openEpisode{kind: key.kind, agencyID: agencyID, lastReportedAt: observedAt}
	var err error
	switch key.kind {
	case unmatchedTrip:
		episode.reportedID, err = ensureReportedTrip(ctx, q, agencyID, key.id)
		if err != nil {
			return nil, err
		}
		episode.episodeID, err = q.InsertUnmatchedTripEpisode(ctx, dbgen.InsertUnmatchedTripEpisodeParams{
			ReportedTripID:        episode.reportedID,
			AgencyID:              agencyID,
			FirstResponseAgencyID: responseAgencyID,
			LastReportedAt:        observedAt,
		})
	default:
		episode.reportedID, err = ensureReportedStop(ctx, q, agencyID, key.id)
		if err != nil {
			return nil, err
		}
		episode.episodeID, err = q.InsertUnmatchedStopEpisode(ctx, dbgen.InsertUnmatchedStopEpisodeParams{
			ReportedStopID:        episode.reportedID,
			AgencyID:              agencyID,
			FirstResponseAgencyID: responseAgencyID,
			LastReportedAt:        observedAt,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("open unmatched %s %q: %w", key.kind, key.id, err)
	}
	return episode, nil
}

type closeEpisodeItem struct {
	episode   *openEpisode
	closingID int64
	reason    string
}

func batchCloseEpisodes(ctx context.Context, q *dbgen.Queries, items []closeEpisodeItem) error {
	if len(items) == 0 {
		return nil
	}
	const chunkSize = 1000
	for i := 0; i < len(items); i += chunkSize {
		end := i + chunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[i:end]
		var (
			stopIDs, tripIDs               []int64
			stopClosingIDs, tripClosingIDs []int64
			stopTimes, tripTimes           []time.Time
			stopReasons, tripReasons       []string
		)
		for _, it := range chunk {
			if it.episode.kind == unmatchedTrip {
				tripIDs = append(tripIDs, it.episode.episodeID)
				tripClosingIDs = append(tripClosingIDs, it.closingID)
				tripTimes = append(tripTimes, it.episode.lastReportedAt)
				tripReasons = append(tripReasons, it.reason)
			} else {
				stopIDs = append(stopIDs, it.episode.episodeID)
				stopClosingIDs = append(stopClosingIDs, it.closingID)
				stopTimes = append(stopTimes, it.episode.lastReportedAt)
				stopReasons = append(stopReasons, it.reason)
			}
		}
		if len(stopIDs) > 0 {
			if _, err := q.CloseUnmatchedStopEpisodes(ctx, dbgen.CloseUnmatchedStopEpisodesParams{
				EpisodeIds:               stopIDs,
				ClosingResponseAgencyIds: stopClosingIDs,
				CloseReasons:             stopReasons,
				LastReportedAts:          stopTimes,
			}); err != nil {
				return fmt.Errorf("close unmatched-stop episodes: %w", err)
			}
		}
		if len(tripIDs) > 0 {
			if _, err := q.CloseUnmatchedTripEpisodes(ctx, dbgen.CloseUnmatchedTripEpisodesParams{
				EpisodeIds:               tripIDs,
				ClosingResponseAgencyIds: tripClosingIDs,
				CloseReasons:             tripReasons,
				LastReportedAts:          tripTimes,
			}); err != nil {
				return fmt.Errorf("close unmatched-trip episodes: %w", err)
			}
		}
	}
	return nil
}

// closeEpisode closes an open episode against closingID. last_reported_at is
// the time held in memory, so a closed episode is always exact.
func closeEpisode(ctx context.Context, q *dbgen.Queries, episode *openEpisode, closingID int64, reason string) error {
	return batchCloseEpisodes(ctx, q, []closeEpisodeItem{
		{episode: episode, closingID: closingID, reason: reason},
	})
}

// linkOpenedMetadata is trigger 1 for either kind.
func linkOpenedMetadata(ctx context.Context, q *dbgen.Queries, version staticVersion, episode *openEpisode, key unmatchedKey, stops *staticStopIndex, trips *staticTripIndex, schemeEnsured *bool) error {
	switch key.kind {
	case unmatchedTrip:
		lookup, ok := trips.lookup(version, key.agencyID, key.id)
		if !ok {
			return nil
		}
		return linkOpenedTripMetadata(ctx, q, version.id, episode, tripFactsFor(lookup))
	default:
		if !stops.matches(version, key.agencyID) {
			return nil
		}
		stop, found := stops.lookup(key.agencyID, key.id)
		return linkOpenedEpisodeMetadata(ctx, q, version.id, episode, stop, found, schemeEnsured)
	}
}

// countFor returns a count from a response map, or nil when the map has no
// key for the agency. A negative count, which the schema rejects, is nil too.
func countFor(counts map[string]int, agencyID string) *int32 {
	n, ok := counts[agencyID]
	if !ok || n < 0 {
		return nil
	}
	v := int32(n)
	return &v
}

// saveLastReported writes the in-memory last_reported_at of episodes, one
// statement per kind, and returns the number of rows updated.
func saveLastReported(ctx context.Context, q *dbgen.Queries, episodes []*openEpisode) (int64, error) {
	var stopIDs, tripIDs []int64
	var stopTimes, tripTimes []time.Time
	for _, episode := range episodes {
		if episode.kind == unmatchedTrip {
			tripIDs = append(tripIDs, episode.episodeID)
			tripTimes = append(tripTimes, episode.lastReportedAt)
		} else {
			stopIDs = append(stopIDs, episode.episodeID)
			stopTimes = append(stopTimes, episode.lastReportedAt)
		}
	}
	var saved int64
	if len(stopIDs) > 0 {
		rows, err := q.SaveUnmatchedStopLastReported(ctx, dbgen.SaveUnmatchedStopLastReportedParams{
			EpisodeIds:     stopIDs,
			LastReportedAt: stopTimes,
		})
		if err != nil {
			return 0, fmt.Errorf("save last_reported_at of %d unmatched-stop episodes: %w", len(stopIDs), err)
		}
		saved += rows
	}
	if len(tripIDs) > 0 {
		rows, err := q.SaveUnmatchedTripLastReported(ctx, dbgen.SaveUnmatchedTripLastReportedParams{
			EpisodeIds:     tripIDs,
			LastReportedAt: tripTimes,
		})
		if err != nil {
			return 0, fmt.Errorf("save last_reported_at of %d unmatched-trip episodes: %w", len(tripIDs), err)
		}
		saved += rows
	}
	return saved, nil
}

// CloseServer closes the open episodes of a server that left the
// configuration as agency_removed, each against its agency's last complete
// observation, then drops the server from memory. app.OnConfigUpdated calls
// it before the server's other state is removed. It is the live counterpart
// of ReconcileRemovedServers, so a server removed while Watchdog runs ends up
// the same as one removed while it was down (#475). It reports whether the
// server is gone from memory: when the load or the close write fails the
// entry stays, open in the database too, so the next config update retries.
func (h *HistoryService) CloseServer(ctx context.Context, baseURL string) bool {
	if h == nil || h.pool == nil || h.unmatched == nil {
		return true
	}
	baseURL = utils.SanitizeServerURL(baseURL)
	entry, ok := h.unmatched.lookup(baseURL)
	if !ok {
		return true
	}
	if !h.closeServerEntry(ctx, baseURL, entry) {
		return false
	}
	h.unmatched.removeEntry(baseURL, entry)
	return true
}

func (h *HistoryService) closeServerEntry(ctx context.Context, baseURL string, entry *serverEpisodes) bool {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	// Record what the server's last polls changed before closing the rest,
	// so those changes keep their own times.
	if !h.drainPendingLocked(ctx, baseURL, entry) {
		return false
	}
	// An entry left unloaded by a failed write may hold episodes the
	// database already closed; reload before closing.
	if !entry.loaded && !h.loadOpenEpisodes(ctx, entry.server, baseURL, entry, time.Now().UTC()) {
		return false
	}
	return h.closeRemovedAgenciesLocked(ctx, entry, nil)
}

// FlushAgencies closes the open episodes of a server's agencies that are no
// longer configured, then drops them from memory. app.OnConfigUpdated calls
// it for a base URL that stays configured while some of its agency-mode
// entries are removed: no poll records those agencies any more, so their
// episodes would otherwise stay in memory for good. Closing the rows, not
// just saving last_reported_at, keeps a later reload from loading them back
// (#438). An episode leaves memory only once its close is on disk: when the
// write fails the row is still open in the database, so the episode stays
// here for the next config update to retry, and a restart reloads it either
// way. It reports whether the drain, load, and close succeeded.
func (h *HistoryService) FlushAgencies(ctx context.Context, baseURL string, keep map[string]bool) bool {
	if h == nil || h.pool == nil || h.unmatched == nil {
		return true
	}
	sanitizedURL := utils.SanitizeServerURL(baseURL)
	entry, ok := h.unmatched.lookup(sanitizedURL)
	if !ok {
		return true
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if !h.drainPendingLocked(ctx, sanitizedURL, entry) {
		return false
	}
	if !entry.loaded && !h.loadOpenEpisodes(ctx, entry.server, sanitizedURL, entry, time.Now().UTC()) {
		return false
	}
	return h.closeRemovedAgenciesLocked(ctx, entry, keep)
}

// ReconcileConfiguredAgencies is FlushAgencies for a server that may not have
// been polled yet: it loads the server's open episodes from the database
// first. main calls it at startup, because an agency removed while Watchdog
// was down leaves its episodes open in the database, and a --config-file
// deployment has no refresh loop to close them later (#438). It reports
// whether the load and every close succeeded.
func (h *HistoryService) ReconcileConfiguredAgencies(ctx context.Context, server models.ObaServer, keep map[string]bool) bool {
	if h == nil || h.pool == nil || h.unmatched == nil {
		return true
	}
	baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
	if baseURL == "" {
		return true
	}
	entry := h.unmatched.forServer(baseURL, server)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.server = server
	if !h.drainPendingLocked(ctx, baseURL, entry) {
		return false
	}
	if !entry.loaded && !h.loadOpenEpisodes(ctx, server, baseURL, entry, time.Now().UTC()) {
		return false
	}
	return h.closeRemovedAgenciesLocked(ctx, entry, keep)
}

// ReconcileRemovedServers closes persisted episodes for servers that left the
// configuration and have no in-memory history entry: removed while Watchdog
// was down, or a server-scoped server removed before any poll or static
// publication of it succeeded since the restart. Servers already tracked in
// memory are skipped here so CloseServer remains responsible for draining their
// pending polls and keeping the entry if a write fails; any entry created by
// this pass is removed on failure too so the next startup retry tries again.
// It reports whether every untracked removed server was listed and closed, so
// the caller can retry a pass that a database failure cut short (#475).
func (h *HistoryService) ReconcileRemovedServers(ctx context.Context, servers []models.ObaServer) bool {
	if h == nil || h.pool == nil || len(servers) == 0 {
		return true
	}
	configuredURLs := make([]string, 0, len(servers))
	for _, server := range servers {
		if baseURL := utils.SanitizeServerURL(server.ObaBaseURL); baseURL != "" {
			configuredURLs = append(configuredURLs, baseURL)
		}
	}
	if len(configuredURLs) == 0 {
		return true
	}
	loadCtx, loadCancel := context.WithTimeout(ctx, writeTimeout)
	removed, err := dbgen.New(h.pool).ListRemovedServersWithOpenUnmatchedEpisodes(loadCtx, configuredURLs)
	loadCancel()
	if err != nil {
		reportWriteFailure(h.logger, unmatchedLoadStep, writeTags{}, fmt.Errorf("list removed servers with open unmatched episodes: %w", err))
		return false
	}
	ok := true
	for _, server := range removed {
		baseURL := utils.SanitizeServerURL(server.NormalizedBaseUrl)
		if _, found := h.unmatched.lookup(baseURL); found {
			// Leave tracked servers to CloseServer so their buffered polls are
			// neither discarded nor retried redundantly within the same refresh.
			continue
		}
		if !h.ReconcileConfiguredAgencies(ctx, models.ObaServer{
			ObaBaseURL: server.NormalizedBaseUrl,
			ServerName: server.DisplayName,
		}, nil) {
			ok = false
		}
		// Drop the entry this pass created, also after a failure. Otherwise the
		// next startup retry skips the server as tracked.
		if entry, found := h.unmatched.lookup(baseURL); found {
			h.unmatched.removeEntry(baseURL, entry)
		}
	}
	return ok
}

// closeRemovedAgenciesLocked closes entry's open episodes whose agency is not
// in keep, each against its agency's last complete observation. Entry must be
// locked and loaded. Departures are processed in bounded batches so large
// backlogs do not exceed writeTimeout. Committed batches leave memory
// immediately; if a write fails, entry is marked unloaded so the next pass
// reloads the remaining state from the database before trusting memory.
// It reports whether every batch committed.
func (h *HistoryService) closeRemovedAgenciesLocked(ctx context.Context, entry *serverEpisodes, keep map[string]bool) bool {
	var departures []removedDeparture
	for key, episode := range entry.open {
		if !keep[key.agencyID] {
			departures = append(departures, removedDeparture{key: key, episode: episode})
		}
	}
	if len(departures) == 0 {
		return true
	}
	sort.Slice(departures, func(i, j int) bool {
		return departures[i].key.less(departures[j].key)
	})

	agencyLastReported := make(map[int64]time.Time)
	for _, dep := range departures {
		if dep.episode.lastReportedAt.After(agencyLastReported[dep.episode.agencyID]) {
			agencyLastReported[dep.episode.agencyID] = dep.episode.lastReportedAt
		}
	}

	for start := 0; start < len(departures); start += unmatchedCloseBatchSize {
		if ctx.Err() != nil {
			entry.loaded = false
			return false
		}
		end := start + unmatchedCloseBatchSize
		if end > len(departures) {
			end = len(departures)
		}
		batch := departures[start:end]

		batchEpisodes := make([]*openEpisode, len(batch))
		for i, dep := range batch {
			batchEpisodes[i] = dep.episode
		}

		batchCtx, batchCancel := context.WithTimeout(ctx, writeTimeout)
		committed := h.write(batchCtx, unmatchedFlushStep, publicationTags(entry.server), func(q *dbgen.Queries) error {
			serverID, err := ensureServer(batchCtx, q, entry.server, h.resolver)
			if err != nil {
				return err
			}
			return closeDisappearedAgencyEpisodes(batchCtx, q, serverID, batchEpisodes, agencyLastReported, closeReasonAgencyRemoved)
		})
		batchCancel()

		if !committed {
			entry.loaded = false
			return false
		}

		for _, dep := range batch {
			delete(entry.open, dep.key)
		}
	}

	return true
}

// ptr returns a pointer to v, for nullable query parameters.
func ptr[T any](v T) *T { return &v }

// closeDisappearedAgencyEpisodes closes episodes whose agency no longer has
// complete responses, grouping them by agency so each agency's episodes close
// against one shared closing response. When agencyLastReported is provided,
// each agency's closing response is picked using the newest last_reported_at
// across all departures of that agency (#487).
func closeDisappearedAgencyEpisodes(ctx context.Context, q *dbgen.Queries, serverID int64, episodes []*openEpisode, agencyLastReported map[int64]time.Time, reason string) error {
	byAgency := make(map[int64][]*openEpisode)
	var order []int64
	for _, episode := range episodes {
		if _, ok := byAgency[episode.agencyID]; !ok {
			order = append(order, episode.agencyID)
		}
		byAgency[episode.agencyID] = append(byAgency[episode.agencyID], episode)
	}
	for _, agencyID := range order {
		group := byAgency[agencyID]
		lastReported := agencyLastReported[agencyID]
		if lastReported.IsZero() {
			for _, episode := range group {
				if episode.lastReportedAt.After(lastReported) {
					lastReported = episode.lastReportedAt
				}
			}
		}
		closingID, err := disappearanceClosingResponse(ctx, q, serverID, agencyID, lastReported)
		if err != nil {
			return err
		}
		var closeItems []closeEpisodeItem
		for _, episode := range group {
			closeItems = append(closeItems, closeEpisodeItem{
				episode:   episode,
				closingID: closingID,
				reason:    reason,
			})
		}
		if err := batchCloseEpisodes(ctx, q, closeItems); err != nil {
			return fmt.Errorf("close %s disappeared agency episodes (%s): %w", reason, group[0].kind, err)
		}
	}
	return nil
}

// disappearanceClosingResponse picks the response an agency's episodes close
// against: the newest complete response stored for it, unless a later poll
// still reported one of the closing IDs. Such a poll was a complete
// observation — last_reported_at advances only when the agency's response is
// complete and reports the ID — that quiet polls never store, so it is
// recorded now and the episodes close against it. Without that, closed_at
// (the closing response's time) could precede an episode's last_reported_at.
func disappearanceClosingResponse(ctx context.Context, q *dbgen.Queries, serverID, agencyID int64, newestLastReported time.Time) (int64, error) {
	last, err := q.GetLastCompleteResponseAgency(ctx, agencyID)
	if err != nil {
		return 0, fmt.Errorf("last complete response of agency %d: %w", agencyID, err)
	}
	if !newestLastReported.After(last.ObservedAt) {
		return last.ResponseAgencyID, nil
	}
	responseID, err := q.InsertOBAMetricsResponse(ctx, dbgen.InsertOBAMetricsResponseParams{
		ServerID:   serverID,
		ObservedAt: newestLastReported,
	})
	if err != nil {
		return 0, fmt.Errorf("record the last complete observation of agency %d: %w", agencyID, err)
	}
	closingID, err := q.InsertOBAMetricsResponseAgency(ctx, dbgen.InsertOBAMetricsResponseAgencyParams{
		ResponseID:       responseID,
		AgencyID:         agencyID,
		ResponseComplete: true,
	})
	if err != nil {
		return 0, fmt.Errorf("record the last complete observation of agency %d: %w", agencyID, err)
	}
	return closingID, nil
}

// Flush saves the last_reported_at of every open episode. main calls it on
// clean shutdown, after collection has stopped.
func (h *HistoryService) Flush(ctx context.Context) {
	if h == nil || h.pool == nil || h.unmatched == nil {
		return
	}
	for _, entry := range h.unmatched.all() {
		h.flushEntry(ctx, entry)
	}
}

// flushEntry saves the in-memory last_reported_at of entry's open episodes.
// It also runs for an entry left unloaded by a failed write: memory may then
// hold an episode the database already closed, but the save only updates
// open episodes and only moves a time forward, so that is harmless, while
// skipping it would lose up to the save interval of last_reported_at.
func (h *HistoryService) flushEntry(ctx context.Context, entry *serverEpisodes) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	// Pending polls are lost on exit, so try them once more first. When
	// that fails, the save below still keeps what memory holds.
	h.drainPendingLocked(ctx, utils.SanitizeServerURL(entry.server.ObaBaseURL), entry)
	if len(entry.open) == 0 {
		return
	}
	episodes := make([]*openEpisode, 0, len(entry.open))
	for _, episode := range entry.open {
		episodes = append(episodes, episode)
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var savedRows int64
	if h.write(ctx, unmatchedFlushStep, publicationTags(entry.server), func(q *dbgen.Queries) error {
		var err error
		savedRows, err = saveLastReported(ctx, q, episodes)
		return err
	}) {
		entry.savedAt = latestReported(episodes)
		if savedRows < int64(len(episodes)) {
			entry.loaded = false
		}
	}
}

func latestReported(episodes []*openEpisode) time.Time {
	var latest time.Time
	for _, episode := range episodes {
		if episode.lastReportedAt.After(latest) {
			latest = episode.lastReportedAt
		}
	}
	return latest
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

type coveredEpisode struct {
	key     unmatchedKey
	episode *openEpisode
}

type pendingMetadata struct {
	key       unmatchedKey
	episode   *openEpisode
	stop      preparedStop
	tripFacts tripFacts
}

// recordMetadataForVersion is trigger 2: for each open episode the new
// version covers, stop or trip, write a metadata row when the static facts
// differ from the episode's newest linked row (or it has none).
func (h *HistoryService) recordMetadataForVersion(ctx context.Context, server models.ObaServer, versionID int64) {
	if h == nil || h.pool == nil {
		return
	}
	h.recordMetadataWithDB(ctx, h.pool, server, versionID)
}

// metadataSyncTimeout caps the total time trigger 2 can spend writing batches
// while holding entry.mu so a slow-but-succeeding database cannot stall
// unmatched-episode recording indefinitely.
const metadataSyncTimeout = 30 * time.Second

func (h *HistoryService) recordMetadataWithDB(ctx context.Context, db txBeginner, server models.ObaServer, versionID int64) {
	h.recordMetadataWithTimeout(ctx, db, server, versionID, metadataSyncTimeout)
}

func (h *HistoryService) recordMetadataWithTimeout(ctx context.Context, db txBeginner, server models.ObaServer, versionID int64, overallTimeout time.Duration) {
	if h == nil || db == nil || ctx.Err() != nil {
		return
	}
	baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
	if baseURL == "" {
		return
	}

	entry := h.unmatched.forServer(baseURL, server)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if !entry.loaded && !h.loadOpenEpisodes(ctx, server, baseURL, entry, time.Now().UTC()) {
		return
	}

	var episodes []coveredEpisode
	for key, episode := range entry.open {
		// An agency-scoped version covers only its own agency.
		if server.IsServerScoped() || key.agencyID == server.AgencyID {
			episodes = append(episodes, coveredEpisode{key: key, episode: episode})
		}
	}
	if len(episodes) == 0 {
		return
	}
	sort.Slice(episodes, func(i, j int) bool { return episodes[i].key.less(episodes[j].key) })

	version, ok := h.static.currentVersion(server.ServerKey())
	if !ok || version.id != versionID {
		// A newer publication replaced this one and runs its own trigger.
		return
	}
	// Resolve GTFS stop/trip facts outside database transactions so large
	// static indexes are never built while holding a write transaction open.
	pending := h.prepareMetadataForVersion(server, version, episodes)
	if len(pending) == 0 {
		return
	}

	batchCtx, cancel := context.WithTimeout(ctx, overallTimeout)
	defer cancel()
	for start := 0; start < len(pending); start += unmatchedMetadataBatchSize {
		if batchCtx.Err() != nil {
			if h.logger != nil {
				h.logger.Warn("Trigger 2 metadata sync stopped before completing all batches",
					"server_name", server.ServerName,
					"remaining", len(pending)-start,
					"error", batchCtx.Err(),
				)
			}
			return
		}
		current, ok := h.static.currentVersion(server.ServerKey())
		if !ok || current.id != versionID {
			// A newer publication replaced this one and runs its own trigger.
			return
		}
		end := min(start+unmatchedMetadataBatchSize, len(pending))
		if !h.writeMetadataBatch(batchCtx, db, server, versionID, pending[start:end]) {
			return
		}
	}
}

func (h *HistoryService) prepareMetadataForVersion(server models.ObaServer, version staticVersion, episodes []coveredEpisode) []pendingMetadata {
	stops := newStaticStopIndex(h.staticStore, server)
	trips := h.newStaticTripIndex(server)
	pending := make([]pendingMetadata, 0, len(episodes))
	for _, c := range episodes {
		switch c.key.kind {
		case unmatchedTrip:
			lookup, ok := trips.lookup(version, c.key.agencyID, c.key.id)
			if !ok {
				continue
			}
			pending = append(pending, pendingMetadata{
				key:       c.key,
				episode:   c.episode,
				tripFacts: tripFactsFor(lookup),
			})
		default:
			prepared, ok := stops.prepare(version, c.key.agencyID, c.key.id)
			if !ok {
				continue
			}
			pending = append(pending, pendingMetadata{
				key:     c.key,
				episode: c.episode,
				stop:    prepared,
			})
		}
	}
	return pending
}

func (h *HistoryService) writeMetadataBatch(ctx context.Context, db txBeginner, server models.ObaServer, versionID int64, batch []pendingMetadata) bool {
	batchCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()

	return write(batchCtx, db, h.logger, unmatchedMetadataStep, publicationTags(server), func(q *dbgen.Queries) error {
		schemeEnsured := false
		for _, item := range batch {
			var err error
			switch item.key.kind {
			case unmatchedTrip:
				err = recordTripMetadataFacts(batchCtx, q, versionID, item.episode, item.key.id, item.tripFacts)
			default:
				err = recordStopMetadataFacts(batchCtx, q, versionID, item.episode, item.key.id, item.stop, &schemeEnsured)
			}
			if err != nil {
				return fmt.Errorf("server %q: %w", server.ServerName, err)
			}
		}
		return nil
	})
}
