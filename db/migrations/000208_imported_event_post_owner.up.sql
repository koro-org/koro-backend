-- 000208_imported_event_post_owner.up.sql (BE-260). Instagram shows a post two
-- accounts share on both accounts' pages, so a post of one account is read
-- from the other's too. Its owner may ask later that it not be read, and what
-- the post left under the other account's source must then be found.
-- * owner_key: the account the post behind the event belongs to, when it is
--   not the source's own; image_owner_key: the same of the post the poster was
--   copied from (image_source_id, 000207), which may be another one.
-- A key, not the name: the SHA-256 of 'platform:name'. It answers one
-- question, whether the post is this account's, and gives nobody a list of
-- accounts that were never a source. Whoever knows a name can compute its key,
-- so it is still data about that account: gone with the event or the poster.
-- NULL: the source's own post, a page, or an owner the provider did not name.
-- Existing rows say nothing of an owner and cannot be completed.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events
  ADD COLUMN owner_key bytea
    CONSTRAINT imported_events_owner_key_chk CHECK (octet_length(owner_key) = 32),
  ADD COLUMN image_owner_key bytea
    CONSTRAINT imported_events_image_owner_key_chk CHECK (octet_length(image_owner_key) = 32);
CREATE INDEX imported_events_owner_key_idx ON imported_events (owner_key) WHERE owner_key IS NOT NULL;
CREATE INDEX imported_events_image_owner_key_idx ON imported_events (image_owner_key) WHERE image_owner_key IS NOT NULL;
COMMIT;
