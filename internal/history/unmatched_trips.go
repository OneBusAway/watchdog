package history

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"watchdog.onebusaway.org/internal/db/dbgen"
	"watchdog.onebusaway.org/internal/gtfs"
	"watchdog.onebusaway.org/internal/models"
)

// Unmatched trips are the IDs OBA lists in realtimeTripIDsUnmatched. Their
// episodes follow the unmatched-stop rules in unmatched_episodes.go; this
// file holds what differs: the static facts of a trip.
//
// A trip ID is stored and looked up exactly as OBA reported it. Watchdog does
// not strip agency prefixes or otherwise rewrite IDs, so the facts are only
// meaningful when the operator gives Watchdog the same static GTFS the OBA
// backend uses: the same feed, or, when the backend merges several feeds,
// a merged feed whose IDs match the ones the backend's merge produces. When
// they differ, a trip the backend knows can be recorded with
// static_trip_found = false; that is a configuration problem for the operator
// to fix, not something Watchdog tries to correct.

// tripFacts are the static facts of a trip_metadata_version row.
type tripFacts struct {
	found     bool
	routeID   *string
	serviceID *string
	blockID   *string
}

// tripFactsFor returns the facts of a trip looked up in the compiled
// schedule. An empty ID is recorded as absent.
func tripFactsFor(lookup gtfs.TripLookup) tripFacts {
	if !lookup.Found {
		return tripFacts{}
	}
	return tripFacts{
		found:     true,
		routeID:   nonEmptyText(lookup.Trip.RouteID),
		serviceID: nonEmptyText(lookup.Trip.ServiceID),
		blockID:   nonEmptyText(lookup.Trip.BlockID),
	}
}

func nonEmptyText(s string) *string {
	if s == "" {
		return nil
	}
	clean := cleanText(s)
	return &clean
}

func tripFactsFromRow(row dbgen.TripMetadataVersion) tripFacts {
	return tripFacts{
		found:     row.StaticTripFound,
		routeID:   row.RouteID,
		serviceID: row.ServiceID,
		blockID:   row.BlockID,
	}
}

func (f tripFacts) equal(other tripFacts) bool {
	return f.found == other.found &&
		equalPtr(f.routeID, other.routeID) &&
		equalPtr(f.serviceID, other.serviceID) &&
		equalPtr(f.blockID, other.blockID)
}

// staticTripIndex looks trips up in the compiled schedule of the reporting
// agency.
type staticTripIndex struct {
	store  *gtfs.StaticStore
	server models.ObaServer
	// lookupTrip is HistoryService.lookupTrip; nil reads the store.
	lookupTrip func(serverKey, tripID string) gtfs.TripLookup
}

func (h *HistoryService) newStaticTripIndex(server models.ObaServer) *staticTripIndex {
	return &staticTripIndex{store: h.staticStore, server: server, lookupTrip: h.lookupTrip}
}

// lookup finds a trip in the reporting agency's compiled schedule. It reports
// false when the result cannot be tied to version: no schedule with a trip
// index is available, or the static snapshots are not the ones version was
// recorded from. The static store and its schedules are replaced together
// under the refresh lock, so snapshots that match version both before and
// after the lookup mean the schedule read belongs to version too.
func (x *staticTripIndex) lookup(version staticVersion, agencyID, tripID string) (gtfs.TripLookup, bool) {
	if x.store == nil || !x.matches(version, agencyID) {
		return gtfs.TripLookup{}, false
	}
	serverKey := models.ServerKey(x.server.ObaBaseURL, agencyID)
	var lookup gtfs.TripLookup
	if x.lookupTrip != nil {
		lookup = x.lookupTrip(serverKey, tripID)
	} else {
		lookup = x.store.ScheduleStore().LookupTrip(serverKey, tripID)
	}
	if !lookup.ScheduleAvailable || !x.matches(version, agencyID) {
		return gtfs.TripLookup{}, false
	}
	return lookup, true
}

// matches reports whether the snapshots stored now for agencyID are the ones
// version was recorded from.
func (x *staticTripIndex) matches(version staticVersion, agencyID string) bool {
	keys := []string{models.ServerKey(x.server.ObaBaseURL, agencyID)}
	if x.server.IsServerScoped() {
		keys = append(keys, x.server.ServerKey())
	}
	for _, key := range keys {
		if staticSnapshot(x.store, key) != version.snapshots[key] {
			return false
		}
	}
	return true
}

// linkOpenedTripMetadata is trigger 1 for a trip: link a newly opened episode
// to the newest metadata row of its trip when the facts are unchanged,
// otherwise to a row for the current static version.
func linkOpenedTripMetadata(ctx context.Context, q *dbgen.Queries, versionID int64, episode *openEpisode, facts tripFacts) error {
	metadataID := int64(0)
	newest, err := q.GetNewestTripMetadataForTrip(ctx, episode.reportedID)
	switch {
	case err == nil && tripFactsFromRow(newest.TripMetadataVersion).equal(facts):
		metadataID = newest.TripMetadataVersion.TripMetadataVersionID
	case err == nil || errors.Is(err, pgx.ErrNoRows):
		metadataID, err = insertTripMetadata(ctx, q, versionID, episode, facts)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("newest trip metadata: %w", err)
	}
	return linkTripEpisodeMetadata(ctx, q, episode, metadataID)
}

// recordTripMetadataForVersion is trigger 2 for one open unmatched-trip
// episode.
func recordTripMetadataForVersion(ctx context.Context, q *dbgen.Queries, version staticVersion, episode *openEpisode, key unmatchedKey, trips *staticTripIndex) error {
	lookup, ok := trips.lookup(version, key.agencyID, key.id)
	if !ok {
		return nil
	}
	facts := tripFactsFor(lookup)
	newest, err := q.GetNewestLinkedTripMetadata(ctx, episode.episodeID)
	if err == nil && tripFactsFromRow(newest.TripMetadataVersion).equal(facts) {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("newest linked metadata for trip %q: %w", key.id, err)
	}
	metadataID, err := insertTripMetadata(ctx, q, version.id, episode, facts)
	if err != nil {
		return fmt.Errorf("metadata for trip %q: %w", key.id, err)
	}
	if err := linkTripEpisodeMetadata(ctx, q, episode, metadataID); err != nil {
		return fmt.Errorf("link metadata for trip %q: %w", key.id, err)
	}
	return nil
}

// insertTripMetadata returns the trip's metadata row for versionID, inserting
// it when it does not exist yet.
func insertTripMetadata(ctx context.Context, q *dbgen.Queries, versionID int64, episode *openEpisode, facts tripFacts) (int64, error) {
	id, err := q.InsertTripMetadataVersion(ctx, dbgen.InsertTripMetadataVersionParams{
		GtfsStaticVersionID: versionID,
		AgencyID:            episode.agencyID,
		ReportedTripID:      episode.reportedID,
		StaticTripFound:     facts.found,
		RouteID:             facts.routeID,
		ServiceID:           facts.serviceID,
		BlockID:             facts.blockID,
	})
	if err != nil {
		return 0, fmt.Errorf("insert trip metadata: %w", err)
	}
	return id, nil
}

func linkTripEpisodeMetadata(ctx context.Context, q *dbgen.Queries, episode *openEpisode, metadataID int64) error {
	if err := q.LinkUnmatchedTripEpisodeMetadata(ctx, dbgen.LinkUnmatchedTripEpisodeMetadataParams{
		UnmatchedTripEpisodeID: episode.episodeID,
		TripMetadataVersionID:  metadataID,
		ReportedTripID:         episode.reportedID,
		AgencyID:               episode.agencyID,
	}); err != nil {
		return fmt.Errorf("link trip metadata: %w", err)
	}
	return nil
}
