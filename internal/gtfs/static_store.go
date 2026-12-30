package gtfs

import (
	"sort"
	"strings"
	"sync"
	"time"

	"watchdog.onebusaway.org/internal/models"
)

type StaticRefreshState struct {
	LastAttempt time.Time
	Success     bool
	Retrying    bool
	GaveUp      bool
}

// StaticStore is a thread-safe in-memory store for GTFS static bundles,
// indexed by server key (oba_base_url + agency_id). It allows concurrent access
// to GTFS data using read-write locks using a sync.RWMutex.
type StaticStore struct {
	mu                sync.RWMutex
	refreshMu         sync.Mutex
	data              map[string]*models.StaticData
	schedules         *ScheduleStore
	tripIndexDisabled bool
	configured        map[string]models.ObaServer
	configurationSet  bool

	// lastFetched records when Watchdog last downloaded the GTFS static bundle
	// for each server key. It backs the `gtfs_bundle_last_fetched_timestamp_seconds`
	// Prometheus metric.
	//
	// Why this exists: the OBA server's unmatched-stop list is relative to the
	// bundle it has active, while Watchdog resolves those IDs against its own
	// bundle snapshot (refreshed every 24h). The two can drift apart, causing
	// `oba_unmatched_stop_unresolved` to be non-zero even though there is no real
	// problem with the feed.
	//
	// How it helps:
	//   - Shows how stale Watchdog's snapshot is relative to the OBA server.
	//   - Correlates `oba_unmatched_stop_unresolved` with bundle age: drift right
	//     after a fresh fetch indicates a genuine feed content mismatch, whereas
	//     drift on an old snapshot is an expected refresh-timing artifact.
	lastFetched  map[string]time.Time
	refreshState map[string]StaticRefreshState
}

// NewStaticStore initializes and returns a new instance of StaticStore.
// The underlying map is lazily initialized on first use in Set.
//
// Returns:
//   - *StaticStore: A new, empty StaticStore instance.
func NewStaticStore() *StaticStore {
	s := &StaticStore{}
	s.schedules = s.newScheduleStore(true)
	return s
}

// newScheduleStore builds the ScheduleStore that s owns. It takes
// tripIndexEnabled instead of reading s.tripIndexDisabled itself, because the
// lazy branch of ScheduleStore calls it while holding s.mu and sync.RWMutex is
// not re-entrant. Callers read the flag under whichever lock they already hold.
func (s *StaticStore) newScheduleStore(tripIndexEnabled bool) *ScheduleStore {
	schedules := NewScheduleStore()
	schedules.preserve = s.IsConfiguredAgencyEntry
	schedules.SetTripIndexEnabled(tripIndexEnabled)
	return schedules
}

// SetTripIndexEnabled controls whether ScheduleSnapshots retain per-trip
// lookup/classification data.
func (s *StaticStore) SetTripIndexEnabled(enabled bool) {
	s.mu.Lock()
	s.tripIndexDisabled = !enabled
	schedules := s.schedules
	s.mu.Unlock()
	if schedules != nil {
		schedules.SetTripIndexEnabled(enabled)
	}
}

// TripIndexEnabled reports whether ScheduleSnapshots should retain the per-trip index.
func (s *StaticStore) TripIndexEnabled() bool {
	return s.ScheduleStore().TripIndexEnabled()
}

func (s *StaticStore) ScheduleStore() *ScheduleStore {
	s.mu.RLock()
	schedules := s.schedules
	s.mu.RUnlock()
	if schedules != nil {
		return schedules
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.schedules == nil {
		s.schedules = s.newScheduleStore(!s.tripIndexDisabled)
	}
	return s.schedules
}

// WithRefreshLock serializes static publication with configuration pruning.
func (s *StaticStore) WithRefreshLock(fn func()) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	fn()
}

func (s *StaticStore) SetConfiguredServers(servers []models.ObaServer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configured = make(map[string]models.ObaServer, len(servers))
	for _, server := range servers {
		s.configured[server.ServerKey()] = server
	}
	s.configurationSet = true
}

// IsConfigured reports whether the entry still matches the configured static identity.
func (s *StaticStore) IsConfigured(server models.ObaServer) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isConfiguredLocked(server)
}

// isConfiguredLocked compares static identity while the caller holds s.mu for reading or writing.
func (s *StaticStore) isConfiguredLocked(server models.ObaServer) bool {
	if !s.configurationSet {
		return true
	}
	configured, ok := s.configured[server.ServerKey()]
	// Compare only static-relevant identity, matching the refresh campaign
	// fingerprint: an API-key or GTFS-RT-only change must not orphan a running
	// static campaign whose fingerprint is unchanged.
	return ok && staticConfigFingerprint(configured) == staticConfigFingerprint(server)
}

// configuredAgencyEntryLocked reports whether key belongs to a separately
// configured agency-scoped entry. A server-scoped entry may share its
// oba_base_url with such entries, so its cleanup must leave their keys alone.
// Callers must hold s.mu.
func (s *StaticStore) configuredAgencyEntryLocked(key string) bool {
	configured, ok := s.configured[key]
	return ok && !configured.IsServerScoped()
}

// IsConfiguredAgencyEntry reports whether serverKey belongs to a separately
// configured agency-scoped entry. A server-scoped entry may share its
// oba_base_url with such entries, so server-scoped discovery, cleanup, and
// metric reconciliation must leave their keys alone.
func (s *StaticStore) IsConfiguredAgencyEntry(serverKey string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.configuredAgencyEntryLocked(serverKey)
}

// HasConfiguredAgencyEntryForServer reports whether any separately configured
// agency-scoped entry shares baseURL.
func (s *StaticStore) HasConfiguredAgencyEntryForServer(baseURL string) bool {
	if s == nil {
		return false
	}
	prefix := models.ServerKeyPrefix(baseURL)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, server := range s.configured {
		if !server.IsServerScoped() && strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// ConfiguredServers returns a copy of the currently configured server entries.
func (s *StaticStore) ConfiguredServers() []models.ObaServer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	servers := make([]models.ObaServer, 0, len(s.configured))
	for _, server := range s.configured {
		servers = append(servers, server)
	}
	sort.Slice(servers, func(i, j int) bool {
		return servers[i].ServerKey() < servers[j].ServerKey()
	})
	return servers
}

// ConfiguredServer returns the configured entry for serverKey when configuration
// has been loaded.
func (s *StaticStore) ConfiguredServer(serverKey string) (models.ObaServer, bool) {
	if s == nil {
		return models.ObaServer{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.configurationSet {
		return models.ObaServer{}, false
	}
	server, ok := s.configured[serverKey]
	return server, ok
}

// ReplaceServerSnapshot publishes one complete static snapshot and retires
// server-scoped agencies that disappeared from it.
func (s *StaticStore) ReplaceServerSnapshot(server models.ObaServer, snapshots map[string]*models.StaticData, fetchedAt time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]*models.StaticData)
	}
	if s.lastFetched == nil {
		s.lastFetched = make(map[string]time.Time)
	}
	var removed []string
	if server.IsServerScoped() {
		for key := range s.data {
			if s.ownsSnapshotKeyLocked(server, key) {
				if _, retained := snapshots[key]; !retained {
					removed = append(removed, key)
					delete(s.data, key)
					delete(s.lastFetched, key)
				}
			}
		}
	}
	for key, snapshot := range snapshots {
		if server.IsServerScoped() && s.configuredAgencyEntryLocked(key) {
			continue
		}
		s.data[key] = snapshot
		s.lastFetched[key] = fetchedAt
	}
	return removed
}

// TouchServerSnapshot records a fresh fetch time for every snapshot the
// server already holds, without replacing them. A refresh that downloads
// byte-identical feeds uses it to confirm the bundle is current. It reports
// false when the server holds no snapshot, so the caller publishes instead.
func (s *StaticStore) TouchServerSnapshot(server models.ObaServer, fetchedAt time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastFetched == nil {
		s.lastFetched = make(map[string]time.Time)
	}
	touched := false
	for key := range s.data {
		if s.ownsSnapshotKeyLocked(server, key) {
			s.lastFetched[key] = fetchedAt
			touched = true
		}
	}
	return touched
}

// ownsSnapshotKeyLocked reports whether key holds a snapshot published by
// server. A server-scoped entry owns every key under its base URL except those
// a separately configured agency-scoped entry publishes.
func (s *StaticStore) ownsSnapshotKeyLocked(server models.ObaServer, key string) bool {
	return server.OwnsServerKey(key) && !(server.IsServerScoped() && s.configuredAgencyEntryLocked(key))
}

// Set stores the given GTFS static data for the specified server key.
// If the internal map is not initialized, it creates it.
// This method is thread-safe and uses a write lock.
//
// Parameters:
//   - serverKey: The composite server key (oba_base_url + agency_id).
//   - newData: A pointer to the GTFS static data to store.
func (s *StaticStore) Set(serverKey string, newData *models.StaticData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]*models.StaticData)
	}
	s.data[serverKey] = newData
}

// Get retrieves the GTFS static data for the specified server key.
// This method is thread-safe and uses a read lock.
//
// Parameters:
//   - serverKey: The composite server key (oba_base_url + agency_id).
//
// Returns:
//   - *remoteGtfs.Static: A pointer to the GTFS static data, if present.
//   - bool: True if data exists for the given server key, false otherwise.
func (s *StaticStore) Get(serverKey string) (*models.StaticData, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, exists := s.data[serverKey]
	return data, exists
}

// Range invokes fn for every (serverKey, *StaticData) pair in the store.
// Iteration stops early if fn returns false. Used by the server-scope
// resolver to enumerate agencies whose static bundles are stored for a
// particular oba_base_url.
//
// The store is read-locked for the duration of iteration; callers must not
// call Set / SetFetchTime from inside fn or they will deadlock.
func (s *StaticStore) Range(fn func(serverKey string, data *models.StaticData) bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for k, v := range s.data {
		if !fn(k, v) {
			return
		}
	}
}

// SetFetchTime records when the GTFS static bundle was last downloaded for the
// specified server key. If the internal map is not initialized, it creates it.
// This method is thread-safe and uses a write lock.
func (s *StaticStore) SetFetchTime(serverKey string, fetchTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastFetched == nil {
		s.lastFetched = make(map[string]time.Time)
	}
	s.lastFetched[serverKey] = fetchTime
}

// GetFetchTime returns when the GTFS static bundle was last downloaded for the
// specified server key. It returns the timestamp and a boolean indicating whether
// a fetch time is recorded.
func (s *StaticStore) GetFetchTime(serverKey string) (time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fetchTime, exists := s.lastFetched[serverKey]
	return fetchTime, exists
}

func (s *StaticStore) SetRefreshState(server models.ObaServer, state StaticRefreshState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshState == nil {
		s.refreshState = make(map[string]StaticRefreshState)
	}
	s.refreshState[server.ServerKey()] = state
}

func (s *StaticStore) GetRefreshState(server models.ObaServer) (StaticRefreshState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	state, ok := s.refreshState[server.ServerKey()]
	if !ok && server.AgencyID != "" {
		state, ok = s.refreshState[models.ServerKey(server.ObaBaseURL, "")]
	}
	return state, ok
}

func (s *StaticStore) BundleState(server models.ObaServer, now time.Time, currentMaxAge time.Duration) (current, usable bool) {
	usable = s.ScheduleStore().CoversDate(server.ServerKey(), now)
	fetchedAt, fetched := s.GetFetchTime(server.ServerKey())
	refresh, attempted := s.GetRefreshState(server)
	current = usable && fetched && attempted && refresh.Success && !fetchedAt.After(now) && now.Sub(fetchedAt) <= currentMaxAge
	return current, usable
}

// Prune removes every entry whose server key the keep predicate rejects,
// including its recorded fetch time, and returns the removed keys.
//
// Watchdog's server list can change at runtime (--config-url), and without
// this a departed server's parsed bundle stays resident for the life of the
// process. Callers pass a predicate rather than a key set because a
// server-scoped entry legitimately owns every key under its oba_base_url.
func (s *StaticStore) Prune(keep func(serverKey string) bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var removed []string
	for serverKey := range s.data {
		if !keep(serverKey) {
			removed = append(removed, serverKey)
			delete(s.data, serverKey)
			delete(s.lastFetched, serverKey)
		}
	}
	// A fetch time can outlive its bundle if a download failed after the
	// timestamp was recorded, so sweep that map independently.
	for serverKey := range s.lastFetched {
		if !keep(serverKey) {
			removed = append(removed, serverKey)
			delete(s.lastFetched, serverKey)
		}
	}
	for serverKey := range s.refreshState {
		if !keep(serverKey) {
			delete(s.refreshState, serverKey)
		}
	}
	if s.schedules != nil {
		removed = append(removed, s.schedules.Prune(keep)...)
	}
	return removed
}
