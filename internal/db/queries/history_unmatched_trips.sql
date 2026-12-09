-- Writes used by internal/history to record unmatched-trip episodes and their
-- trip metadata. They follow the unmatched-stop queries in
-- history_unmatched_stops.sql and run under the same rules (D31).

-- name: ListOpenUnmatchedTripEpisodesForServer :many
-- The first poll for a server after startup loads that server's open
-- episodes into memory, together with its open unmatched-stop episodes.
SELECT
    e.unmatched_trip_episode_id,
    e.reported_trip_id,
    e.agency_id,
    a.external_agency_id,
    t.oba_trip_id,
    e.last_reported_at
FROM unmatched_trip_episode e
JOIN agency a ON a.agency_id = e.agency_id
JOIN onebusaway_server srv ON srv.server_id = a.server_id
JOIN reported_trip t ON t.reported_trip_id = e.reported_trip_id
WHERE srv.normalized_base_url = @normalized_base_url
  AND e.closing_response_agency_id IS NULL;

-- name: InsertUnmatchedTripEpisode :one
INSERT INTO unmatched_trip_episode (
    reported_trip_id, agency_id, first_response_agency_id, last_reported_at
)
VALUES (@reported_trip_id, @agency_id, @first_response_agency_id, @last_reported_at)
RETURNING unmatched_trip_episode_id;

-- name: CloseUnmatchedTripEpisode :execrows
-- The same as CloseUnmatchedStopEpisode, for a trip.
UPDATE unmatched_trip_episode
SET closing_response_agency_id = @closing_response_agency_id::bigint,
    close_reason = @close_reason,
    last_reported_at = @last_reported_at
WHERE unmatched_trip_episode_id = @unmatched_trip_episode_id
  AND closing_response_agency_id IS NULL;

-- name: SaveUnmatchedTripLastReported :execrows
-- The same as SaveUnmatchedStopLastReported, for trips.
UPDATE unmatched_trip_episode e
SET last_reported_at = GREATEST(e.last_reported_at, v.last_reported_at)
FROM (
    SELECT unnest(@episode_ids::bigint[]) AS episode_id,
           unnest(@last_reported_at::timestamptz[]) AS last_reported_at
) v
WHERE e.unmatched_trip_episode_id = v.episode_id
  AND e.closing_response_agency_id IS NULL;

-- name: GetNewestTripMetadataForTrip :one
-- The newest metadata row of a reported trip, by its version's published_at.
SELECT sqlc.embed(v)
FROM trip_metadata_version v
JOIN gtfs_static_version g ON g.gtfs_static_version_id = v.gtfs_static_version_id
WHERE v.reported_trip_id = @reported_trip_id
ORDER BY g.published_at DESC, v.trip_metadata_version_id DESC
LIMIT 1;

-- name: GetNewestLinkedTripMetadata :one
-- The newest metadata row linked to an episode, by its version's published_at.
SELECT sqlc.embed(v)
FROM unmatched_trip_episode_metadata m
JOIN trip_metadata_version v ON v.trip_metadata_version_id = m.trip_metadata_version_id
JOIN gtfs_static_version g ON g.gtfs_static_version_id = v.gtfs_static_version_id
WHERE m.unmatched_trip_episode_id = @unmatched_trip_episode_id
ORDER BY g.published_at DESC, v.trip_metadata_version_id DESC
LIMIT 1;

-- name: InsertTripMetadataVersion :one
-- Returns the row for (version, trip), inserting it when it does not exist.
WITH inserted AS (
    INSERT INTO trip_metadata_version (
        gtfs_static_version_id, agency_id, reported_trip_id, static_trip_found,
        route_id, service_id, block_id
    )
    VALUES (
        @gtfs_static_version_id, @agency_id, @reported_trip_id, @static_trip_found,
        sqlc.narg('route_id'), sqlc.narg('service_id'), sqlc.narg('block_id')
    )
    ON CONFLICT (gtfs_static_version_id, reported_trip_id) DO NOTHING
    RETURNING trip_metadata_version_id
)
SELECT trip_metadata_version_id FROM inserted
UNION ALL
SELECT trip_metadata_version_id FROM trip_metadata_version
WHERE gtfs_static_version_id = @gtfs_static_version_id AND reported_trip_id = @reported_trip_id
LIMIT 1;

-- name: LinkUnmatchedTripEpisodeMetadata :exec
INSERT INTO unmatched_trip_episode_metadata (
    unmatched_trip_episode_id, trip_metadata_version_id, reported_trip_id, agency_id
)
VALUES (@unmatched_trip_episode_id, @trip_metadata_version_id, @reported_trip_id, @agency_id)
ON CONFLICT DO NOTHING;

-- name: InsertUnmatchedTripEpisodes :many
INSERT INTO unmatched_trip_episode (
    reported_trip_id, agency_id, first_response_agency_id, last_reported_at
)
SELECT unnest(@reported_trip_ids::bigint[]),
       unnest(@agency_ids::bigint[]),
       unnest(@first_response_agency_ids::bigint[]),
       unnest(@last_reported_ats::timestamptz[])
RETURNING unmatched_trip_episode_id, reported_trip_id;

-- name: CloseUnmatchedTripEpisodes :execrows
UPDATE unmatched_trip_episode e
SET closing_response_agency_id = v.closing_response_agency_id,
    close_reason = v.close_reason,
    last_reported_at = v.last_reported_at
FROM (
    SELECT unnest(@episode_ids::bigint[]) AS episode_id,
           unnest(@closing_response_agency_ids::bigint[]) AS closing_response_agency_id,
           unnest(@close_reasons::text[]) AS close_reason,
           unnest(@last_reported_ats::timestamptz[]) AS last_reported_at
) v
WHERE e.unmatched_trip_episode_id = v.episode_id
  AND e.closing_response_agency_id IS NULL;

-- name: InsertTripMetadataVersions :many
WITH input AS (
    SELECT DISTINCT unnest(@gtfs_static_version_ids::bigint[]) AS gtfs_static_version_id,
                    unnest(@agency_ids::bigint[]) AS agency_id,
                    unnest(@reported_trip_ids::bigint[]) AS reported_trip_id,
                    unnest(@static_trip_founds::boolean[]) AS static_trip_found,
                    unnest(@route_ids::text[]) AS route_id,
                    unnest(@service_ids::text[]) AS service_id,
                    unnest(@block_ids::text[]) AS block_id
),
inserted AS (
    INSERT INTO trip_metadata_version (
        gtfs_static_version_id, agency_id, reported_trip_id, static_trip_found,
        route_id, service_id, block_id
    )
    SELECT gtfs_static_version_id, agency_id, reported_trip_id, static_trip_found,
           NULLIF(route_id, ''), NULLIF(service_id, ''), NULLIF(block_id, '')
    FROM input
    ON CONFLICT (gtfs_static_version_id, reported_trip_id) DO NOTHING
    RETURNING trip_metadata_version_id, reported_trip_id
)
SELECT i.trip_metadata_version_id, i.reported_trip_id FROM inserted i
UNION ALL
SELECT v.trip_metadata_version_id, v.reported_trip_id
FROM trip_metadata_version v
JOIN input inp ON v.gtfs_static_version_id = inp.gtfs_static_version_id AND v.reported_trip_id = inp.reported_trip_id
WHERE NOT EXISTS (
    SELECT 1 FROM inserted i WHERE i.reported_trip_id = inp.reported_trip_id
);

-- name: LinkUnmatchedTripEpisodeMetadatas :exec
INSERT INTO unmatched_trip_episode_metadata (
    unmatched_trip_episode_id, trip_metadata_version_id, reported_trip_id, agency_id
)
SELECT unnest(@unmatched_trip_episode_ids::bigint[]),
       unnest(@trip_metadata_version_ids::bigint[]),
       unnest(@reported_trip_ids::bigint[]),
       unnest(@agency_ids::bigint[])
ON CONFLICT DO NOTHING;

-- name: GetNewestTripMetadataForTrips :many
SELECT DISTINCT ON (v.reported_trip_id)
    v.trip_metadata_version_id,
    v.gtfs_static_version_id,
    v.agency_id,
    v.reported_trip_id,
    v.static_trip_found,
    v.route_id,
    v.service_id,
    v.block_id
FROM trip_metadata_version v
JOIN gtfs_static_version g ON g.gtfs_static_version_id = v.gtfs_static_version_id
WHERE v.reported_trip_id = ANY(@reported_trip_ids::bigint[])
ORDER BY v.reported_trip_id, g.published_at DESC, v.trip_metadata_version_id DESC;
