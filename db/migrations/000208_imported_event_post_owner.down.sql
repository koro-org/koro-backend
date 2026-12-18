-- 000208_imported_event_post_owner.down.sql (BE-260). Forgets whose the shared
-- posts were; the events and the posters stay. Up again does not know it.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX imported_events_image_owner_key_idx;
DROP INDEX imported_events_owner_key_idx;
ALTER TABLE imported_events DROP COLUMN image_owner_key, DROP COLUMN owner_key;
COMMIT;
