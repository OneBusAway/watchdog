-- The agency-disappearance close reasons of migration 00004, for
-- unmatched-trip episodes.
--
-- Unmatched-trip episodes follow the same rules as unmatched-stop episodes:
-- one closes against a complete response when its trip stops being reported
-- ('not_reported'), and against the agency's last complete response when OBA
-- stops listing the agency in agencyIDs ('agency_unlisted') or the agency
-- leaves Watchdog's configuration ('agency_removed').

-- +goose Up
ALTER TABLE unmatched_trip_episode
    DROP CONSTRAINT unmatched_trip_episode_close_reason_check,
    ADD CONSTRAINT unmatched_trip_episode_close_reason_check
        CHECK (close_reason IN ('not_reported', 'agency_unlisted', 'agency_removed'));

-- +goose Down
-- Rows closed with a disappearance reason violate the restored constraint,
-- so map them back to 'not_reported' first. The closing response stays; only
-- the reason label has no old equivalent.
UPDATE unmatched_trip_episode
SET close_reason = 'not_reported'
WHERE close_reason IN ('agency_unlisted', 'agency_removed');

ALTER TABLE unmatched_trip_episode
    DROP CONSTRAINT unmatched_trip_episode_close_reason_check,
    ADD CONSTRAINT unmatched_trip_episode_close_reason_check
        CHECK (close_reason IN ('not_reported'));
