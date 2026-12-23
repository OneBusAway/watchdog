package gtfs

import (
	"context"
	"time"

	"watchdog.onebusaway.org/internal/models"
)

// This file tracks two facts the app needs to explain an expired or
// mismatched static bundle:
//
//   - the result of the last attempt to fetch the configured feed URL, so an
//     expired bundle can be blamed on the right side (the agency's feed, or
//     the backend) only after the feed was actually checked;
//   - how the backend's bundle relates to Watchdog's, including the case
//     where Watchdog has already moved to a newer bundle and the backend still
//     serves the one Watchdog replaced.

// StaticFeedCheck is the result of the last completed attempt to fetch,
// validate and publish (or confirm unchanged) an entry's static feed.
type StaticFeedCheck struct {
	At      time.Time
	Success bool
	// Reason says why the attempt failed. It is empty on success.
	Reason StaticFailureReason
}

// BackendBundleRelation is how the backend's static bundle, as identified by
// its metadata hash, relates to Watchdog's snapshot.
type BackendBundleRelation int

const (
	// BackendBundleUnknown: no usable hash comparison yet, Watchdog's snapshot
	// changed since the last one, or the replaced bundle's hash has not yet
	// held long enough to call the backend behind.
	BackendBundleUnknown BackendBundleRelation = iota
	// BackendBundleMatch: the backend serves the bundle Watchdog holds.
	BackendBundleMatch
	// BackendBundleDiffers: the backend serves a bundle Watchdog does not
	// hold. A backend_changed campaign follows it.
	BackendBundleDiffers
	// BackendBundleBehind: the backend has kept serving the bundle Watchdog's
	// current snapshot replaced across a stable run of reads. Watchdog is
	// ahead, so downloading the feed again would only fetch the bundle it
	// already holds.
	BackendBundleBehind
)

func (r BackendBundleRelation) String() string {
	switch r {
	case BackendBundleMatch:
		return "match"
	case BackendBundleDiffers:
		return "differs"
	case BackendBundleBehind:
		return "behind"
	default:
		return "unknown"
	}
}

type feedCheckState struct {
	fingerprint string
	check       StaticFeedCheck
}

type backendRelationState struct {
	fingerprint string
	relation    BackendBundleRelation
	debouncing  bool
}

// recordFeedCheck records the outcome of one completed feed attempt unless the
// campaign was canceled. failure is nil on success.
func (c *staticRefreshCoordinator) recordFeedCheck(server models.ObaServer, at time.Time, failure *StaticFeedError) {
	check := StaticFeedCheck{At: at, Success: failure == nil}
	if failure != nil {
		check.Reason = failure.Reason
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.feedChecks[server.ServerKey()] = feedCheckState{fingerprint: staticConfigFingerprint(server), check: check}
}

// ReplacedStaticHashLookup returns the content hash of the bundle that the
// bundle with the given hash replaced for server, or "" when it is not known.
type ReplacedStaticHashLookup func(ctx context.Context, server models.ObaServer, hash string) string

// SetReplacedStaticHashLookup registers where the replaced bundle's hash is
// looked up when Watchdog does not remember it, which is after a restart.
func (gs *GtfsService) SetReplacedStaticHashLookup(lookup ReplacedStaticHashLookup) {
	gs.ReplacedHashLookup = lookup
}

// replacedStaticHash looks up the bundle that hash replaced when this is the
// first snapshot published for the server's configuration. Later publications
// replace a snapshot the coordinator remembers.
func (gs *GtfsService) replacedStaticHash(ctx context.Context, server models.ObaServer, hash string) string {
	if gs.ReplacedHashLookup == nil {
		return ""
	}
	c := gs.refreshCoordinator
	c.mu.Lock()
	content, ok := c.snapshotContent[server.ServerKey()]
	c.mu.Unlock()
	if ok && content.fingerprint == staticConfigFingerprint(server) {
		return ""
	}
	return gs.ReplacedHashLookup(ctx, server, hash)
}

// supersedesLocked reports whether hash is the snapshot that Watchdog's
// current snapshot replaced under the same configuration. c.mu must be held.
func (c *staticRefreshCoordinator) supersedesLocked(key, fingerprint, hash string) bool {
	previous, ok := c.superseded[key]
	return ok && previous.fingerprint == fingerprint && previous.hash == hash
}

// relationIsLocked reports whether the recorded relation for this configuration
// is the given one. c.mu must be held.
func (c *staticRefreshCoordinator) relationIsLocked(key, fingerprint string, relation BackendBundleRelation) bool {
	state, ok := c.relations[key]
	return ok && state.fingerprint == fingerprint && state.relation == relation
}

// setRelationLocked records the relation and reports whether it changed.
// c.mu must be held.
func (c *staticRefreshCoordinator) setRelationLocked(key, fingerprint string, relation BackendBundleRelation, debouncing bool) bool {
	previous, ok := c.relations[key]
	changed := !ok || previous.fingerprint != fingerprint || previous.relation != relation || previous.debouncing != debouncing
	c.relations[key] = backendRelationState{fingerprint: fingerprint, relation: relation, debouncing: debouncing}
	return changed
}

// lookupKeys returns the keys an entry's state may be recorded under: its own,
// then the server-scoped key, because agency entries of a server-scoped
// configuration share the campaign of the configured server entry.
func lookupKeys(server models.ObaServer) []string {
	keys := []string{server.ServerKey()}
	if server.AgencyID != "" {
		keys = append(keys, models.ServerKey(server.ObaBaseURL, ""))
	}
	return keys
}

// syncLookupKeys returns the keys whose coordinator state belongs to server.
// An agency entry synthesized for a server-scoped configuration falls back to
// the server-scoped key; a separately configured agency-scoped entry owns its
// own campaign and reads only its own key.
func (gs *GtfsService) syncLookupKeys(server models.ObaServer) []string {
	if gs.StaticStore != nil && gs.StaticStore.IsConfiguredAgencyEntry(server.ServerKey()) {
		return []string{server.ServerKey()}
	}
	return lookupKeys(server)
}

type syncLookupTarget struct {
	key         string
	fingerprint string
}

// syncLookupTargets returns the keys and expected config fingerprints whose
// coordinator state belongs to server. Computed before locking refreshCoordinator
// so StaticStore.mu and refreshCoordinator.mu never nest.
func (gs *GtfsService) syncLookupTargets(server models.ObaServer) []syncLookupTarget {
	keys := gs.syncLookupKeys(server)
	targets := make([]syncLookupTarget, 0, len(keys))
	serverKey := models.ServerKey(server.ObaBaseURL, "")
	for _, key := range keys {
		targets = append(targets, syncLookupTarget{
			key:         key,
			fingerprint: gs.staticConfigFingerprintForKey(server, key, serverKey),
		})
	}
	return targets
}

// LastStaticFeedCheck returns the result of the entry's last completed feed
// attempt, whatever started it.
func (gs *GtfsService) LastStaticFeedCheck(server models.ObaServer) (StaticFeedCheck, bool) {
	targets := gs.syncLookupTargets(server)
	c := gs.refreshCoordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, target := range targets {
		if state, ok := c.feedChecks[target.key]; ok && state.fingerprint == target.fingerprint {
			return state.check, true
		}
	}
	return StaticFeedCheck{}, false
}

// StaticCampaignActive reports whether a static refresh campaign is currently
// active for the server.
func (gs *GtfsService) StaticCampaignActive(server models.ObaServer) bool {
	targets := gs.syncLookupTargets(server)
	c := gs.refreshCoordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, target := range targets {
		if active, ok := c.active[target.key]; ok && active.fingerprint == target.fingerprint {
			return true
		}
	}
	return false
}

// SetStaticRefreshClock replaces the clock that times backend hash runs, so
// tests in other packages need not wait out the stable duration.
func (gs *GtfsService) SetStaticRefreshClock(now func() time.Time) {
	c := gs.refreshCoordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// BackendHashConfirmationWindow is the time to allow for a normal run of
// backend checks before giving up on a pending confirmation. The extra tick
// lets collection observe the result when metadata and metric checks run in
// parallel, including when a bundle is replaced just after a metadata check.
func (gs *GtfsService) BackendHashConfirmationWindow() time.Duration {
	c := gs.refreshCoordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	return max(backendHashStableFor, (backendHashStableTicks+1)*c.checkInterval)
}

// staticConfigFingerprintForKey returns the fingerprint expected for server
// under key, falling back to the server-scoped parent's configured AgencyName
// for discovered agencies so non-empty parent AgencyNames still match.
func (gs *GtfsService) staticConfigFingerprintForKey(server models.ObaServer, key, serverScopedKey string) string {
	if server.AgencyID != "" && key == serverScopedKey {
		serverScoped := server
		serverScoped.AgencyID = ""
		if parent, ok := gs.StaticStore.ConfiguredServer(key); ok {
			serverScoped.AgencyName = parent.AgencyName
		} else {
			serverScoped.AgencyName = ""
		}
		return staticConfigFingerprint(serverScoped)
	}
	return staticConfigFingerprint(server)
}

// BackendBundleSyncState returns the backend's relation to Watchdog's bundle
// and whether a debounce run is currently in progress, under a single lock acquisition.
func (gs *GtfsService) BackendBundleSyncState(server models.ObaServer) (BackendBundleRelation, bool) {
	targets := gs.syncLookupTargets(server)
	c := gs.refreshCoordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, target := range targets {
		if state, ok := c.relations[target.key]; ok && state.fingerprint == target.fingerprint {
			return state.relation, state.debouncing
		}
	}
	return BackendBundleUnknown, false
}

// BackendBundleRelation returns how the backend's bundle related to
// Watchdog's snapshot at the last usable hash comparison.
func (gs *GtfsService) BackendBundleRelation(server models.ObaServer) BackendBundleRelation {
	relation, _ := gs.BackendBundleSyncState(server)
	return relation
}

// BackendBundleDebouncing reports whether the backend's bundle relation is
// unknown while a debounce run is in progress.
func (gs *GtfsService) BackendBundleDebouncing(server models.ObaServer) bool {
	_, debouncing := gs.BackendBundleSyncState(server)
	return debouncing
}

// ClearBackendDebounce clears pending debounce state and returns the current
// relation and whether it cleared a pending comparison.
func (gs *GtfsService) ClearBackendDebounce(server models.ObaServer) (BackendBundleRelation, bool) {
	targets := gs.syncLookupTargets(server)
	c := gs.refreshCoordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	cleared := false
	for _, target := range targets {
		state, ok := c.relations[target.key]
		if !ok || state.fingerprint != target.fingerprint {
			continue
		}
		if !state.debouncing {
			return state.relation, cleared
		}
		delete(c.relations, target.key)
		cleared = true
	}
	return BackendBundleUnknown, cleared
}
