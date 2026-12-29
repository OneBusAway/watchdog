-- When each vehicle anomaly episode was last reported, as unmatched-stop and
-- unmatched-trip episodes already record. Retention judged an open episode by
-- its newest evidence, which is saved only when the trip changes, so it
-- deleted episodes that were still being reported (#714).

-- +goose Up
ALTER TABLE vehicle_anomaly_episode ADD COLUMN last_reported_at TIMESTAMPTZ;

-- Existing episodes start with the time of their newest evidence, or of their
-- opening response when they have none.
UPDATE vehicle_anomaly_episode e
SET last_reported_at = coalesce((
        SELECT max(r.observed_at)
        FROM vehicle_anomaly_episode_evidence l
        JOIN vehicle_position_evidence ev ON ev.vehicle_position_evidence_id = l.vehicle_position_evidence_id
        JOIN vehicle_position_response r ON r.vehicle_position_response_id = ev.vehicle_position_response_id
        WHERE l.vehicle_anomaly_episode_id = e.vehicle_anomaly_episode_id
    ), opening.observed_at)
FROM vehicle_position_response opening
WHERE opening.vehicle_position_response_id = e.opening_response_id;

ALTER TABLE vehicle_anomaly_episode ALTER COLUMN last_reported_at SET NOT NULL;

-- +goose Down
ALTER TABLE vehicle_anomaly_episode DROP COLUMN last_reported_at;
