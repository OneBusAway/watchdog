package history

import (
	"context"
	"errors"
	"fmt"
	"strings"

	remoteGtfs "github.com/OneBusAway/go-gtfs"
	"github.com/jackc/pgx/v5"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/geo"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

// clusterSchemeStep names the cluster scheme write in logs, Sentry and the
// write failure counter.
const clusterSchemeStep = "cluster_scheme"

// The cluster scheme every stop_cluster_assignment row is written under.
const (
	clusterSchemeVersion     = "s2_l13_root_station_v1"
	clusterS2Level           = 13
	clusterStationGrouping   = "root_parent_station"
	clusterSchemeDescription = "S2 level-13 cell of the stop coordinates and the root of the stop parent_station chain"
)

// cleanText makes GTFS text storable: PostgreSQL rejects invalid UTF-8 and
// NUL, and one rejected row would roll back the whole write.
func cleanText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
}

// stopFacts are the static facts of a stop_metadata_version row.
type stopFacts struct {
	found           bool
	name            *string
	latitude        *float64
	longitude       *float64
	parentStationID *string
	locationType    *int16
}

// stopFactsFor returns the facts for a stop looked up in a static snapshot.
// Coordinates outside the valid range are recorded as absent, since the
// schema rejects them and a rejected row would fail every write that opens
// the stop.
func stopFactsFor(stop remoteGtfs.Stop, found bool) stopFacts {
	if !found {
		return stopFacts{}
	}
	name := cleanText(stop.Name)
	facts := stopFacts{found: true, name: &name}
	if stop.Latitude != nil && stop.Longitude != nil && geo.IsValidLatLon(*stop.Latitude, *stop.Longitude) {
		lat, lon := *stop.Latitude, *stop.Longitude
		facts.latitude, facts.longitude = &lat, &lon
	}
	if stop.Parent != nil {
		parentID := cleanText(stop.Parent.Id)
		facts.parentStationID = &parentID
	}
	if t := int(stop.Type); t >= 0 && t <= 5 {
		locationType := int16(t)
		facts.locationType = &locationType
	}
	return facts
}

func stopFactsFromRow(row dbgen.StopMetadataVersion) stopFacts {
	return stopFacts{
		found:           row.StaticStopFound,
		name:            row.StopName,
		latitude:        row.Latitude,
		longitude:       row.Longitude,
		parentStationID: row.ParentStationID,
		locationType:    row.LocationType,
	}
}

func (f stopFacts) equal(other stopFacts) bool {
	return f.found == other.found &&
		equalPtr(f.name, other.name) &&
		equalPtr(f.latitude, other.latitude) &&
		equalPtr(f.longitude, other.longitude) &&
		equalPtr(f.parentStationID, other.parentStationID) &&
		equalPtr(f.locationType, other.locationType)
}

// staticStopIndex looks stops up in Watchdog's static snapshots, indexing
// each snapshot once per write.
type staticStopIndex struct {
	store  *gtfs.StaticStore
	server models.ObaServer
	// data pins the snapshot read for each key, so matches and lookup see
	// the same one.
	data  map[string]*models.StaticData
	byKey map[string]map[string]remoteGtfs.Stop
}

func newStaticStopIndex(store *gtfs.StaticStore, server models.ObaServer) *staticStopIndex {
	return &staticStopIndex{
		store:  store,
		server: server,
		data:   make(map[string]*models.StaticData),
		byKey:  make(map[string]map[string]remoteGtfs.Stop),
	}
}

// lookup finds a stop in the agency's snapshot, falling back to the server
// key's snapshot in server mode.
func (x *staticStopIndex) lookup(agencyID, stopID string) (remoteGtfs.Stop, bool) {
	for _, key := range x.keys(agencyID) {
		if stop, ok := x.stops(key)[stopID]; ok {
			return stop, true
		}
	}
	return remoteGtfs.Stop{}, false
}

func (x *staticStopIndex) keys(agencyID string) []string {
	keys := []string{models.ServerKey(x.server.ObaBaseURL, agencyID)}
	if x.server.IsServerScoped() {
		keys = append(keys, x.server.ServerKey())
	}
	return keys
}

// matches reports whether the snapshots a lookup for agencyID reads are the
// ones version was recorded from.
func (x *staticStopIndex) matches(version staticVersion, agencyID string) bool {
	for _, key := range x.keys(agencyID) {
		if x.snapshot(key) != version.snapshots[key] {
			return false
		}
	}
	return true
}

func (x *staticStopIndex) snapshot(serverKey string) *models.StaticData {
	if data, ok := x.data[serverKey]; ok {
		return data
	}
	data := staticSnapshot(x.store, serverKey)
	x.data[serverKey] = data
	return data
}

// staticSnapshot returns the snapshot stored under serverKey, or nil.
func staticSnapshot(store *gtfs.StaticStore, serverKey string) *models.StaticData {
	if store == nil {
		return nil
	}
	data, _ := store.Get(serverKey)
	return data
}

func (x *staticStopIndex) stops(serverKey string) map[string]remoteGtfs.Stop {
	if stops, ok := x.byKey[serverKey]; ok {
		return stops
	}
	var stops map[string]remoteGtfs.Stop
	if data := x.snapshot(serverKey); data != nil {
		stops = make(map[string]remoteGtfs.Stop, len(data.Stops))
		for _, stop := range data.Stops {
			// Keep the first occurrence, as gtfs.GetStopLocationsByIDs does.
			if _, seen := stops[stop.Id]; !seen {
				stops[stop.Id] = stop
			}
		}
	}
	x.byKey[serverKey] = stops
	return stops
}

// linkOpenedEpisodeMetadata is trigger 1: link a newly opened episode to the
// newest metadata row of its stop when the facts are unchanged, otherwise to
// a row for the current static version.
type preparedStop struct {
	stop  remoteGtfs.Stop
	facts stopFacts
}

// prepare resolves the static facts for a stop lookup when the in-memory
// snapshots still match version.
func (x *staticStopIndex) prepare(version staticVersion, agencyID, stopID string) (preparedStop, bool) {
	if !x.matches(version, agencyID) {
		return preparedStop{}, false
	}
	stop, found := x.lookup(agencyID, stopID)
	return preparedStop{
		stop:  stop,
		facts: stopFactsFor(stop, found),
	}, true
}

func linkOpenedEpisodeMetadata(ctx context.Context, q *dbgen.Queries, versionID int64, episode *openEpisode, stop remoteGtfs.Stop, found bool, schemeEnsured *bool) error {
	facts := stopFactsFor(stop, found)
	metadataID := int64(0)
	newest, err := q.GetNewestStopMetadataForStop(ctx, episode.reportedID)
	switch {
	case err == nil && stopFactsFromRow(newest.StopMetadataVersion).equal(facts):
		metadataID = newest.StopMetadataVersion.StopMetadataVersionID
	case err == nil || errors.Is(err, pgx.ErrNoRows):
		metadataID, err = insertStopMetadata(ctx, q, versionID, episode, facts, stop, schemeEnsured)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("newest stop metadata: %w", err)
	}
	return linkEpisodeMetadata(ctx, q, episode, metadataID)
}

// recordStopMetadataFacts is trigger 2 for one open unmatched-stop episode
// whose static facts were resolved outside the write transaction.
func recordStopMetadataFacts(ctx context.Context, q *dbgen.Queries, versionID int64, episode *openEpisode, stopID string, prepared preparedStop, schemeEnsured *bool) error {
	newest, err := q.GetNewestLinkedStopMetadata(ctx, episode.episodeID)
	if err == nil && stopFactsFromRow(newest.StopMetadataVersion).equal(prepared.facts) {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("newest linked metadata for stop %q: %w", stopID, err)
	}
	metadataID, err := insertStopMetadata(ctx, q, versionID, episode, prepared.facts, prepared.stop, schemeEnsured)
	if err != nil {
		return fmt.Errorf("metadata for stop %q: %w", stopID, err)
	}
	if err := linkEpisodeMetadata(ctx, q, episode, metadataID); err != nil {
		return fmt.Errorf("link metadata for stop %q: %w", stopID, err)
	}
	return nil
}

// insertStopMetadata returns the stop's metadata row for versionID, inserting
// it when it does not exist yet. A newly inserted found row gets its cluster
// assignment.
func insertStopMetadata(ctx context.Context, q *dbgen.Queries, versionID int64, episode *openEpisode, facts stopFacts, stop remoteGtfs.Stop, schemeEnsured *bool) (int64, error) {
	row, err := q.InsertStopMetadataVersion(ctx, dbgen.InsertStopMetadataVersionParams{
		GtfsStaticVersionID: versionID,
		AgencyID:            episode.agencyID,
		ReportedStopID:      episode.reportedID,
		StaticStopFound:     facts.found,
		StopName:            facts.name,
		Latitude:            facts.latitude,
		Longitude:           facts.longitude,
		ParentStationID:     facts.parentStationID,
		LocationType:        facts.locationType,
	})
	if err != nil {
		return 0, fmt.Errorf("insert stop metadata: %w", err)
	}
	if row.Created && facts.found {
		if err := recordClusterAssignment(ctx, q, row.StopMetadataVersionID, stop, schemeEnsured); err != nil {
			return 0, err
		}
	}
	return row.StopMetadataVersionID, nil
}

func linkEpisodeMetadata(ctx context.Context, q *dbgen.Queries, episode *openEpisode, metadataID int64) error {
	if err := q.LinkUnmatchedStopEpisodeMetadata(ctx, dbgen.LinkUnmatchedStopEpisodeMetadataParams{
		UnmatchedStopEpisodeID: episode.episodeID,
		StopMetadataVersionID:  metadataID,
		ReportedStopID:         episode.reportedID,
		AgencyID:               episode.agencyID,
	}); err != nil {
		return fmt.Errorf("link stop metadata: %w", err)
	}
	return nil
}

// recordClusterAssignment assigns a stop's metadata row to its S2 cell and
// root station. A stop geo.GetClusterID cannot place gets no assignment.
func recordClusterAssignment(ctx context.Context, q *dbgen.Queries, metadataID int64, stop remoteGtfs.Stop, schemeEnsured *bool) error {
	cluster, ok := geo.GetClusterID(stop)
	if !ok {
		return nil
	}
	if schemeEnsured == nil || !*schemeEnsured {
		// The scheme is inserted at startup; inserting it here as well keeps
		// assignments working if that startup write failed.
		if err := ensureClusterScheme(ctx, q); err != nil {
			return err
		}
		if schemeEnsured != nil {
			*schemeEnsured = true
		}
	}
	if err := q.UpsertS2Cell(ctx, dbgen.UpsertS2CellParams{
		SchemeVersion:   clusterSchemeVersion,
		CellID:          cluster.ID,
		CellLevel:       clusterS2Level,
		CenterLatitude:  cluster.Latitude,
		CenterLongitude: cluster.Longitude,
	}); err != nil {
		return fmt.Errorf("upsert s2 cell %q: %w", cluster.ID, err)
	}
	var stationID, stationName *string
	if cluster.StationID != geo.NoStationID {
		id := cleanText(cluster.StationID)
		stationID = &id
		stationName = rootStationName(stop, cluster.StationID) // original ID
	}
	if err := q.InsertStopClusterAssignment(ctx, dbgen.InsertStopClusterAssignmentParams{
		StopMetadataVersionID: metadataID,
		SchemeVersion:         clusterSchemeVersion,
		CellID:                cluster.ID,
		RootStationID:         stationID,
		RootStationName:       stationName,
	}); err != nil {
		return fmt.Errorf("insert stop cluster assignment: %w", err)
	}
	return nil
}

// rootStationName returns the stop_name of the station stationID in the
// stop's parent_station chain, or nil when it is not there.
func rootStationName(stop remoteGtfs.Stop, stationID string) *string {
	slow, fast := &stop, &stop
	for slow != nil {
		if slow.Id == stationID {
			name := cleanText(slow.Name)
			return &name
		}
		slow = slow.Parent
		if fast != nil && fast.Parent != nil {
			fast = fast.Parent.Parent
		} else {
			fast = nil
		}
		if fast != nil && fast == slow {
			return nil
		}
	}
	return nil
}

func ensureClusterScheme(ctx context.Context, q *dbgen.Queries) error {
	if err := q.EnsureClusterScheme(ctx, dbgen.EnsureClusterSchemeParams{
		SchemeVersion:   clusterSchemeVersion,
		S2Level:         clusterS2Level,
		StationGrouping: clusterStationGrouping,
		Description:     clusterSchemeDescription,
	}); err != nil {
		return fmt.Errorf("ensure cluster scheme: %w", err)
	}
	return nil
}

// EnsureClusterScheme inserts the cluster scheme if it is missing. main calls
// it once at startup.
func (h *HistoryService) EnsureClusterScheme(ctx context.Context) {
	if h == nil || h.pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	h.write(ctx, clusterSchemeStep, writeTags{}, func(q *dbgen.Queries) error {
		return ensureClusterScheme(ctx, q)
	})
}
