-- 000195_imported_event_public_fields.down.sql (BE-230). Drops the source,
-- poster and sign-up facts of the imported events (the posters' files stay
-- with files: delete them first). Roll back only together with the code
-- that reads them.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX imported_events_title_trgm_idx;
DROP INDEX imported_events_image_file_idx;
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_instagram_handle_chk,
  DROP CONSTRAINT imported_events_web_no_handle_chk,
  DROP COLUMN image_file_id,
  DROP COLUMN registration_url,
  DROP COLUMN source_published_at,
  DROP COLUMN source_handle,
  DROP COLUMN source_kind;
COMMIT;
