package history

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/jackc/pgx/v5/pgtype"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/metrics"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// Steps name these writes in logs, Sentry and the write failure counter.
const (
	vehicleAnomalyStep            = "vehicle_anomalies"
	vehicleAnomalyLoadStep        = "vehicle_anomaly_load"
	vehicleAnomalyRuleVersionStep = "vehicle_anomaly_rule_versions"
	vehicleAnomalyFlushStep       = "vehicle_anomaly_flush"
)

// Evidence roles link evidence to an episode.
const (
	evidenceOpening          = "opening"
	evidenceMeaningfulChange = "meaningful_change"
	evidenceResolution       = "resolution"
)

// Rule logic versions are bumped per anomaly type whenever a rule's detection
// logic changes, so a new vehicle_anomaly_rule_version row is recorded.
const (
	staleSourceTimestampRuleLogicVersion int32 = 3
	invalidCoordinateRuleLogicVersion    int32 = 1
	stoppedOutOfBoundsRuleLogicVersion   int32 = 1
	invalidTimestampRuleLogicVersion     int32 = 1
)

// defaultRuleLogicVersion returns the compiled-in rule logic version for an
// anomaly type.
func defaultRuleLogicVersion(anomaly vehicleAnomalyType) int32 {
	switch anomaly {
	case anomalyStaleSourceTimestamp:
		return staleSourceTimestampRuleLogicVersion
	case anomalyInvalidCoordinate:
		return invalidCoordinateRuleLogicVersion
	case anomalyStoppedOutOfBounds:
		return stoppedOutOfBoundsRuleLogicVersion
	case anomalyInvalidTimestamp:
		return invalidTimestampRuleLogicVersion
	default:
		return 1
	}
}

// logicVersion returns the logic version for an anomaly type, using ruleLogicVersion
// when set, or defaultRuleLogicVersion otherwise.
func (h *HistoryService) logicVersion(anomaly vehicleAnomalyType) int32 {
	if h != nil && h.ruleLogicVersion != nil {
		return h.ruleLogicVersion(anomaly)
	}
	return defaultRuleLogicVersion(anomaly)
}

// gtfsDateLayout is a GTFS date (YYYYMMDD), the form trip start dates are
// compared and classified in.
const gtfsDateLayout = "20060102"

// legacySourcePrefix marks an endpoint that predates source-keyed endpoints.
// Its stored URL has no query string, so its source cannot be reconstructed;
// the endpoint ID keeps episodes of different legacy endpoints apart until
// they are closed as superseded under D11.
const legacySourcePrefix = "legacy:"

func legacySource(endpointID int64) string {
	return fmt.Sprintf("%s%d", legacySourcePrefix, endpointID)
}

// vehicleFacts is what a vehicle's evidence row records beyond the rule
// inputs.
type vehicleFacts struct {
	vehicle      remoteGtfs.Vehicle
	feedEntityID string
	// latitude and longitude are the raw values, kept even when invalid.
	latitude  *float64
	longitude *float64
	// agency is the attributed agency entry; it is the zero value when
	// attributionReason is set.
	agency            models.ObaServer
	attributionReason gtfs.AttributionFailureReason
	// computedSpeedMps and speedDiscrepancyRatio are what the telemetry pass
	// computed for the vehicle this tick, nil when it computed none.
	computedSpeedMps      *float64
	speedDiscrepancyRatio *float64
	// boxVersionID is the bounding box version the vehicle was checked
	// against, read when it was checked. It is nil when no box applied or the
	// box's version is not recorded.
	boxVersionID *int64
}

// serverVehicleEpisodes is one server's open episodes. mu serializes every
// change to them, from every entry on the server.
type serverVehicleEpisodes struct {
	mu     sync.Mutex
	server models.ObaServer
	loaded bool
	open   map[vehicleEpisodeKey]*openVehicleEpisode
	// sightings outlives a reload: it is memory-only information the
	// database cannot restore.
	sightings map[vehicleSightingKey]vehicleSighting
	// savedAt is when the open episodes' last_reported_at was last written,
	// measured with the snapshots' observation times.
	savedAt time.Time
	// saveRetry is set when a write that saved last_reported_at failed, so
	// the next snapshot saves again instead of waiting for the next interval.
	saveRetry bool
}

// openVehicleEpisodes holds every server's open episodes, keyed by the
// sanitized base URL. The database allows one open episode per vehicle and
// type, and a vehicle belongs to a feed source of a server, not to an agency,
// so every entry on a base URL shares one set: agency-mode entries that share
// a feed source, and a server-scoped entry alongside them, see the same episode.
type openVehicleEpisodes struct {
	mu      sync.Mutex
	entries map[string]*serverVehicleEpisodes
}

func newOpenVehicleEpisodes() *openVehicleEpisodes {
	return &openVehicleEpisodes{entries: make(map[string]*serverVehicleEpisodes)}
}

// forServer returns the server's open episodes, creating an unloaded set if
// needed.
func (o *openVehicleEpisodes) forServer(baseURL string, server models.ObaServer) *serverVehicleEpisodes {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, ok := o.entries[baseURL]
	if !ok {
		entry = &serverVehicleEpisodes{
			server:    server,
			open:      make(map[vehicleEpisodeKey]*openVehicleEpisode),
			sightings: make(map[vehicleSightingKey]vehicleSighting),
		}
		o.entries[baseURL] = entry
	}
	return entry
}

// lookup returns the server's entry without creating one.
func (o *openVehicleEpisodes) lookup(baseURL string) (*serverVehicleEpisodes, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, ok := o.entries[baseURL]
	return entry, ok
}

// remove drops the server's entry and returns it, if there was one.
func (o *openVehicleEpisodes) remove(baseURL string) (*serverVehicleEpisodes, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, ok := o.entries[baseURL]
	delete(o.entries, baseURL)
	return entry, ok
}

// baseURLs returns the sanitized base URLs holding open episodes, sorted, so
// closes are written in a deterministic order.
func (o *openVehicleEpisodes) baseURLs() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	urls := make([]string, 0, len(o.entries))
	for url := range o.entries {
		urls = append(urls, url)
	}
	sort.Strings(urls)
	return urls
}

func (o *openVehicleEpisodes) all() []*serverVehicleEpisodes {
	o.mu.Lock()
	defer o.mu.Unlock()
	entries := make([]*serverVehicleEpisodes, 0, len(o.entries))
	for _, entry := range o.entries {
		entries = append(entries, entry)
	}
	return entries
}

// dropEpisodes removes the given episode IDs from the in-memory cache.
func (o *openVehicleEpisodes) dropEpisodes(deletedIDs []int64) {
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
			if deleted[ep.episodeID] {
				delete(entry.open, key)
			}
		}
		entry.mu.Unlock()
	}
}

// vehicleRuleVersions holds the anomaly type IDs and the rule version in
// effect for each type. It is filled once, before the first episode opens.
type vehicleRuleVersions struct {
	mu        sync.Mutex
	ready     bool
	typeIDs   map[vehicleAnomalyType]int16
	versionID map[vehicleAnomalyType]int64
}

// vehicleRuleSettings is one type's rule as Watchdog currently applies it.
type vehicleRuleSettings struct {
	logicVersion              int32
	staleAgeThresholdSeconds  *int32
	versionName               string
	reportedSpeedThresholdMps *float64
}

// ruleSettings returns the rule each type is applied with.
func (h *HistoryService) ruleSettings(anomaly vehicleAnomalyType, threshold time.Duration) vehicleRuleSettings {
	version := h.logicVersion(anomaly)
	settings := vehicleRuleSettings{logicVersion: version, versionName: fmt.Sprintf("logic %d", version)}
	if anomaly == anomalyStaleSourceTimestamp {
		seconds := int32(threshold / time.Second)
		settings.staleAgeThresholdSeconds = &seconds
		settings.versionName = fmt.Sprintf("logic %d, stale > %ds", version, seconds)
	}
	return settings
}

// sameRule reports whether the newest stored rule version matches settings.
func sameRule(row dbgen.ListNewestVehicleAnomalyRuleVersionsRow, settings vehicleRuleSettings) bool {
	return row.RuleLogicVersion == settings.logicVersion &&
		equalPtr(row.StaleAgeThresholdSeconds, settings.staleAgeThresholdSeconds) &&
		equalPtr(row.ReportedSpeedThresholdMps, settings.reportedSpeedThresholdMps)
}

// SetFetchInterval sets the collection interval the stale threshold is
// derived from. app.New calls it once, before collection starts.
func (h *HistoryService) SetFetchInterval(interval time.Duration) {
	h.fetchInterval = interval
}

// RecordVehiclePositions records the vehicle anomalies of one realtime
// snapshot for one server. server, agencies and attributor are the ones the
// vehicle passes used; boxes and lastSeen are the bounding box and
// last-seen stores they read and wrote.
//
// Call it only after a successful realtime fetch. A snapshot that opens,
// closes and adds evidence to nothing does not touch the database, unless the
// 10-minute save of last_reported_at is due.
func (h *HistoryService) RecordVehiclePositions(ctx context.Context, server models.ObaServer, snapshot *models.RealtimeData, attributor metrics.VehicleAttributor, boxes *geo.BoundingBoxStore, lastSeen *metrics.VehicleLastSeen) {
	if h == nil || h.pool == nil || snapshot == nil {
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

	entry := h.vehicles.forServer(baseURL, server)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	if !entry.loaded && !h.loadOpenVehicleEpisodes(ctx, server, baseURL, entry, snapshot.ObservationAt) {
		return
	}
	// Rule versions are recorded at the first recording after startup, even
	// one that only closes episodes, so the database always holds the rules
	// this process applies.
	threshold := staleThreshold(h.fetchInterval)
	if !h.ensureRuleVersions(ctx, server, threshold) {
		return
	}

	// Read the static version together with the observations, so evidence
	// cites the version current when the vehicle was judged.
	var staticVersionID *int64
	if version, ok := h.static.currentVersion(server.ServerKey()); ok {
		staticVersionID = &version.id
	}
	feeds, observations, skippedIDs := vehicleObservations(server, snapshot, vehicleJudges{attributor: attributor, boxes: boxes, boxVersion: h.static.box, lastSeen: lastSeen})
	if len(skippedIDs) > 0 {
		h.logger.Warn("Skipped vehicles in investigation history: PostgreSQL cannot store their IDs",
			"server_name", server.ServerName,
			"agency_id", server.AgencyID,
			"count", len(skippedIDs),
			"first_vehicle_id", strconv.QuoteToASCII(skippedIDs[0]))
	}
	plan := planVehicleAnomalies(entry.open, entry.sightings, feeds, observations, threshold)
	observedAt := snapshot.ObservationAt
	for _, key := range plan.still {
		entry.open[key].reportedAt(observedAt)
	}
	// others are the episodes that were open before this snapshot and stay
	// open; the 10-minute save covers them.
	others := remainingVehicleEpisodes(entry.open, plan.closes)
	saveDue := len(others) > 0 && (entry.saveRetry || observedAt.Sub(entry.savedAt) >= lastReportedSaveInterval)
	if plan.empty() && !saveDue {
		noteSightings(entry, feeds, observations)
		return
	}

	var (
		opened    map[vehicleEpisodeKey]*openVehicleEpisode
		savedRows int64
	)
	committed := h.write(ctx, vehicleAnomalyStep, publicationTags(server), func(q *dbgen.Queries) error {
		var err error
		if !plan.empty() {
			opened, err = h.recordVehicleEpisodeChanges(ctx, q, server, plan, entry.open, feeds, staticVersionID)
			if err != nil {
				return err
			}
		}
		if saveDue {
			savedRows, err = saveVehicleLastReported(ctx, q, others)
		}
		return err
	})
	if !committed && plan.empty() {
		// Only the save failed. It changes no episode, so memory is still
		// right whether or not the commit reached the database.
		entry.saveRetry = true
		noteSightings(entry, feeds, observations)
		return
	}
	if !committed {
		// The commit may have reached the database even though the client
		// saw an error, so memory can no longer be trusted: reload on the
		// next snapshot, which then records any difference with its own data.
		entry.loaded = false
		entry.saveRetry = entry.saveRetry || saveDue
		return
	}
	entry.saveRetry = false
	// With no other episode open, everything open now was written exactly, so
	// the save clock restarts too.
	if (saveDue || len(others) == 0) && observedAt.After(entry.savedAt) {
		entry.savedAt = observedAt
	}
	for key, episode := range opened {
		entry.open[key] = episode
	}
	for _, change := range plan.changes {
		episode := entry.open[change.key]
		episode.tripID = change.observation.tripID
		episode.tripStartDate = change.observation.tripStartDate
	}
	for _, closed := range plan.closes {
		delete(entry.open, closed.key)
	}
	noteSightings(entry, feeds, observations)
	// Retention may have deleted an episode memory still holds. Reload, so the
	// next snapshot opens a new one if the vehicle is still reported.
	if saveDue && savedRows < int64(len(others)) {
		entry.loaded = false
	}
}

// remainingVehicleEpisodes returns the open episodes that closes leaves open.
func remainingVehicleEpisodes(open map[vehicleEpisodeKey]*openVehicleEpisode, closes []vehicleEpisodeClose) []*openVehicleEpisode {
	closing := make(map[vehicleEpisodeKey]bool, len(closes))
	for _, c := range closes {
		closing[c.key] = true
	}
	remaining := make([]*openVehicleEpisode, 0, len(open))
	for key, episode := range open {
		if !closing[key] {
			remaining = append(remaining, episode)
		}
	}
	return remaining
}

// saveVehicleLastReported writes the in-memory last_reported_at of episodes
// in one statement and returns the number of rows updated.
func saveVehicleLastReported(ctx context.Context, q *dbgen.Queries, episodes []*openVehicleEpisode) (int64, error) {
	ids := make([]int64, 0, len(episodes))
	times := make([]time.Time, 0, len(episodes))
	for _, episode := range episodes {
		ids = append(ids, episode.episodeID)
		times = append(times, episode.lastReportedAt)
	}
	rows, err := q.SaveVehicleAnomalyLastReported(ctx, dbgen.SaveVehicleAnomalyLastReportedParams{
		EpisodeIds:     ids,
		LastReportedAt: times,
	})
	if err != nil {
		return 0, fmt.Errorf("save last_reported_at of %d vehicle-anomaly episodes: %w", len(ids), err)
	}
	return rows, nil
}

// flushVehicleEntry saves the in-memory last_reported_at of entry's open
// episodes. As in flushEntry, it also runs for an entry left unloaded by a
// failed write: the save only updates open episodes and only moves a time
// forward.
func (h *HistoryService) flushVehicleEntry(ctx context.Context, entry *serverVehicleEpisodes) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	episodes := remainingVehicleEpisodes(entry.open, nil)
	if len(episodes) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	h.write(ctx, vehicleAnomalyFlushStep, publicationTags(entry.server), func(q *dbgen.Queries) error {
		_, err := saveVehicleLastReported(ctx, q, episodes)
		return err
	})
}

// sightingRetention is how long a sighting is kept for a vehicle with no
// open episode. Out-of-order responses come from one collection tick, so a
// sighting only needs to outlive that; it is dropped after this so memory
// does not grow with every vehicle ever seen.
const sightingRetention = 10 * time.Minute

// noteSightings records, in memory only, the source and observation time of
// the newest response that reported each vehicle: every vehicle in the raw
// response, including those agency filtering left out of the observations.
// A response older than a vehicle's sighting leaves it alone.
func noteSightings(entry *serverVehicleEpisodes, feeds []vehicleFeed, observations []vehicleObservation) {
	observed := make(map[string][]string, len(feeds))
	for _, obs := range observations {
		observed[obs.source] = append(observed[obs.source], obs.vehicleID)
	}
	var newest time.Time
	for _, feed := range feeds {
		if feed.observedAt.After(newest) {
			newest = feed.observedAt
		}
		ids := observed[feed.source]
		if feed.reportedVehicleIDs != nil {
			ids = make([]string, 0, len(feed.reportedVehicleIDs))
			for id := range feed.reportedVehicleIDs {
				ids = append(ids, id)
			}
		}
		for _, id := range ids {
			key := vehicleSightingKey{source: feed.source, vehicleID: id}
			if current, ok := entry.sightings[key]; ok && current.newerThan(feed.observedAt) {
				continue
			}
			entry.sightings[key] = vehicleSighting{source: feed.source, observedAt: feed.observedAt}
		}
	}
	pruneSightings(entry, newest)
}

// pruneSightings drops sightings older than sightingRetention whose vehicle
// has no open episode.
func pruneSightings(entry *serverVehicleEpisodes, now time.Time) {
	withEpisode := make(map[vehicleSightingKey]bool, len(entry.open))
	for key := range entry.open {
		withEpisode[vehicleSightingKey{source: key.source, vehicleID: key.vehicleID}] = true
	}
	for key, sighting := range entry.sightings {
		if !withEpisode[key] && now.Sub(sighting.observedAt) > sightingRetention {
			delete(entry.sightings, key)
		}
	}
}

// seedSighting gives a loaded episode's vehicle a sighting from its newest
// evidence, unless memory already holds a newer one. The source is the one the
// episode's endpoint reported, and is empty for legacy rows that predate
// source-scoped endpoints, where it stays unknown.
func seedSighting(entry *serverVehicleEpisodes, key vehicleEpisodeKey, observedAt time.Time) {
	sightingKey := vehicleSightingKey{source: key.source, vehicleID: key.vehicleID}
	if current, ok := entry.sightings[sightingKey]; ok && !current.observedAt.Before(observedAt) {
		return
	}
	entry.sightings[sightingKey] = vehicleSighting{source: key.source, observedAt: observedAt}
}

// loadOpenVehicleEpisodes replaces entry's open episodes with the ones in the
// database. It reports whether it succeeded; on failure entry is unchanged
// and stays unloaded, and the next snapshot tries again. The save clock
// starts at now.
func (h *HistoryService) loadOpenVehicleEpisodes(ctx context.Context, server models.ObaServer, baseURL string, entry *serverVehicleEpisodes, now time.Time) bool {
	rows, err := dbgen.New(h.pool).ListOpenVehicleAnomalyEpisodesForServer(ctx, baseURL)
	if err != nil {
		reportWriteFailure(h.logger, vehicleAnomalyLoadStep, publicationTags(server), fmt.Errorf("load open vehicle anomaly episodes: %w", err))
		return false
	}
	previous := entry.open
	entry.open = make(map[vehicleEpisodeKey]*openVehicleEpisode, len(rows))
	for _, row := range rows {
		source := ""
		if row.FeedSourceKey != nil {
			source = *row.FeedSourceKey
		} else {
			// A pre-upgrade endpoint has no source: its normalized URL does
			// not carry the query string. Use the endpoint ID so two legacy
			// endpoints on one server do not collide in memory.
			source = legacySource(row.EndpointID)
		}
		key := vehicleEpisodeKey{
			source:    source,
			vehicleID: row.ExternalVehicleID,
			anomaly:   vehicleAnomalyType(row.AnomalyCode),
		}
		episode := &openVehicleEpisode{
			episodeID:      row.VehicleAnomalyEpisodeID,
			endpointID:     row.EndpointID,
			lastReportedAt: row.LastReportedAt,
		}
		// A quiet snapshot may have moved the time past the value last
		// saved, so keep the later one when memory holds the same episode.
		if old, ok := previous[key]; ok && old.episodeID == episode.episodeID {
			episode.reportedAt(old.lastReportedAt)
		}
		seedSighting(entry, key, row.ObservedAt)
		if row.TripID != nil {
			episode.tripID = *row.TripID
		}
		if row.TripStartDate.Valid {
			episode.tripStartDate = row.TripStartDate.Time.Format(gtfsDateLayout)
		}
		entry.open[key] = episode
	}
	entry.loaded = true
	entry.savedAt = now
	return true
}

// ensureRuleVersions records the rule version of every anomaly type once per
// process, before the first episode opens. A type gets a new row when its
// newest stored version differs from the rule Watchdog applies now, or when
// it has none. It reports whether the versions are ready.
func (h *HistoryService) ensureRuleVersions(ctx context.Context, server models.ObaServer, threshold time.Duration) bool {
	h.rules.mu.Lock()
	defer h.rules.mu.Unlock()
	if h.rules.ready {
		return true
	}

	typeIDs := make(map[vehicleAnomalyType]int16, len(vehicleAnomalyTypes))
	versionIDs := make(map[vehicleAnomalyType]int64, len(vehicleAnomalyTypes))
	committed := h.write(ctx, vehicleAnomalyRuleVersionStep, publicationTags(server), func(q *dbgen.Queries) error {
		types, err := q.ListVehicleAnomalyTypeIDs(ctx)
		if err != nil {
			return fmt.Errorf("list vehicle anomaly types: %w", err)
		}
		for _, row := range types {
			typeIDs[vehicleAnomalyType(row.AnomalyCode)] = row.AnomalyTypeID
		}
		newest, err := q.ListNewestVehicleAnomalyRuleVersions(ctx)
		if err != nil {
			return fmt.Errorf("list newest vehicle anomaly rule versions: %w", err)
		}
		newestByType := make(map[int16]dbgen.ListNewestVehicleAnomalyRuleVersionsRow, len(newest))
		for _, row := range newest {
			newestByType[row.AnomalyTypeID] = row
		}

		for _, anomaly := range vehicleAnomalyTypes {
			typeID, ok := typeIDs[anomaly]
			if !ok {
				return fmt.Errorf("vehicle anomaly type %q is not in the database", anomaly)
			}
			settings := h.ruleSettings(anomaly, threshold)
			if row, ok := newestByType[typeID]; ok && sameRule(row, settings) {
				versionIDs[anomaly] = row.RuleVersionID
				continue
			}
			id, err := q.InsertVehicleAnomalyRuleVersion(ctx, dbgen.InsertVehicleAnomalyRuleVersionParams{
				AnomalyTypeID:            typeID,
				RuleLogicVersion:         settings.logicVersion,
				VersionName:              settings.versionName,
				WatchdogBuildVersion:     nonEmpty(h.version),
				EffectiveAt:              h.startedAt,
				StaleAgeThresholdSeconds: settings.staleAgeThresholdSeconds,
			})
			if err != nil {
				return fmt.Errorf("insert rule version for %q: %w", anomaly, err)
			}
			versionIDs[anomaly] = id
		}
		return nil
	})
	if !committed {
		return false
	}
	h.rules.typeIDs = typeIDs
	h.rules.versionID = versionIDs
	h.rules.ready = true
	return true
}

// vehicleObservations turns a realtime snapshot into the rules' input. A
// vehicle the snapshot only knows from a trip update, with no position
// entity, is not a position report and is left out, as is a vehicle with no
// ID. A vehicle whose ID PostgreSQL cannot store is left out too, because it
// would fail the write for every vehicle in the snapshot. skippedIDs holds
// those IDs.
func vehicleObservations(server models.ObaServer, snapshot *models.RealtimeData, judges vehicleJudges) (feeds []vehicleFeed, observations []vehicleObservation, skippedIDs []string) {
	feeds = make([]vehicleFeed, 0, len(snapshot.Feeds))
	sourceByFeedID := make(map[string]string, len(snapshot.Feeds))
	for _, feed := range snapshot.Feeds {
		feeds = append(feeds, vehicleFeed{
			feedURL:            feed.FeedURL,
			source:             feed.SourceKey,
			observedAt:         snapshot.ObservationAt,
			fullDataset:        feed.FullDataset,
			sourceTimestamp:    feed.SourceTimestamp,
			payloadHash:        feed.PayloadHash,
			reportedVehicleIDs: feed.ReportedVehicleIDs,
		})
		sourceByFeedID[feed.FeedID] = feed.SourceKey
	}

	observations = make([]vehicleObservation, 0, len(snapshot.Vehicles))
	for _, realtimeVehicle := range snapshot.Vehicles {
		vehicle := realtimeVehicle.Vehicle
		source, ok := sourceByFeedID[realtimeVehicle.FeedID]
		vehicleID := vehicle.GetID().ID
		if !ok || vehicleID == "" || !vehicle.IsEntityInMessage {
			continue
		}
		if !storableText(vehicleID) {
			skippedIDs = append(skippedIDs, vehicleID)
			continue
		}
		observations = append(observations, observeVehicle(server, source, realtimeVehicle, judges))
	}
	return feeds, observations, skippedIDs
}

// observeVehicle judges one vehicle the way trackInvalidVehiclesAndStoppedOutOfBounds
// does: coordinates first, then the agency box when the vehicle is
// attributed and its agency has one, otherwise the server box. A vehicle of a
// separately configured agency is attributed to that agency, but only to close
// its open episodes.
func observeVehicle(server models.ObaServer, source string, realtimeVehicle models.RealtimeVehicle, judges vehicleJudges) vehicleObservation {
	vehicle := realtimeVehicle.Vehicle
	lat, lon, positionReason := geo.VehiclePosition(vehicle)
	agency, attributionReason := judges.attributor.Attribute(vehicle)
	closeOnly := attributionReason == gtfs.AttributionSeparatelyConfigured
	if closeOnly {
		attributionReason = ""
	}

	obs := vehicleObservation{
		closeOnly:      closeOnly,
		source:         source,
		vehicleID:      vehicle.GetID().ID,
		sourceTime:     vehicle.Timestamp,
		positionReason: positionReason,
		stoppedAtStop:  vehicle.CurrentStatus != nil && *vehicle.CurrentStatus == gtfsrt.VehiclePosition_STOPPED_AT,
		facts: vehicleFacts{
			vehicle:           vehicle,
			feedEntityID:      realtimeVehicle.FeedEntityID,
			agency:            agency,
			attributionReason: attributionReason,
		},
	}
	if vehicle.Position != nil {
		obs.facts.latitude = float32Ptr(vehicle.Position.Latitude)
		obs.facts.longitude = float32Ptr(vehicle.Position.Longitude)
	}
	if vehicle.Trip != nil {
		// Compare trips by the ID as it is stored, so an unstorable ID, which
		// is stored as null, does not look like a trip change after a restart.
		if id := storableOrNil(vehicle.Trip.ID.ID); id != nil {
			obs.tripID = *id
		}
		if vehicle.Trip.ID.HasStartDate {
			obs.tripStartDate = vehicle.Trip.ID.StartDate.Format(gtfsDateLayout)
		}
	}

	// This entry's telemetry pass computed no speed for a close-only vehicle;
	// the last-seen entry is the other entry's, possibly from another feed.
	if judges.lastSeen != nil && !closeOnly {
		if seen, ok := judges.lastSeen.Get(judges.attributor.LastSeenKey(agency), realtimeVehicle.FeedID, obs.vehicleID); ok {
			obs.facts.computedSpeedMps = seen.ComputedSpeedMps
			obs.facts.speedDiscrepancyRatio = seen.SpeedDiscrepancyRatio
		}
	}

	boxes := judges.boxes
	if boxes == nil {
		return obs
	}
	boxKey := server.ServerKey()
	if attributionReason == "" && agency.AgencyID != "" {
		agencyKey := models.ServerKey(server.ObaBaseURL, agency.AgencyID)
		if _, ok := boxes.Get(agencyKey); ok {
			boxKey = agencyKey
		}
	}
	if box, ok := boxes.Get(boxKey); ok {
		if id, ok := judges.boxVersion(boxKey); ok {
			obs.facts.boxVersionID = &id
		}
		if positionReason == "" {
			inside := box.Contains(lat, lon)
			obs.insideBox = &inside
		}
	}
	return obs
}

// vehicleJudges are what a vehicle is judged with: the vehicle passes'
// attribution and bounding boxes, the recorded box versions, and the speeds
// the telemetry pass computed.
type vehicleJudges struct {
	attributor metrics.VehicleAttributor
	boxes      *geo.BoundingBoxStore
	boxVersion func(boxKey string) (int64, bool)
	lastSeen   *metrics.VehicleLastSeen
}

// vehicleEvidenceKey identifies the one evidence row a vehicle gets per feed
// response, shared by every episode that tick links to it.
type vehicleEvidenceKey struct {
	source    string
	vehicleID string
}

// vehicleTickWriter writes one plan inside one transaction, creating each
// identity, response and evidence row at most once.
type vehicleTickWriter struct {
	h        *HistoryService
	q        *dbgen.Queries
	server   models.ObaServer
	serverID int64
	feeds    map[string]vehicleFeed
	// needsBox holds the vehicles whose evidence backs a
	// stopped_out_of_bounds episode, so their row records the box version.
	needsBox        map[vehicleEvidenceKey]bool
	staticVersionID *int64

	endpoints map[string]int64
	responses map[string]int64
	vehicles  map[vehicleEvidenceKey]int64
	evidence  map[vehicleEvidenceKey]int64
	agencies  map[string]int64
}

// recordVehicleEpisodeChanges writes the plan's opens, changes and closes. It
// returns the opened episodes, which the caller adds to memory once the
// transaction commits.
func (h *HistoryService) recordVehicleEpisodeChanges(ctx context.Context, q *dbgen.Queries, server models.ObaServer, plan vehicleEpisodePlan, open map[vehicleEpisodeKey]*openVehicleEpisode, feeds []vehicleFeed, staticVersionID *int64) (map[vehicleEpisodeKey]*openVehicleEpisode, error) {
	serverID, err := ensureServer(ctx, q, server, h.resolver)
	if err != nil {
		return nil, err
	}
	w := &vehicleTickWriter{
		h: h, q: q, server: server, serverID: serverID,
		feeds:     make(map[string]vehicleFeed, len(feeds)),
		needsBox:  plan.boxEvidence(),
		endpoints: make(map[string]int64),
		responses: make(map[string]int64),
		vehicles:  make(map[vehicleEvidenceKey]int64),
		evidence:  make(map[vehicleEvidenceKey]int64),
		agencies:  make(map[string]int64),

		staticVersionID: staticVersionID,
	}
	for _, feed := range feeds {
		w.feeds[feed.source] = feed
	}

	opened := make(map[vehicleEpisodeKey]*openVehicleEpisode, len(plan.opens))
	for _, o := range plan.opens {
		episode, err := w.open(ctx, o)
		if err != nil {
			return nil, err
		}
		opened[o.key] = episode
	}
	for _, change := range plan.changes {
		if err := w.link(ctx, open[change.key].episodeID, change.key, change.observation, evidenceMeaningfulChange); err != nil {
			return nil, err
		}
	}
	for _, c := range plan.closes {
		if err := w.close(ctx, open[c.key], c); err != nil {
			return nil, err
		}
	}
	return opened, nil
}

// boxEvidence returns the vehicles whose evidence this plan links to a
// stopped_out_of_bounds episode.
func (p vehicleEpisodePlan) boxEvidence() map[vehicleEvidenceKey]bool {
	needs := make(map[vehicleEvidenceKey]bool)
	mark := func(key vehicleEpisodeKey) {
		if key.anomaly == anomalyStoppedOutOfBounds {
			needs[vehicleEvidenceKey{source: key.source, vehicleID: key.vehicleID}] = true
		}
	}
	for _, o := range p.opens {
		mark(o.key)
	}
	for _, change := range p.changes {
		mark(change.key)
	}
	for _, c := range p.closes {
		if c.observation != nil {
			mark(c.key)
		}
	}
	return needs
}

// open inserts an episode and links its opening evidence.
func (w *vehicleTickWriter) open(ctx context.Context, o vehicleEpisodeOpen) (*openVehicleEpisode, error) {
	responseID, err := w.response(ctx, o.key.source)
	if err != nil {
		return nil, err
	}
	vehicleID, err := w.vehicle(ctx, o.key.source, o.key.vehicleID)
	if err != nil {
		return nil, err
	}
	observedAt := w.feeds[o.key.source].observedAt
	episodeID, err := w.q.InsertVehicleAnomalyEpisode(ctx, dbgen.InsertVehicleAnomalyEpisodeParams{
		VehicleEntityID:   vehicleID,
		AnomalyTypeID:     w.h.rules.typeIDs[o.key.anomaly],
		RuleVersionID:     w.h.rules.versionID[o.key.anomaly],
		OpeningResponseID: responseID,
		LastReportedAt:    observedAt,
	})
	if err != nil {
		return nil, fmt.Errorf("server %q: open %s for vehicle %q: %w", w.server.ServerName, o.key.anomaly, o.key.vehicleID, err)
	}
	if err := w.link(ctx, episodeID, o.key, o.observation, evidenceOpening); err != nil {
		return nil, err
	}
	return &openVehicleEpisode{
		episodeID:      episodeID,
		endpointID:     w.endpoints[o.key.source],
		tripID:         o.observation.tripID,
		tripStartDate:  o.observation.tripStartDate,
		lastReportedAt: observedAt,
	}, nil
}

// close closes an episode and, when the vehicle was present, links its
// resolution evidence.
func (w *vehicleTickWriter) close(ctx context.Context, episode *openVehicleEpisode, c vehicleEpisodeClose) error {
	responseID, err := w.response(ctx, c.key.source)
	if err != nil {
		return err
	}
	rows, err := w.q.CloseVehicleAnomalyEpisode(ctx, dbgen.CloseVehicleAnomalyEpisodeParams{
		ClosingResponseID:       responseID,
		CloseReason:             string(c.reason),
		LastReportedAt:          episode.lastReportedAt,
		VehicleAnomalyEpisodeID: episode.episodeID,
	})
	if err != nil {
		return fmt.Errorf("server %q: close %s for vehicle %q: %w", w.server.ServerName, c.key.anomaly, c.key.vehicleID, err)
	}
	if rows != 1 {
		return fmt.Errorf("server %q: close %s for vehicle %q: episode %d is not open", w.server.ServerName, c.key.anomaly, c.key.vehicleID, episode.episodeID)
	}
	if c.observation == nil {
		return nil
	}
	return w.link(ctx, episode.episodeID, c.key, *c.observation, evidenceResolution)
}

// link links the vehicle's evidence for this tick to an episode, inserting
// the evidence the first time the tick needs it.
func (w *vehicleTickWriter) link(ctx context.Context, episodeID int64, key vehicleEpisodeKey, obs vehicleObservation, role string) error {
	evidenceID, err := w.evidenceFor(ctx, obs)
	if err != nil {
		return err
	}
	if err := w.q.LinkVehicleAnomalyEpisodeEvidence(ctx, dbgen.LinkVehicleAnomalyEpisodeEvidenceParams{
		VehicleAnomalyEpisodeID:   episodeID,
		VehiclePositionEvidenceID: evidenceID,
		EvidenceRole:              role,
	}); err != nil {
		return fmt.Errorf("server %q: link %s evidence for vehicle %q: %w", w.server.ServerName, role, key.vehicleID, err)
	}
	return nil
}

// response returns the feed's vehicle_position_response for this tick,
// inserting it the first time. Only feeds with a change get one.
func (w *vehicleTickWriter) response(ctx context.Context, source string) (int64, error) {
	if id, ok := w.responses[source]; ok {
		return id, nil
	}
	endpointID, err := w.endpoint(ctx, source)
	if err != nil {
		return 0, err
	}
	feed := w.feeds[source]
	incrementality := gtfsrt.FeedHeader_DIFFERENTIAL.String()
	if feed.fullDataset {
		incrementality = gtfsrt.FeedHeader_FULL_DATASET.String()
	}
	id, err := w.q.InsertVehiclePositionResponse(ctx, dbgen.InsertVehiclePositionResponseParams{
		EndpointID:       endpointID,
		ObservedAt:       feed.observedAt,
		SourceHeaderTime: feed.sourceTimestamp,
		Incrementality:   incrementality,
		PayloadSha256:    nonEmpty(feed.payloadHash),
	})
	if err != nil {
		return 0, fmt.Errorf("server %q: insert vehicle-position response: %w", w.server.ServerName, err)
	}
	w.responses[source] = id
	return id, nil
}

func (w *vehicleTickWriter) endpoint(ctx context.Context, source string) (int64, error) {
	if id, ok := w.endpoints[source]; ok {
		return id, nil
	}
	feed, ok := w.feeds[source]
	if !ok {
		return 0, fmt.Errorf("server %q: no vehicle feed for source %q", w.server.ServerName, source)
	}
	id, err := ensureEndpoint(ctx, w.q, w.serverID, w.server.ServerName, feed.feedURL, feed.source)
	if err != nil {
		return 0, err
	}
	w.endpoints[source] = id
	return id, nil
}

func (w *vehicleTickWriter) vehicle(ctx context.Context, source, vehicleID string) (int64, error) {
	key := vehicleEvidenceKey{source: source, vehicleID: vehicleID}
	if id, ok := w.vehicles[key]; ok {
		return id, nil
	}
	endpointID, err := w.endpoint(ctx, source)
	if err != nil {
		return 0, err
	}
	id, err := ensureVehicle(ctx, w.q, endpointID, vehicleID)
	if err != nil {
		return 0, err
	}
	w.vehicles[key] = id
	return id, nil
}

func (w *vehicleTickWriter) agency(ctx context.Context, agency models.ObaServer) (int64, error) {
	if id, ok := w.agencies[agency.AgencyID]; ok {
		return id, nil
	}
	id, err := ensureAgency(ctx, w.q, w.serverID, w.server.ServerName, agency.AgencyID, agency.AgencyName)
	if err != nil {
		return 0, err
	}
	w.agencies[agency.AgencyID] = id
	return id, nil
}

// evidenceFor returns the vehicle's evidence row for this tick, inserting it
// the first time.
func (w *vehicleTickWriter) evidenceFor(ctx context.Context, obs vehicleObservation) (int64, error) {
	key := vehicleEvidenceKey{source: obs.source, vehicleID: obs.vehicleID}
	if id, ok := w.evidence[key]; ok {
		return id, nil
	}
	responseID, err := w.response(ctx, obs.source)
	if err != nil {
		return 0, err
	}
	vehicleID, err := w.vehicle(ctx, obs.source, obs.vehicleID)
	if err != nil {
		return 0, err
	}
	params := evidenceParams(obs, w.feeds[obs.source].observedAt, w.h.scheduleStore())
	params.VehiclePositionResponseID = responseID
	params.VehicleEntityID = &vehicleID
	params.GtfsStaticVersionID = w.staticVersionID
	if obs.facts.attributionReason == "" && obs.facts.agency.AgencyID != "" {
		agencyID, err := w.agency(ctx, obs.facts.agency)
		if err != nil {
			return 0, err
		}
		params.AgencyID = &agencyID
	}
	if w.needsBox[key] {
		params.BoundingBoxVersionID = obs.facts.boxVersionID
	}
	id, err := w.q.InsertVehiclePositionEvidence(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("server %q: insert evidence for vehicle %q: %w", w.server.ServerName, obs.vehicleID, err)
	}
	w.evidence[key] = id
	return id, nil
}

// scheduleStore returns the compiled schedules, or nil before SetStaticStore.
func (h *HistoryService) scheduleStore() *gtfs.ScheduleStore {
	if h.staticStore == nil {
		return nil
	}
	return h.staticStore.ScheduleStore()
}

// evidenceParams fills the evidence columns that come from the vehicle
// itself. The caller sets the identity, version and agency columns.
func evidenceParams(obs vehicleObservation, observedAt time.Time, schedules *gtfs.ScheduleStore) dbgen.InsertVehiclePositionEvidenceParams {
	vehicle := obs.facts.vehicle
	params := dbgen.InsertVehiclePositionEvidenceParams{
		FeedEntityID:          storableOrNil(obs.facts.feedEntityID),
		VehicleSourceTime:     vehicle.Timestamp,
		Latitude:              obs.facts.latitude,
		Longitude:             obs.facts.longitude,
		PositionValid:         obs.positionReason == "",
		ComputedSpeedMps:      obs.facts.computedSpeedMps,
		SpeedDiscrepancyRatio: obs.facts.speedDiscrepancyRatio,
	}
	if obs.positionReason != "" {
		params.PositionValidationReason = nonEmpty(string(obs.positionReason))
	}
	if obs.facts.attributionReason != "" {
		params.AttributionReason = nonEmpty(string(obs.facts.attributionReason))
	}
	if vehicle.Position != nil {
		params.ReportedSpeedMps = float32Ptr(vehicle.Position.Speed)
	}
	if vehicle.CurrentStatus != nil {
		status := int16(*vehicle.CurrentStatus)
		params.CurrentStatus = &status
	}
	if vehicle.Trip != nil {
		fillTripEvidence(&params, vehicle.Trip.ID)
	}
	fillScheduleEvidence(&params, obs, observedAt, schedules)
	return params
}

// fillTripEvidence copies the realtime trip descriptor into the evidence.
func fillTripEvidence(params *dbgen.InsertVehiclePositionEvidenceParams, trip remoteGtfs.TripID) {
	params.TripID = storableOrNil(trip.ID)
	params.RouteID = storableOrNil(trip.RouteID)
	if trip.HasStartDate {
		y, m, d := trip.StartDate.Date()
		params.TripStartDate = pgtype.Date{Time: time.Date(y, m, d, 0, 0, 0, 0, time.UTC), Valid: true}
	}
	if trip.HasStartTime {
		seconds := int32(trip.StartTime / time.Second)
		params.TripStartTimeSeconds = &seconds
	}
	relationship := trip.ScheduleRelationship.String()
	params.ScheduleRelationship = &relationship
}

// fillScheduleEvidence classifies the trip against the attributed agency's
// compiled schedule. The columns stay null when the vehicle is unattributed
// or no schedule is available.
func fillScheduleEvidence(params *dbgen.InsertVehiclePositionEvidenceParams, obs vehicleObservation, observedAt time.Time, schedules *gtfs.ScheduleStore) {
	agency := obs.facts.agency
	if schedules == nil || obs.facts.attributionReason != "" || agency.AgencyID == "" {
		return
	}
	descriptor := gtfs.TripDescriptor{TripID: obs.tripID, StartDate: obs.tripStartDate}
	if trip := obs.facts.vehicle.Trip; trip != nil {
		// Classify the ID the feed sent, even when it is stored as null.
		descriptor.TripID = trip.ID.ID
		if trip.ID.HasStartTime {
			descriptor.StartTime = gtfsClock(trip.ID.StartTime)
		}
	}
	classification := schedules.ClassifyTrip(models.ServerKey(agency.ObaBaseURL, agency.AgencyID), descriptor, observedAt)
	if !classification.ScheduleAvailable {
		return
	}
	state := string(classification.State)
	reason := string(classification.Reason)
	params.ExpectedScheduleState = &state
	params.ExpectedScheduleReason = &reason
	if !classification.WindowStart.IsZero() {
		start, end := classification.WindowStart.UTC(), classification.WindowEnd.UTC()
		params.ExpectedWindowStart = &start
		params.ExpectedWindowEnd = &end
	}
}

// gtfsClock formats a duration after service-day midnight as GTFS HH:MM:SS,
// where the hour may exceed 23.
func gtfsClock(d time.Duration) string {
	seconds := int64(d / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds%3600/60, seconds%60)
}

func float32Ptr(v *float32) *float64 {
	if v == nil {
		return nil
	}
	f := float64(*v)
	return &f
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// storableText reports whether PostgreSQL can store s as text. It rejects
// invalid UTF-8 and NUL, and GTFS-Realtime feeds can send both.
func storableText(s string) bool {
	return utf8.ValidString(s) && !strings.Contains(s, "\x00")
}

// storableOrNil is nonEmpty for text from a feed: nil when s is empty or
// PostgreSQL cannot store it.
func storableOrNil(s string) *string {
	if !storableText(s) {
		return nil
	}
	return nonEmpty(s)
}

// vehicleAnomalyCloseBatchSize bounds how many departed episodes close in one
// database transaction, so a server with a large backlog commits incrementally
// without exceeding writeTimeout (#480).
const vehicleAnomalyCloseBatchSize = 50

// vehicleDeparture is one open episode closed because its server or feed left
// the configuration.
type vehicleDeparture struct {
	episodeID  int64
	endpointID int64
	key        vehicleEpisodeKey
	// lastReportedAt is the episode's in-memory time, saved with the close.
	lastReportedAt time.Time
}

// CloseOpenVehicleEpisodes closes the open vehicle-anomaly episodes whose
// server or feed is no longer configured, and drops the memory of the servers
// they were held under, so an episode cannot stay open until retention. It
// serves configuration refreshes (app.OnConfigUpdated) and the startup
// reconcile alike: both close feeds that left, and the startup pass also finds
// servers that left while Watchdog was down by reading the open episodes from
// the database. A failed close stays pending there and is retried by the next
// call. Episodes of legacy endpoints are closed as superseded whenever their
// server is configured: the old identity cannot match any current
// source-keyed feed, so leaving them open would keep an episode open forever
// beside the new one. An empty server list is never treated as a mass departure — it
// means the remote config failed or has not loaded yet. Departures are closed in
// bounded batches, each in its own transaction with its own write timeout, so a
// large backlog commits incrementally without timing out the whole pass (#480).
// It returns whether any episode was closed.
func (h *HistoryService) CloseOpenVehicleEpisodes(ctx context.Context, servers []models.ObaServer) bool {
	closed, _ := h.closeOpenVehicleEpisodesPass(ctx, servers)
	return closed
}

// ReconcileOpenVehicleEpisodes runs CloseOpenVehicleEpisodes and reports
// whether every load and close succeeded (or storage is disabled), so callers
// can retry a failed startup or refresh pass.
func (h *HistoryService) ReconcileOpenVehicleEpisodes(ctx context.Context, servers []models.ObaServer) bool {
	_, ok := h.closeOpenVehicleEpisodesPass(ctx, servers)
	return ok
}

func (h *HistoryService) closeOpenVehicleEpisodesPass(ctx context.Context, servers []models.ObaServer) (closed, ok bool) {
	if h == nil || h.pool == nil || h.vehicles == nil {
		return false, true
	}
	// main boots with servers=nil when a remote config is empty or
	// unreachable. Every stored base URL would look departed then, so this
	// must be a no-op until there is a configuration to compare against.
	if len(servers) == 0 {
		return false, false
	}
	// base URL → the feed sources the current configuration still fetches.
	// Every entry counts: a server-scoped entry fetches its feeds too, so its
	// replaced feeds must close like any other entry's.
	configured := make(map[string]map[string]struct{})
	serverByURL := make(map[string]models.ObaServer)
	for _, server := range servers {
		baseURL := utils.SanitizeServerURL(server.ObaBaseURL)
		if baseURL == "" {
			continue
		}
		if _, ok := serverByURL[baseURL]; !ok {
			serverByURL[baseURL] = server
		}
		sources := configured[baseURL]
		if sources == nil {
			sources = make(map[string]struct{})
			configured[baseURL] = sources
		}
		for _, feed := range server.GtfsRTFeeds {
			if feed.VehiclePositionURL == "" {
				continue
			}
			sources[models.FeedSourceKey(feed.VehiclePositionURL)] = struct{}{}
		}
	}

	closed = false
	ok = true
	// In-memory entries first: a config refresh closes feeds that left while
	// Watchdog was running. Departures are closed in bounded batches, each in
	// its own transaction with its own write timeout (#480).
	for _, baseURL := range h.vehicles.baseURLs() {
		if ctx.Err() != nil {
			return closed, false
		}
		entry, found := h.vehicles.lookup(baseURL)
		if !found {
			continue
		}
		sources, stillConfigured := configured[baseURL]
		entryClosed, entryOK := h.closeOpenVehicleEpisodes(ctx, entry, sources, stillConfigured)
		if entryClosed {
			closed = true
		}
		if !entryOK {
			ok = false
		}
	}
	// The in-memory registry is empty after a restart, and a server that left
	// while Watchdog was down has no entry at all. Read the open episodes from
	// the database so both are handled. This also retries a close that failed
	// earlier; after a successful one there is nothing left to close.
	if ctx.Err() != nil {
		return closed, false
	}
	loadCtx, loadCancel := context.WithTimeout(ctx, writeTimeout)
	baseURLs, err := dbgen.New(h.pool).ListServerBaseURLsWithOpenVehicleAnomalies(loadCtx)
	loadCancel()
	if err != nil {
		reportWriteFailure(h.logger, vehicleAnomalyLoadStep, writeTags{}, fmt.Errorf("list servers with open vehicle anomaly episodes: %w", err))
		return closed, false
	}
	for _, baseURL := range baseURLs {
		if ctx.Err() != nil {
			return closed, false
		}
		sources, stillConfigured := configured[baseURL]
		server, foundServer := serverByURL[baseURL]
		if !foundServer {
			// The server left the configuration, so its display name is no
			// longer available. The base URL identifies it well enough for a
			// synthetic closing response and for the failure tags.
			server = models.ObaServer{ObaBaseURL: baseURL, ServerName: baseURL}
		}
		entry, found := h.vehicles.lookup(baseURL)
		if !found {
			entry = h.vehicles.forServer(baseURL, server)
		}
		// loadOpenVehicleEpisodes owns entry.open and entry.loaded, and
		// RecordVehiclePositions takes the same lock for its own load.
		// Loading and closing get their own write timeouts so neither
		// starves the other (#480).
		entry.mu.Lock()
		loaded := entry.loaded
		if !loaded {
			loadServerCtx, loadServerCancel := context.WithTimeout(ctx, writeTimeout)
			loaded = h.loadOpenVehicleEpisodes(loadServerCtx, server, baseURL, entry, time.Now().UTC())
			loadServerCancel()
		}
		entry.mu.Unlock()
		if !loaded {
			ok = false
			continue
		}
		entryClosed, entryOK := h.closeOpenVehicleEpisodes(ctx, entry, sources, stillConfigured)
		if entryClosed {
			closed = true
		}
		if !entryOK {
			ok = false
		}
	}
	return closed, ok
}

// closeOpenVehicleEpisodes closes entry's open episodes whose feed source is
// not in keep, then drops the closed ones from memory. stillConfigured is
// false for a server that left the configuration: every one of its episodes
// is then a departure, including those of legacy endpoints with no source.
// Departures are committed in bounded batches, each in its own transaction with
// its own write timeout, so large backlogs commit incrementally (#480).
func (h *HistoryService) closeOpenVehicleEpisodes(ctx context.Context, entry *serverVehicleEpisodes, keep map[string]struct{}, stillConfigured bool) (closed, ok bool) {
	entry.mu.Lock()
	departures := collectVehicleDepartures(entry.open, keep, stillConfigured)
	entry.mu.Unlock()
	if len(departures) == 0 {
		return false, true
	}

	closingResponses := make(map[int64]int64)
	closedAt := time.Now().UTC()
	anyClosed := false
	for i := 0; i < len(departures); i += vehicleAnomalyCloseBatchSize {
		if ctx.Err() != nil {
			return anyClosed, false
		}
		end := i + vehicleAnomalyCloseBatchSize
		if end > len(departures) {
			end = len(departures)
		}
		batch := departures[i:end]

		batchCtx, batchCancel := context.WithTimeout(ctx, writeTimeout)
		batchOK := h.closeDepartedVehicleEpisodes(batchCtx, entry.server, closingResponses, closedAt, batch...)
		batchCancel()
		if !batchOK {
			// The commit may have reached the database even though the client
			// saw an error, so memory can no longer be trusted. Reload before the
			// next close, as a failed normal write does in RecordVehiclePositions.
			entry.mu.Lock()
			entry.loaded = false
			entry.mu.Unlock()
			return anyClosed, false
		}
		anyClosed = true
		entry.mu.Lock()
		for _, departure := range batch {
			delete(entry.open, departure.key)
		}
		entry.mu.Unlock()
	}

	entry.mu.Lock()
	if len(entry.open) == 0 {
		h.vehicles.remove(utils.SanitizeServerURL(entry.server.ObaBaseURL))
	}
	entry.mu.Unlock()
	return anyClosed, true
}

// collectVehicleDepartures gathers the open episodes whose source is not in
// keep, sorted for a deterministic write. A server that is no longer
// configured departs whole, so every episode counts. A legacy key cannot match
// a configured source: under D11 the old identity was replaced by the source
// key, so its episode is a departure too rather than an episode that can never
// close beside the source-keyed one.
func collectVehicleDepartures(open map[vehicleEpisodeKey]*openVehicleEpisode, keep map[string]struct{}, stillConfigured bool) []vehicleDeparture {
	var departures []vehicleDeparture
	for key, episode := range open {
		if stillConfigured {
			if _, ok := keep[key.source]; ok {
				continue
			}
		}
		departures = append(departures, vehicleDeparture{
			episodeID:      episode.episodeID,
			endpointID:     episode.endpointID,
			key:            key,
			lastReportedAt: episode.lastReportedAt,
		})
	}
	sort.Slice(departures, func(i, j int) bool { return departures[i].key.less(departures[j].key) })
	return departures
}

// closeDepartedVehicleEpisodes closes the given episodes against synthetic
// responses of the feeds that left the configuration, with the explicit close
// reason of a server or feed that left, and reports whether the write
// committed. Episodes are grouped by endpoint so all departures on a feed
// share a single closing response rather than creating one per episode (#480).
// When closingResponses and closedAt are provided, synthetic responses are
// reused across batches (#490). The trigger requires the closing response
// to come from the episode's own endpoint and to be observed at or after its
// opening response; a synthetic response satisfies both, because the feed is gone.
// The episodes leave memory through the caller once this write commits.
func (h *HistoryService) closeDepartedVehicleEpisodes(ctx context.Context, server models.ObaServer, closingResponses map[int64]int64, closedAt time.Time, departures ...vehicleDeparture) bool {
	if len(departures) == 0 {
		return true
	}
	if closedAt.IsZero() {
		closedAt = time.Now().UTC()
	}
	batchResponses := make(map[int64]int64, len(closingResponses))
	for k, v := range closingResponses {
		batchResponses[k] = v
	}

	ok := h.write(ctx, vehicleAnomalyFlushStep, serverTags(server), func(q *dbgen.Queries) error {
		for _, departure := range departures {
			endpointID := departure.endpointID
			if endpointID == 0 {
				episode, err := q.GetVehicleAnomalyEpisode(ctx, departure.episodeID)
				if err != nil {
					return fmt.Errorf("server %q: load vehicle-anomaly episode %d: %w", server.ServerName, departure.episodeID, err)
				}
				endpointID = episode.VehicleAnomalyEpisodeView.EndpointID
			}
			closingID, ok := batchResponses[endpointID]
			if !ok {
				var err error
				closingID, err = q.InsertVehiclePositionResponse(ctx, dbgen.InsertVehiclePositionResponseParams{
					EndpointID:     endpointID,
					ObservedAt:     closedAt,
					Incrementality: gtfsrt.FeedHeader_FULL_DATASET.String(),
				})
				if err != nil {
					return fmt.Errorf("server %q: insert closing response for endpoint %d: %w", server.ServerName, endpointID, err)
				}
				batchResponses[endpointID] = closingID
			}
			rows, err := q.CloseVehicleAnomalyEpisode(ctx, dbgen.CloseVehicleAnomalyEpisodeParams{
				ClosingResponseID:       closingID,
				CloseReason:             string(closeFeedRemoved),
				LastReportedAt:          departure.lastReportedAt,
				VehicleAnomalyEpisodeID: departure.episodeID,
			})
			if err != nil {
				return fmt.Errorf("server %q: close vehicle-anomaly episode %d: %w", server.ServerName, departure.episodeID, err)
			}
			if rows != 1 {
				return fmt.Errorf("server %q: close vehicle-anomaly episode %d: not open", server.ServerName, departure.episodeID)
			}
		}
		return nil
	})
	if ok && closingResponses != nil {
		for k, v := range batchResponses {
			closingResponses[k] = v
		}
	}
	return ok
}
