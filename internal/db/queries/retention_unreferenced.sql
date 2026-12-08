-- name: DeleteUnreferencedOBAMetricsResponseAgencies :execrows
DELETE FROM onebusaway_metrics_response_agency ra
USING onebusaway_metrics_response r
WHERE r.response_id = ra.response_id
  AND r.observed_at < @cutoff::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM onebusaway_metrics_response_agency s
      JOIN unmatched_stop_episode e ON e.first_response_agency_id = s.response_agency_id
      WHERE s.response_id = r.response_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM onebusaway_metrics_response_agency s
      JOIN unmatched_stop_episode e ON e.closing_response_agency_id = s.response_agency_id
      WHERE s.response_id = r.response_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM onebusaway_metrics_response_agency s
      JOIN unmatched_trip_episode e ON e.first_response_agency_id = s.response_agency_id
      WHERE s.response_id = r.response_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM onebusaway_metrics_response_agency s
      JOIN unmatched_trip_episode e ON e.closing_response_agency_id = s.response_agency_id
      WHERE s.response_id = r.response_id
  );

-- name: DeleteUnreferencedOBAMetricsResponses :execrows
DELETE FROM onebusaway_metrics_response r
WHERE r.observed_at < @cutoff::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM onebusaway_metrics_response_agency ra WHERE ra.response_id = r.response_id
  );

-- name: DeleteUnreferencedVehiclePositionResponses :execrows
DELETE FROM vehicle_position_response r
WHERE r.observed_at < @cutoff::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_position_evidence ev
      WHERE ev.vehicle_position_response_id = r.vehicle_position_response_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_anomaly_episode e WHERE e.opening_response_id = r.vehicle_position_response_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_anomaly_episode e WHERE e.closing_response_id = r.vehicle_position_response_id
  );

-- name: DeleteUnlinkedStopClusterAssignments :execrows
DELETE FROM stop_cluster_assignment a
WHERE NOT EXISTS (
    SELECT 1 FROM unmatched_stop_episode_metadata m
    WHERE m.stop_metadata_version_id = a.stop_metadata_version_id
);

-- name: DeleteUnlinkedStopMetadataVersions :execrows
DELETE FROM stop_metadata_version v
WHERE NOT EXISTS (
    SELECT 1 FROM unmatched_stop_episode_metadata m
    WHERE m.stop_metadata_version_id = v.stop_metadata_version_id
)
  AND NOT EXISTS (
      SELECT 1 FROM stop_cluster_assignment a
      WHERE a.stop_metadata_version_id = v.stop_metadata_version_id
  );

-- name: DeleteUnlinkedTripMetadataVersions :execrows
DELETE FROM trip_metadata_version v
WHERE NOT EXISTS (
    SELECT 1 FROM unmatched_trip_episode_metadata m
    WHERE m.trip_metadata_version_id = v.trip_metadata_version_id
);

-- name: ListNewestServerScopedGTFSStaticVersions :many
-- The two newest versions per server: the current one and the one it replaced.
SELECT newest.gtfs_static_version_id
FROM (
    SELECT v.gtfs_static_version_id,
        row_number() OVER (PARTITION BY v.server_id
            ORDER BY v.published_at DESC, v.gtfs_static_version_id DESC) AS position
    FROM gtfs_static_version v
    JOIN onebusaway_server s ON s.server_id = v.server_id
    WHERE v.server_scoped
      AND s.normalized_base_url = ANY(@configured_base_urls::text[])
) newest
WHERE newest.position <= 2;

-- name: ListNewestAgencyScopedGTFSStaticVersions :many
-- The two newest versions per agency: the current one and the one it replaced.
SELECT newest.gtfs_static_version_id
FROM (
    SELECT v.gtfs_static_version_id,
        row_number() OVER (PARTITION BY v.server_id, va.agency_id
            ORDER BY v.published_at DESC, v.gtfs_static_version_id DESC) AS position
    FROM gtfs_static_version v
    JOIN gtfs_static_version_agency va ON va.gtfs_static_version_id = v.gtfs_static_version_id
    JOIN onebusaway_server s ON s.server_id = v.server_id
    WHERE NOT v.server_scoped
      AND s.normalized_base_url = ANY(@configured_base_urls::text[])
) newest
WHERE newest.position <= 2;

-- name: ListGTFSStaticVersionsPublishedSince :many
SELECT gtfs_static_version_id
FROM gtfs_static_version
WHERE published_at >= @published_at;

-- name: DeleteUnreferencedBoundingBoxVersions :execrows
DELETE FROM bounding_box_version b
WHERE b.gtfs_static_version_id <> ALL(@retained_version_ids::bigint[])
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_position_evidence ev
      WHERE ev.bounding_box_version_id = b.bounding_box_version_id
  );

-- name: ListUnreferencedGTFSStaticVersions :many
SELECT v.gtfs_static_version_id
FROM gtfs_static_version v
WHERE v.gtfs_static_version_id <> ALL(@retained_version_ids::bigint[])
  AND NOT EXISTS (
      SELECT 1 FROM stop_metadata_version m WHERE m.gtfs_static_version_id = v.gtfs_static_version_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM trip_metadata_version m WHERE m.gtfs_static_version_id = v.gtfs_static_version_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM bounding_box_version b WHERE b.gtfs_static_version_id = v.gtfs_static_version_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_position_evidence ev WHERE ev.gtfs_static_version_id = v.gtfs_static_version_id
  )
ORDER BY v.gtfs_static_version_id;

-- name: DeleteGTFSStaticVersionSources :execrows
DELETE FROM gtfs_static_version_source
WHERE gtfs_static_version_id = ANY(@version_ids::bigint[]);

-- name: DeleteGTFSStaticVersionAgencies :execrows
DELETE FROM gtfs_static_version_agency
WHERE gtfs_static_version_id = ANY(@version_ids::bigint[]);

-- name: DeleteGTFSStaticVersions :execrows
DELETE FROM gtfs_static_version
WHERE gtfs_static_version_id = ANY(@version_ids::bigint[]);

-- name: DeleteUnreferencedReportedStops :execrows
DELETE FROM reported_stop rs
USING agency a, onebusaway_server s
WHERE a.agency_id = rs.agency_id
  AND s.server_id = a.server_id
  AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
  AND NOT EXISTS (
      SELECT 1 FROM stop_metadata_version m WHERE m.reported_stop_id = rs.reported_stop_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM unmatched_stop_episode e WHERE e.reported_stop_id = rs.reported_stop_id
  );

-- name: DeleteUnreferencedReportedTrips :execrows
DELETE FROM reported_trip rt
USING agency a, onebusaway_server s
WHERE a.agency_id = rt.agency_id
  AND s.server_id = a.server_id
  AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
  AND NOT EXISTS (
      SELECT 1 FROM trip_metadata_version m WHERE m.reported_trip_id = rt.reported_trip_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM unmatched_trip_episode e WHERE e.reported_trip_id = rt.reported_trip_id
  );

-- name: DeleteUnreferencedVehicleEntities :execrows
DELETE FROM vehicle_entity v
USING vehicle_position_endpoint ep, onebusaway_server s
WHERE ep.endpoint_id = v.endpoint_id
  AND s.server_id = ep.server_id
  AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_position_evidence ev WHERE ev.vehicle_entity_id = v.vehicle_entity_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_anomaly_episode e WHERE e.vehicle_entity_id = v.vehicle_entity_id
  );

-- name: DeleteUnreferencedVehiclePositionEndpoints :execrows
DELETE FROM vehicle_position_endpoint ep
USING onebusaway_server s
WHERE s.server_id = ep.server_id
  AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_entity v WHERE v.endpoint_id = ep.endpoint_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_position_response r WHERE r.endpoint_id = ep.endpoint_id
  );

-- name: DeleteUnreferencedStaticGTFSSources :execrows
DELETE FROM static_gtfs_source src
USING onebusaway_server s
WHERE s.server_id = src.server_id
  AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
  AND NOT EXISTS (
      SELECT 1 FROM gtfs_static_version_source vs WHERE vs.source_id = src.source_id
  );

-- name: DeleteUnreferencedAgencies :execrows
DELETE FROM agency a
USING onebusaway_server s
WHERE s.server_id = a.server_id
  AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
  AND NOT EXISTS (SELECT 1 FROM reported_stop rs WHERE rs.agency_id = a.agency_id)
  AND NOT EXISTS (SELECT 1 FROM reported_trip rt WHERE rt.agency_id = a.agency_id)
  AND NOT EXISTS (SELECT 1 FROM gtfs_static_version_agency va WHERE va.agency_id = a.agency_id)
  AND NOT EXISTS (SELECT 1 FROM bounding_box_version b WHERE b.agency_id = a.agency_id)
  AND NOT EXISTS (SELECT 1 FROM onebusaway_metrics_response_agency ra WHERE ra.agency_id = a.agency_id)
  AND NOT EXISTS (SELECT 1 FROM vehicle_position_evidence ev WHERE ev.agency_id = a.agency_id);

-- name: DeleteUnreferencedS2Cells :execrows
DELETE FROM s2_cell c
WHERE NOT EXISTS (
    SELECT 1 FROM stop_cluster_assignment a
    WHERE a.scheme_version = c.scheme_version AND a.cell_id = c.cell_id
);
