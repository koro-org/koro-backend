-- 000196_imported_event_public_fields.up.sql (BE-230; 07 §6.2, §8.2; user
-- decisions Q-83, Q-84). The facts the public cards and the detail page of
-- an imported event show besides the event itself (no person, no contact):
-- * source_kind: where it was read: web (a university's or a club's own
--   page; every existing row) or instagram (a club's post, BE-221/222).
-- * source_handle: the Instagram account that posted it, without "@"
--   (lower case, Instagram's name rule); never set for web (the source
--   host is its name).
-- * source_published_at: when the source published it (the post's time);
--   unknown for most web pages.
-- * registration_url: the event's own sign-up form when the source names
--   one; http or https only, like source_url.
-- * image_file_id: the copied poster (Q-84: shrunk, in files' public
--   media; BE-221/222 copy it and delete it with the event, on a removal
--   request and on a club's request). A deleted file leaves no image.
-- * A trigram index on koro_norm(title) for the public title search (q).
-- Existing rows become web events without these facts.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events
  ADD COLUMN source_kind text NOT NULL DEFAULT 'web'
    CONSTRAINT imported_events_source_kind_chk CHECK (source_kind IN ('web','instagram')),
  ADD COLUMN source_handle text
    CONSTRAINT imported_events_source_handle_chk CHECK (source_handle ~ '^[a-z0-9._]{1,30}$'),
  ADD COLUMN source_published_at timestamptz,
  ADD COLUMN registration_url text
    CONSTRAINT imported_events_registration_url_chk CHECK (registration_url ~ '^https?://[^/?#@[:space:]]+' AND char_length(registration_url) <= 2048),
  ADD COLUMN image_file_id uuid
    CONSTRAINT imported_events_image_file_id_fkey REFERENCES files (id) ON DELETE SET NULL,
  ADD CONSTRAINT imported_events_web_no_handle_chk CHECK (source_kind <> 'web' OR source_handle IS NULL),
  ADD CONSTRAINT imported_events_instagram_handle_chk CHECK (source_kind <> 'instagram' OR source_handle IS NOT NULL);
CREATE INDEX imported_events_image_file_idx ON imported_events (image_file_id) WHERE image_file_id IS NOT NULL;
CREATE INDEX imported_events_title_trgm_idx ON imported_events USING gin (public.koro_norm(title) public.gin_trgm_ops);
COMMIT;
