-- name: ListExpiredVehicleAnomalyEpisodes :many
SELECT e.vehicle_anomaly_episode_id
FROM vehicle_anomaly_episode e
JOIN vehicle_entity v ON v.vehicle_entity_id = e.vehicle_entity_id
JOIN vehicle_position_endpoint ep ON ep.endpoint_id = v.endpoint_id
JOIN onebusaway_server s ON s.server_id = ep.server_id
JOIN vehicle_position_response opening ON opening.vehicle_position_response_id = e.opening_response_id
LEFT JOIN vehicle_position_response closing ON closing.vehicle_position_response_id = e.closing_response_id
WHERE closing.observed_at < @cutoff::timestamptz
   OR (e.closing_response_id IS NULL
       AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
       AND coalesce((
           SELECT max(r.observed_at)
           FROM vehicle_anomaly_episode_evidence l
           JOIN vehicle_position_evidence ev ON ev.vehicle_position_evidence_id = l.vehicle_position_evidence_id
           JOIN vehicle_position_response r ON r.vehicle_position_response_id = ev.vehicle_position_response_id
           WHERE l.vehicle_anomaly_episode_id = e.vehicle_anomaly_episode_id
       ), opening.observed_at) < @cutoff::timestamptz)
ORDER BY e.vehicle_anomaly_episode_id
LIMIT @batch_size::integer;

-- name: DeleteVehicleAnomalyEpisodeEvidenceLinks :many
DELETE FROM vehicle_anomaly_episode_evidence
WHERE vehicle_anomaly_episode_id = ANY(@episode_ids::bigint[])
RETURNING vehicle_position_evidence_id;

-- name: DeleteUnlinkedVehiclePositionEvidence :execrows
DELETE FROM vehicle_position_evidence ev
WHERE ev.vehicle_position_evidence_id = ANY(@evidence_ids::bigint[])
  AND NOT EXISTS (
      SELECT 1 FROM vehicle_anomaly_episode_evidence l
      WHERE l.vehicle_position_evidence_id = ev.vehicle_position_evidence_id
  );

-- name: DeleteVehicleAnomalyEpisodes :execrows
DELETE FROM vehicle_anomaly_episode
WHERE vehicle_anomaly_episode_id = ANY(@episode_ids::bigint[]);

-- name: ListExpiredUnmatchedStopEpisodes :many
SELECT e.unmatched_stop_episode_id
FROM unmatched_stop_episode e
JOIN agency a ON a.agency_id = e.agency_id
JOIN onebusaway_server s ON s.server_id = a.server_id
LEFT JOIN onebusaway_metrics_response_agency closing_agency ON closing_agency.response_agency_id = e.closing_response_agency_id
LEFT JOIN onebusaway_metrics_response closing ON closing.response_id = closing_agency.response_id
WHERE closing.observed_at < @cutoff::timestamptz
   OR (e.closing_response_agency_id IS NULL
       AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
       AND e.last_reported_at < @cutoff::timestamptz)
ORDER BY e.unmatched_stop_episode_id
LIMIT @batch_size::integer;

-- name: DeleteUnmatchedStopEpisodeMetadataLinks :execrows
DELETE FROM unmatched_stop_episode_metadata
WHERE unmatched_stop_episode_id = ANY(@episode_ids::bigint[]);

-- name: DeleteUnmatchedStopEpisodes :execrows
DELETE FROM unmatched_stop_episode
WHERE unmatched_stop_episode_id = ANY(@episode_ids::bigint[]);

-- name: ListExpiredUnmatchedTripEpisodes :many
SELECT e.unmatched_trip_episode_id
FROM unmatched_trip_episode e
JOIN agency a ON a.agency_id = e.agency_id
JOIN onebusaway_server s ON s.server_id = a.server_id
LEFT JOIN onebusaway_metrics_response_agency closing_agency ON closing_agency.response_agency_id = e.closing_response_agency_id
LEFT JOIN onebusaway_metrics_response closing ON closing.response_id = closing_agency.response_id
WHERE closing.observed_at < @cutoff::timestamptz
   OR (e.closing_response_agency_id IS NULL
       AND s.normalized_base_url <> ALL(@configured_base_urls::text[])
       AND e.last_reported_at < @cutoff::timestamptz)
ORDER BY e.unmatched_trip_episode_id
LIMIT @batch_size::integer;

-- name: DeleteUnmatchedTripEpisodeMetadataLinks :execrows
DELETE FROM unmatched_trip_episode_metadata
WHERE unmatched_trip_episode_id = ANY(@episode_ids::bigint[]);

-- name: DeleteUnmatchedTripEpisodes :execrows
DELETE FROM unmatched_trip_episode
WHERE unmatched_trip_episode_id = ANY(@episode_ids::bigint[]);