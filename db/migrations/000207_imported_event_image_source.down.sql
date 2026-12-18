-- 000207_imported_event_image_source.down.sql (BE-257). Forgets where the
-- posters came from; the posters stay. Up again finds them of unknown origin:
-- the next ingest.purge_expired deletes them.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX imported_events_image_source_idx;
ALTER TABLE imported_events DROP COLUMN image_source_id;
COMMIT;
