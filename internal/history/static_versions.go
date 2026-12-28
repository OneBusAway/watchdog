package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
	"watchdog.onebusaway.org/internal/utils"
)

// staticVersionStep names static version recording in logs, Sentry and the
// write failure counter.
const staticVersionStep = "static_version"

// currentStatic remembers, per configured server entry, the static version
// Watchdog is using and the bounding boxes recorded with it. Stop lookups and
// vehicle evidence point at these IDs.
type currentStatic struct {
	mu sync.RWMutex
	// versions maps a server key (models.ObaServer.ServerKey) to its current
	// gtfs_static_version row and the snapshots it was recorded from.
	versions map[string]staticVersion
	// boxes maps a bounding box key (the geo.BoundingBoxStore key) to the
	// ID of its current bounding_box_version row.
	boxes map[string]int64
	// boxKeys maps a server key to the box keys its current version set, so
	// the next version replaces exactly those.
	boxKeys map[string][]string
	// publishedAt maps a server key to the newest publication applied, so a
	// slow write for an older publication cannot replace a newer one.
	publishedAt map[string]time.Time
}

func newCurrentStatic() *currentStatic {
	return &currentStatic{
		versions:    make(map[string]staticVersion),
		boxes:       make(map[string]int64),
		boxKeys:     make(map[string][]string),
		publishedAt: make(map[string]time.Time),
	}
}

// staticVersion is a recorded version and the snapshots it was recorded from,
// keyed like gtfs.StaticStore.
type staticVersion struct {
	id        int64
	snapshots map[string]*models.StaticData
}

func (c *currentStatic) currentVersion(serverKey string) (staticVersion, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	version, ok := c.versions[serverKey]
	return version, ok
}

func (c *currentStatic) box(boxKey string) (int64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	id, ok := c.boxes[boxKey]
	return id, ok
}

// set makes versionID and boxes current for serverKey, dropping the boxes
// its previous version set. It reports false and changes nothing when a newer
// publication was already applied.
func (c *currentStatic) set(serverKey string, publishedAt time.Time, version staticVersion, boxes map[string]int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.applyLocked(serverKey, publishedAt) {
		return false
	}
	c.dropLocked(serverKey)
	c.versions[serverKey] = version
	keys := make([]string, 0, len(boxes))
	for key, id := range boxes {
		c.boxes[key] = id
		keys = append(keys, key)
	}
	c.boxKeys[serverKey] = keys
	return true
}

// forget drops serverKey's current version and boxes, unless a newer
// publication was already applied.
func (c *currentStatic) forget(serverKey string, publishedAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.applyLocked(serverKey, publishedAt) {
		c.dropLocked(serverKey)
	}
}

// applyLocked records publishedAt as serverKey's newest publication, or
// reports false when it is older than one already applied.
func (c *currentStatic) applyLocked(serverKey string, publishedAt time.Time) bool {
	if newest, ok := c.publishedAt[serverKey]; ok && publishedAt.Before(newest) {
		return false
	}
	c.publishedAt[serverKey] = publishedAt
	return true
}

func (c *currentStatic) dropLocked(serverKey string) {
	for _, key := range c.boxKeys[serverKey] {
		delete(c.boxes, key)
	}
	delete(c.boxKeys, serverKey)
	delete(c.versions, serverKey)
}

func (c *currentStatic) prune(configuredKeys map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for key := range c.versions {
		if !configuredKeys[key] {
			delete(c.versions, key)
		}
	}
	for key := range c.boxKeys {
		if !configuredKeys[key] {
			delete(c.boxKeys, key)
		}
	}
	for key := range c.publishedAt {
		if !configuredKeys[key] {
			delete(c.publishedAt, key)
		}
	}

	activeBoxes := make(map[string]struct{})
	for _, keys := range c.boxKeys {
		for _, boxKey := range keys {
			activeBoxes[boxKey] = struct{}{}
		}
	}
	for boxKey := range c.boxes {
		if _, active := activeBoxes[boxKey]; !active {
			delete(c.boxes, boxKey)
		}
	}
}

// StaticVersionObserver returns the function that records a static GTFS
// publication. app.New registers it with GtfsService.SetStaticVersionObserver.
func (h *HistoryService) StaticVersionObserver() gtfs.StaticVersionObserver {
	return func(publication gtfs.StaticVersionPublication) {
		if h == nil {
			return
		}
		if h.db() == nil {
			h.keepForDatabase(publication)
			return
		}
		// Shutdown cancels trigger 2 but not the version write.
		h.recordPublication(context.Background(), h.shutdownCtx, publication, h.publishedSnapshots(publication))
	}
}

// keepForDatabase keeps a publication made before the database connected, for
// RetryStaticVersion to record once it has.
func (h *HistoryService) keepForDatabase(publication gtfs.StaticVersionPublication) {
	if h.pool == nil {
		return
	}
	snapshots := h.publishedSnapshots(publication)
	h.abandonMu.Lock()
	defer h.abandonMu.Unlock()
	if !h.abandoned {
		h.pendingStatic.keep(publication, snapshots)
	}
}

// CurrentStaticVersion returns the ID of the static version Watchdog is
// currently using for a server key (models.ObaServer.ServerKey), if any.
func (h *HistoryService) CurrentStaticVersion(serverKey string) (int64, bool) {
	if h == nil || h.static == nil {
		return 0, false
	}
	version, ok := h.static.currentVersion(serverKey)
	return version.id, ok
}

// CurrentBoundingBox returns the ID of the current bounding box for a bounding
// box key (models.ServerKey(baseURL, agencyID), or an empty agency ID for the
// server-wide box), if any.
func (h *HistoryService) CurrentBoundingBox(boxKey string) (int64, bool) {
	if h == nil || h.static == nil {
		return 0, false
	}
	return h.static.box(boxKey)
}

// PruneStaticVersions drops cached static version metadata, snapshot pointers,
// bounding box IDs, and publication timestamps for servers no longer present in
// servers.
func (h *HistoryService) PruneStaticVersions(servers []models.ObaServer) {
	if h == nil || h.static == nil {
		return
	}
	configured := make(map[string]bool, len(servers))
	for _, server := range servers {
		configured[server.ServerKey()] = true
	}
	h.static.prune(configured)
	h.pendingStatic.prune(configured)
}

// pendingStatic holds, per server key, the newest publication whose write
// failed or that was made before the database connected, with the snapshots it installed. Only the newest is kept: a newer
// publication supersedes an older one, recorded or not. It lives in memory
// only, so a restart loses it until the next publication.
type pendingStatic struct {
	mu       sync.Mutex
	byServer map[string]pendingPublication
	// committed is the newest publication time recorded per server key, so
	// a retry of an older publication that fails after a newer one
	// committed is not kept again.
	committed map[string]time.Time
}

type pendingPublication struct {
	publication gtfs.StaticVersionPublication
	snapshots   map[string]*models.StaticData
}

func newPendingStatic() *pendingStatic {
	return &pendingStatic{
		byServer:  make(map[string]pendingPublication),
		committed: make(map[string]time.Time),
	}
}

func (p *pendingStatic) get(serverKey string) (pendingPublication, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pending, ok := p.byServer[serverKey]
	return pending, ok
}

// keep stores a failed publication unless one at least as new has already
// committed or a newer one is already waiting.
func (p *pendingStatic) keep(publication gtfs.StaticVersionPublication, snapshots map[string]*models.StaticData) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := publication.Server.ServerKey()
	if committed, ok := p.committed[key]; ok && !committed.Before(publication.PublishedAt) {
		return
	}
	if current, ok := p.byServer[key]; ok && current.publication.PublishedAt.After(publication.PublishedAt) {
		return
	}
	p.byServer[key] = pendingPublication{publication: publication, snapshots: snapshots}
}

// clear records that the publication of committedAt committed and drops the
// publication waiting for serverKey if it is no newer.
func (p *pendingStatic) clear(serverKey string, committedAt time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if committedAt.After(p.committed[serverKey]) {
		p.committed[serverKey] = committedAt
	}
	if current, ok := p.byServer[serverKey]; ok && !current.publication.PublishedAt.After(committedAt) {
		delete(p.byServer, serverKey)
	}
}

// drop removes the publication waiting for publication's server when it is no
// newer than publication, which the database rejected: a newer publication
// supersedes an older one, recorded or not.
func (p *pendingStatic) drop(publication gtfs.StaticVersionPublication) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := publication.Server.ServerKey()
	if current, ok := p.byServer[key]; ok && !current.publication.PublishedAt.After(publication.PublishedAt) {
		delete(p.byServer, key)
	}
}

func (p *pendingStatic) prune(configured map[string]bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for key := range p.byServer {
		if !configured[key] {
			delete(p.byServer, key)
		}
	}
	for key := range p.committed {
		if !configured[key] {
			delete(p.committed, key)
		}
	}
}

// updateStaticCache mutates h.static for server, serialized with StaticStore
// configuration pruning when staticStore is attached so an in-flight publish
// cannot repopulate state for a server that has just been removed.
func (h *HistoryService) updateStaticCache(server models.ObaServer, fn func(*currentStatic, string) bool) bool {
	if h == nil || h.static == nil {
		return false
	}
	serverKey := server.ServerKey()
	if h.staticStore == nil {
		return fn(h.static, serverKey)
	}
	applied := false
	h.staticStore.WithRefreshLock(func() {
		if !h.staticStore.IsConfigured(server) {
			return
		}
		applied = fn(h.static, serverKey)
	})
	return applied
}

// onStaticVersion is called after a publication is recorded and committed and
// its version made current, whether the version is new or reused. It writes
// stop and trip metadata for the server's open unmatched episodes whose
// static facts changed (trigger 2).
func (h *HistoryService) onStaticVersion(ctx context.Context, server models.ObaServer, versionID int64) {
	h.recordMetadataForVersion(ctx, server, versionID)
}

// recordStaticVersion records one publication in a single transaction and,
// once it commits, makes the version and its boxes current.
func (h *HistoryService) recordStaticVersion(ctx context.Context, publication gtfs.StaticVersionPublication) {
	if h == nil || h.db() == nil {
		return
	}
	// Read before the write: this is the snapshot the publication installed.
	h.recordPublication(ctx, ctx, publication, h.publishedSnapshots(publication))
}

// RetryStaticVersion records the server's newest publication whose write
// failed, if there is one (#590). The collector calls it at the start of each
// tick for each configured entry. Until it commits, history points at no
// static version for the server, as after the failure.
func (h *HistoryService) RetryStaticVersion(ctx context.Context, server models.ObaServer) {
	if h == nil || h.db() == nil || h.pendingStatic == nil {
		return
	}
	pending, ok := h.pendingStatic.get(server.ServerKey())
	if !ok {
		return
	}
	h.recordPublication(ctx, ctx, pending.publication, pending.snapshots)
}

// recordPublication records a publication with the snapshots it installed.
// A failed write is kept for RetryStaticVersion; a committed one clears any
// older publication still waiting.
func (h *HistoryService) recordPublication(ctx, triggerCtx context.Context, publication gtfs.StaticVersionPublication, snapshots map[string]*models.StaticData) {
	// write bounds the transaction, but the queries run on the context fn
	// captures, so bound that too. Keep ctx itself uncanceled by writeTimeout
	// so onStaticVersion (trigger 2) does not inherit the 5s publication timeout.
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()

	var recorded staticVersionRecord
	result := h.writeOutcome(writeCtx, staticVersionStep, publicationTags(publication.Server), func(q *dbgen.Queries) error {
		var err error
		recorded, err = recordStaticVersion(writeCtx, q, publication, h.resolver, h.version)
		return err
	})
	if result != writeCommitted {
		// The snapshot in use is no longer the recorded current version.
		// Pointing new history at the old one would be wrong, so point at
		// none until a publication records successfully.
		h.updateStaticCache(publication.Server, func(static *currentStatic, key string) bool {
			static.forget(key, publication.PublishedAt)
			return false
		})
		if result.retryable() {
			h.pendingStatic.keep(publication, snapshots)
		} else {
			// The database refused it, so retrying would fail the same way
			// every tick; wait for the next publication, as before #590.
			h.pendingStatic.drop(publication)
		}
		return
	}
	h.pendingStatic.clear(publication.Server.ServerKey(), publication.PublishedAt)
	version := staticVersion{id: recorded.versionID, snapshots: snapshots}
	if h.updateStaticCache(publication.Server, func(static *currentStatic, key string) bool {
		return static.set(key, publication.PublishedAt, version, recorded.boxes)
	}) {
		// Also for a reused version: an episode opened before it was current
		// has no metadata yet. Unchanged facts write nothing. The trigger
		// bounds its own batches with metadataSyncTimeout (and honors triggerCtx when
		// it is cancellable: at shutdown, or by RetryStaticVersion's caller).
		h.onStaticVersion(triggerCtx, publication.Server, recorded.versionID)
	}
}

// ReplacedStaticHash returns the content hash of the bundle that the bundle
// with the given hash replaced for server, or "" when none is recorded.
// app.New registers it with GtfsService.SetReplacedStaticHashLookup.
func (h *HistoryService) ReplacedStaticHash(ctx context.Context, server models.ObaServer, hash string) string {
	if h == nil || h.db() == nil || len(server.GtfsStaticFeeds) != 1 {
		return ""
	}
	queryCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	replaced, err := dbgen.New(h.db()).GetReplacedStaticContentHash(queryCtx, dbgen.GetReplacedStaticContentHashParams{
		NormalizedBaseUrl:   utils.SanitizeServerURL(server.ObaBaseURL),
		NormalizedSourceUrl: utils.SanitizeServerURL(server.GtfsStaticFeeds[0]),
		ContentSha256:       hash,
		ExternalAgencyID:    server.AgencyID,
	})
	if err != nil {
		// A canceled campaign (shutdown or a config change) is not a failure.
		if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
			reportReadFailure(h.logger, staticVersionStep, publicationTags(server), fmt.Errorf("read replaced static version: %w", err))
		}
		return ""
	}
	return replaced
}

// publishedSnapshots returns the snapshots a publication installed, keyed
// like gtfs.StaticStore.
func (h *HistoryService) publishedSnapshots(publication gtfs.StaticVersionPublication) map[string]*models.StaticData {
	server := publication.Server
	keys := []string{server.ServerKey()}
	for _, agency := range publication.Agencies {
		keys = append(keys, models.ServerKey(server.ObaBaseURL, agency.AgencyID))
	}
	snapshots := make(map[string]*models.StaticData, len(keys))
	for _, key := range keys {
		if data := staticSnapshot(h.staticStore, key); data != nil {
			snapshots[key] = data
		}
	}
	return snapshots
}

// publicationTags tags a publication's write failure with the agency when
// the server entry is agency-scoped, since the publication then runs per
// agency.
func publicationTags(server models.ObaServer) writeTags {
	if server.IsServerScoped() {
		return serverTags(server)
	}
	return agencyTags(server, server.AgencyID, server.AgencyName)
}

// staticVersionRecord is the outcome of recording one publication.
type staticVersionRecord struct {
	versionID int64
	// created is false when an existing version was reused (see
	// reusableStaticVersion).
	created bool
	// boxes maps each bounding box key to the ID recorded for it.
	boxes map[string]int64
}

// recordStaticVersion writes one publication with q:
//
//  1. Ensure the server and each static source.
//  2. Compute the combined content hash.
//  3. If the newest version in the entry's scope has the same agencies and
//     the same combined hash, reuse it (a restart with unchanged feeds) and
//     link any feed URL the version does not already name. See
//     reusableStaticVersion for each entry's scope.
//  4. Otherwise insert the version, one source row per feed and one agency
//     row per published agency.
//  5. Insert the publication's bounding boxes for each published agency and
//     the server-wide box, skipping keys without a box.
func recordStaticVersion(ctx context.Context, q *dbgen.Queries, publication gtfs.StaticVersionPublication, resolver *ServerNameResolver, parserVersion string) (staticVersionRecord, error) {
	server := publication.Server
	if len(publication.Feeds) == 0 {
		return staticVersionRecord{}, fmt.Errorf("server %q: static publication has no feeds", server.ServerName)
	}

	serverID, err := ensureServer(ctx, q, server, resolver)
	if err != nil {
		return staticVersionRecord{}, err
	}

	sourceIDs := make([]int64, len(publication.Feeds))
	hashes := make([]string, len(publication.Feeds))
	for i, feed := range publication.Feeds {
		if !isSHA256Hex(feed.ContentSHA256) {
			// The error names the feed by position: a URL may carry
			// credentials.
			return staticVersionRecord{}, fmt.Errorf("server %q: static feed %d has no valid content hash", server.ServerName, i+1)
		}
		sourceIDs[i], err = ensureStaticSource(ctx, q, serverID, server.ServerName, feed.URL)
		if err != nil {
			return staticVersionRecord{}, err
		}
		hashes[i] = feed.ContentSHA256
	}
	combined := combinedContentSHA256(hashes)

	agencies := uniquePublishedAgencies(publication.Agencies)
	externalAgencyIDs := make([]string, len(agencies))
	for i, agency := range agencies {
		externalAgencyIDs[i] = agency.AgencyID
	}
	reuseID, reuse, err := reusableStaticVersion(ctx, q, server, serverID, externalAgencyIDs, combined)
	if err != nil {
		return staticVersionRecord{}, err
	}
	if reuse {
		if err := linkUnrecordedStaticSources(ctx, q, server, reuseID, sourceIDs, hashes); err != nil {
			return staticVersionRecord{}, err
		}
		recordedBoxes, err := recordedBoundingBoxes(ctx, q, server, externalAgencyIDs, reuseID)
		if err != nil {
			return staticVersionRecord{}, err
		}
		return staticVersionRecord{versionID: reuseID, boxes: recordedBoxes}, nil
	}

	var parser *string
	if parserVersion != "" {
		parser = &parserVersion
	}
	versionID, err := q.InsertGTFSStaticVersion(ctx, dbgen.InsertGTFSStaticVersionParams{
		ServerID:              serverID,
		PublishedAt:           publication.PublishedAt.UTC(),
		CombinedContentSha256: &combined,
		ParserVersion:         parser,
		ServerScoped:          server.IsServerScoped(),
	})
	if err != nil {
		return staticVersionRecord{}, fmt.Errorf("server %q: insert static version: %w", server.ServerName, err)
	}

	if err := insertStaticVersionSources(ctx, q, server, versionID, sourceIDs, hashes, nil); err != nil {
		return staticVersionRecord{}, err
	}

	agencyIDs := make(map[string]int64, len(agencies))
	for _, agency := range agencies {
		agencyID, err := ensureAgency(ctx, q, serverID, server.ServerName, agency.AgencyID, agency.AgencyName)
		if err != nil {
			return staticVersionRecord{}, err
		}
		agencyIDs[agency.AgencyID] = agencyID
		if err := q.InsertGTFSStaticVersionAgency(ctx, dbgen.InsertGTFSStaticVersionAgencyParams{
			GtfsStaticVersionID: versionID,
			AgencyID:            agencyID,
		}); err != nil {
			return staticVersionRecord{}, fmt.Errorf("server %q: insert static version agency %q: %w", server.ServerName, agency.AgencyID, err)
		}
	}

	recordedBoxes := make(map[string]int64)
	insertBox := func(boxKey string, agencyID *int64, label string) error {
		bbox, ok := publication.BoundingBoxes[boxKey]
		if !ok {
			return nil
		}
		boxID, err := q.InsertBoundingBoxVersion(ctx, dbgen.InsertBoundingBoxVersionParams{
			GtfsStaticVersionID: versionID,
			ServerID:            serverID,
			AgencyID:            agencyID,
			MinimumLatitude:     bbox.MinLat,
			MaximumLatitude:     bbox.MaxLat,
			MinimumLongitude:    bbox.MinLon,
			MaximumLongitude:    bbox.MaxLon,
		})
		if err != nil {
			return fmt.Errorf("server %q: insert %s bounding box: %w", server.ServerName, label, err)
		}
		recordedBoxes[boxKey] = boxID
		return nil
	}
	for _, agency := range agencies {
		agencyID := agencyIDs[agency.AgencyID]
		if err := insertBox(models.ServerKey(server.ObaBaseURL, agency.AgencyID), &agencyID, fmt.Sprintf("agency %q", agency.AgencyID)); err != nil {
			return staticVersionRecord{}, err
		}
	}
	if err := insertBox(models.ServerKey(server.ObaBaseURL, ""), nil, "server-wide"); err != nil {
		return staticVersionRecord{}, err
	}

	return staticVersionRecord{versionID: versionID, created: true, boxes: recordedBoxes}, nil
}

// reusableStaticVersion returns the version a publication can reuse instead
// of recording a new one, if any. A version is reusable when it is the newest
// version in the entry's scope and has the same agency set and combined hash.
//
// The scope depends on the entry. Agency-scoped entries on one base URL share
// a database server, so each one's scope is the agency-scoped versions
// recorded with exactly its agency. Server-scoped versions are outside that
// sequence: a server entry can later publish the same agency, and taking
// that newer row as the agency entry's latest would insert another copy of
// an unchanged agency feed. A server-scoped entry's agency set can change
// between publications, so its scope is the server-scoped versions only.
// Matching on the agency set alone there would treat a return to an earlier
// feed (H1 [A], H2 [A B], then H1 [A]) as unchanged, and history could not
// show the rollback. Agency-scoped versions are outside that sequence too:
// they share the server row, and taking the newest of them as the server
// entry's latest would insert another copy of an unchanged server feed.
func reusableStaticVersion(ctx context.Context, q *dbgen.Queries, server models.ObaServer, serverID int64, agencyIDs []string, combined string) (int64, bool, error) {
	var (
		versionID int64
		hash      *string
		same      = true
		err       error
	)
	if server.IsServerScoped() {
		var latest dbgen.GetLatestGTFSStaticVersionForServerRow
		latest, err = q.GetLatestGTFSStaticVersionForServer(ctx, dbgen.GetLatestGTFSStaticVersionForServerParams{
			ServerID:  serverID,
			AgencyIds: agencyIDs,
		})
		versionID, hash, same = latest.GtfsStaticVersionID, latest.CombinedContentSha256, latest.SameAgencies
	} else {
		var latest dbgen.GetLatestGTFSStaticVersionForAgenciesRow
		latest, err = q.GetLatestGTFSStaticVersionForAgencies(ctx, dbgen.GetLatestGTFSStaticVersionForAgenciesParams{
			ServerID:  serverID,
			AgencyIds: agencyIDs,
		})
		versionID, hash = latest.GtfsStaticVersionID, latest.CombinedContentSha256
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, fmt.Errorf("server %q: read latest static version: %w", server.ServerName, err)
	}
	return versionID, same && hash != nil && *hash == combined, nil
}

// linkUnrecordedStaticSources attaches feed URLs a reused version does not
// already name. The same bytes from a new URL keep the version, and history
// can still say which URL served them. A source that is already linked keeps
// the hash stored with it.
func linkUnrecordedStaticSources(ctx context.Context, q *dbgen.Queries, server models.ObaServer, versionID int64, sourceIDs []int64, hashes []string) error {
	linked, err := q.ListRecordedStaticVersionSourceIDs(ctx, versionID)
	if err != nil {
		return fmt.Errorf("server %q: read sources of static version %d: %w", server.ServerName, versionID, err)
	}
	present := make(map[int64]bool, len(linked))
	for _, sourceID := range linked {
		present[sourceID] = true
	}
	return insertStaticVersionSources(ctx, q, server, versionID, sourceIDs, hashes, present)
}

// insertStaticVersionSources links each feed to versionID. Two configured
// URLs that normalize to the same source are one row, and the first one's
// hash is kept. Sources in skip are already linked.
func insertStaticVersionSources(ctx context.Context, q *dbgen.Queries, server models.ObaServer, versionID int64, sourceIDs []int64, hashes []string, skip map[int64]bool) error {
	seen := make(map[int64]bool, len(sourceIDs))
	for i, sourceID := range sourceIDs {
		if seen[sourceID] || skip[sourceID] {
			seen[sourceID] = true
			continue
		}
		seen[sourceID] = true
		if err := q.InsertGTFSStaticVersionSource(ctx, dbgen.InsertGTFSStaticVersionSourceParams{
			GtfsStaticVersionID: versionID,
			SourceID:            sourceID,
			SourceContentSha256: hashes[i],
		}); err != nil {
			return fmt.Errorf("server %q: insert static version source %d: %w", server.ServerName, i+1, err)
		}
	}
	return nil
}

// recordedBoundingBoxes returns the boxes stored with a version for the
// published agencies and the server-wide box, keyed the way
// geo.BoundingBoxStore keys them.
func recordedBoundingBoxes(ctx context.Context, q *dbgen.Queries, server models.ObaServer, agencyIDs []string, versionID int64) (map[string]int64, error) {
	rows, err := q.ListBoundingBoxVersionsForStaticVersion(ctx, versionID)
	if err != nil {
		return nil, fmt.Errorf("server %q: read bounding boxes of static version %d: %w", server.ServerName, versionID, err)
	}
	published := make(map[string]bool, len(agencyIDs)+1)
	published[""] = true
	for _, agencyID := range agencyIDs {
		published[agencyID] = true
	}
	recorded := make(map[string]int64, len(rows))
	for _, row := range rows {
		agencyID := ""
		if row.ExternalAgencyID != nil {
			agencyID = *row.ExternalAgencyID
		}
		if !published[agencyID] {
			continue
		}
		recorded[models.ServerKey(server.ObaBaseURL, agencyID)] = row.BoundingBoxVersionID
	}
	return recorded, nil
}

// combinedContentSHA256 is the lowercase hex SHA-256 of the feed hashes joined
// with "\n", in configured order.
func combinedContentSHA256(feedHashes []string) string {
	sum := sha256.Sum256([]byte(strings.Join(feedHashes, "\n")))
	return hex.EncodeToString(sum[:])
}

// isSHA256Hex reports whether s is a lowercase hex SHA-256, the form the
// schema's CHECK constraints accept.
func isSHA256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// uniquePublishedAgencies drops empty and repeated agency IDs, keeping the
// first occurrence, since a version lists each agency once.
func uniquePublishedAgencies(agencies []gtfs.StaticPublishedAgency) []gtfs.StaticPublishedAgency {
	seen := make(map[string]bool, len(agencies))
	unique := make([]gtfs.StaticPublishedAgency, 0, len(agencies))
	for _, agency := range agencies {
		if agency.AgencyID == "" || seen[agency.AgencyID] {
			continue
		}
		seen[agency.AgencyID] = true
		unique = append(unique, agency)
	}
	return unique
}
