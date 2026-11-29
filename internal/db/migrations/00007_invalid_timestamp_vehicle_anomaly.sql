-- Add invalid_timestamp vehicle anomaly type and timestamp_valid_again close reason.

-- +goose Up
ALTER TABLE vehicle_anomaly_episode
    DROP CONSTRAINT vehicle_anomaly_episode_close_reason_check,
    ADD CONSTRAINT vehicle_anomaly_episode_close_reason_check
        CHECK (close_reason IN (
            'fresh_source_timestamp',
            'not_present_in_full_dataset',
            'coordinates_valid_again',
            'inside_bounding_box',
            'no_longer_stopped_at_stop',
            'feed_removed',
            'timestamp_valid_again'
        ));

INSERT INTO vehicle_anomaly_type (anomaly_code, description)
VALUES ('invalid_timestamp', 'The vehicle''s GTFS-Realtime source timestamp fails validation (future clock skew, millisecond encoding, or non-positive).')
ON CONFLICT (anomaly_code) DO NOTHING;

-- +goose Down
UPDATE vehicle_anomaly_episode
SET close_reason = 'not_present_in_full_dataset'
WHERE close_reason = 'timestamp_valid_again';

DELETE FROM vehicle_anomaly_episode_evidence
WHERE vehicle_anomaly_episode_id IN (
    SELECT vehicle_anomaly_episode_id FROM vehicle_anomaly_episode
    WHERE anomaly_type_id IN (
        SELECT anomaly_type_id FROM vehicle_anomaly_type WHERE anomaly_code = 'invalid_timestamp'
    )
);

DELETE FROM vehicle_anomaly_episode
WHERE anomaly_type_id IN (
    SELECT anomaly_type_id FROM vehicle_anomaly_type WHERE anomaly_code = 'invalid_timestamp'
);

DELETE FROM vehicle_anomaly_rule_version
WHERE anomaly_type_id IN (
    SELECT anomaly_type_id FROM vehicle_anomaly_type WHERE anomaly_code = 'invalid_timestamp'
);

DELETE FROM vehicle_anomaly_type WHERE anomaly_code = 'invalid_timestamp';

ALTER TABLE vehicle_anomaly_episode
    DROP CONSTRAINT vehicle_anomaly_episode_close_reason_check,
    ADD CONSTRAINT vehicle_anomaly_episode_close_reason_check
        CHECK (close_reason IN (
            'fresh_source_timestamp',
            'not_present_in_full_dataset',
            'coordinates_valid_again',
            'inside_bounding_box',
            'no_longer_stopped_at_stop',
            'feed_removed'
        ));
        