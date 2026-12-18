-- 000207_imported_event_image_source.up.sql (BE-257). An imported event may
-- show the poster of another source than the one it was read from: the club's
-- site lists the event, its Instagram account posted the image.
-- * image_source_id: the source the poster (image_file_id, 000195) was copied
--   from, so that an account that asks not to be read takes its copies with it
--   while the event stays. A source, never the account's name.
-- NULL with a poster: the origin is not known, because the row is older than
-- this migration or the source is gone (SET NULL). Nobody could then take the
-- copy back, so it is not kept: ingest.purge_expired deletes it the next
-- night, any opt-out at once. Existing rows are not guessed at: the event's
-- own source need not be the poster's.
-- No CHECK ties the two columns: deleting a files row clears image_file_id
-- alone (ON DELETE SET NULL), and the next poster writes both.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events
  ADD COLUMN image_source_id uuid
    CONSTRAINT imported_events_image_source_id_fkey REFERENCES ingest_sources (id) ON DELETE SET NULL;
CREATE INDEX imported_events_image_source_idx ON imported_events (image_source_id) WHERE image_source_id IS NOT NULL;
COMMIT;
