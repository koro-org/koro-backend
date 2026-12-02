-- 000196_ingest_social.up.sql (BE-221; R-006 docs/research/sosyal-medya-toplama-2026-11-20.md
-- §4, user decisions Q-72, Q-76, Q-82). The social collection's core: a
-- club's public social account is a source read through a provider
-- (Business Discovery, Apify; BE-222), never fetched.
-- * ingest_sources: kind admits social (adapter instagram_public, x_public,
--   facebook_public, tiktok_public, linkedin_public). A social source names
--   its account (handle, lower case; one source per adapter and handle),
--   the provider that read it last (provider_hint: a provider chain starts
--   there) and the time of the newest post processed (cursor_at: the next
--   poll asks only for later posts). Other kinds carry none of the three.
--   paused_reason admits optout (the account's owner asked; permanent).
-- * ingest_social_posts: the posts processed, by platform and post key (an
--   Instagram shortcode is the same whichever provider read it): its time,
--   the SHA-256 of its caption (an edited caption is read again) and the
--   outcome. No caption, no image, no person: the text and the images go,
--   masked, to the extractor and are forgotten. Deleted 30 days after
--   processing by ingest.purge_expired.
-- * imported_event_sources: the other sources that saw an imported event
--   (tekilleştirme v2: one event seen on a club's site and its Instagram is
--   one row; the first source stays imported_events.source_id). Public
--   event facts: a source and a link.
-- * ingest_social_optouts: the accounts whose owner asked that they not be
--   read (R-006 §4.8): their sources pause (optout), their events are
--   hidden, discovery never adds them back. Kept while the objection holds.
-- * imported_events.review_reasons (000194) admits possible_duplicate: a
--   post's event near a known event of its club (same day, a start within
--   90 minutes, a title trigram similarity of 0.25–0.4) waits for review.
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_kind_chk,
  ADD CONSTRAINT ingest_sources_kind_chk CHECK (kind IN ('club_list','events','social')),
  DROP CONSTRAINT ingest_sources_adapter_chk,
  ADD CONSTRAINT ingest_sources_adapter_chk CHECK (adapter IN (
    'htmlpage','jsonapi','rss','sitemap','instagram_graph','manual_paste',
    'clublist_ytu','clublist_boun','clublist_sabanci','clublist_metu','clublist_itu',
    'instagram_public','x_public','facebook_public','tiktok_public','linkedin_public')),
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN (
    'admin','failures','claimed','robots','content_mismatch','optout')),
  ADD COLUMN handle text CONSTRAINT ingest_sources_handle_chk CHECK (handle ~ '^[a-z0-9._-]{1,64}$'),
  ADD COLUMN provider_hint text CONSTRAINT ingest_sources_provider_hint_chk CHECK (provider_hint ~ '^[a-z0-9_]{1,32}$'),
  ADD COLUMN cursor_at timestamptz,
  ADD CONSTRAINT ingest_sources_social_handle_chk CHECK (kind <> 'social' OR handle IS NOT NULL),
  ADD CONSTRAINT ingest_sources_social_only_chk CHECK (
    kind = 'social' OR (handle IS NULL AND provider_hint IS NULL AND cursor_at IS NULL)),
  ADD CONSTRAINT ingest_sources_social_adapter_chk CHECK (
    kind <> 'social' OR adapter IN ('instagram_public','x_public','facebook_public','tiktok_public','linkedin_public')),
  ADD CONSTRAINT ingest_sources_social_club_chk CHECK (kind <> 'social' OR club_org_id IS NOT NULL);
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_review_reasons_chk,
  ADD CONSTRAINT imported_events_review_reasons_chk CHECK (
    review_reasons <@ ARRAY['low_confidence','evidence_incomplete','sensitive_club','club_unreviewed','unverified_club',
                            'site_suspect','person_in_title','possible_duplicate']::text[] AND cardinality(review_reasons) <= 8);

CREATE UNIQUE INDEX ingest_sources_handle_uq ON ingest_sources (adapter, handle) WHERE handle IS NOT NULL;
CREATE INDEX ingest_sources_social_due_idx ON ingest_sources (next_run_at) WHERE enabled AND kind = 'social';

CREATE TABLE ingest_social_posts (
  platform       text NOT NULL CONSTRAINT ingest_social_posts_platform_chk CHECK (platform IN (
                   'instagram','x','facebook','tiktok','linkedin')),
  external_id    text NOT NULL CONSTRAINT ingest_social_posts_external_id_chk CHECK (external_id ~ '^[A-Za-z0-9_-]{1,64}$'),
  source_id      uuid NOT NULL CONSTRAINT ingest_social_posts_source_id_fkey REFERENCES ingest_sources (id) ON DELETE CASCADE,
  posted_at      timestamptz NOT NULL,
  caption_sha256 bytea NOT NULL CONSTRAINT ingest_social_posts_caption_sha256_chk CHECK (octet_length(caption_sha256) = 32),
  processed_at   timestamptz NOT NULL,
  outcome        text NOT NULL CONSTRAINT ingest_social_posts_outcome_chk CHECK (outcome IN (
                   'filtered','no_event','imported','queued','merged','rejected')),
  CONSTRAINT ingest_social_posts_pkey PRIMARY KEY (platform, external_id)
);
CREATE INDEX ingest_social_posts_processed_idx ON ingest_social_posts (processed_at);
CREATE INDEX ingest_social_posts_source_idx ON ingest_social_posts (source_id);
GRANT SELECT, INSERT, UPDATE, DELETE ON ingest_social_posts TO app_rw;

CREATE TABLE imported_event_sources (
  imported_event_id uuid NOT NULL CONSTRAINT imported_event_sources_imported_event_id_fkey
                      REFERENCES imported_events (id) ON DELETE CASCADE,
  source_id         uuid NOT NULL CONSTRAINT imported_event_sources_source_id_fkey
                      REFERENCES ingest_sources (id) ON DELETE CASCADE,
  url               text NOT NULL CONSTRAINT imported_event_sources_url_chk CHECK (url ~ '^https?://' AND char_length(url) <= 2048),
  seen_at           timestamptz NOT NULL,
  CONSTRAINT imported_event_sources_pkey PRIMARY KEY (imported_event_id, source_id)
);
CREATE INDEX imported_event_sources_source_idx ON imported_event_sources (source_id);
GRANT SELECT, INSERT, UPDATE, DELETE ON imported_event_sources TO app_rw;

CREATE TABLE ingest_social_optouts (
  platform   text NOT NULL CONSTRAINT ingest_social_optouts_platform_chk CHECK (platform IN (
               'instagram','x','facebook','tiktok','linkedin')),
  handle     text NOT NULL CONSTRAINT ingest_social_optouts_handle_chk CHECK (handle ~ '^[a-z0-9._-]{1,64}$'),
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT ingest_social_optouts_pkey PRIMARY KEY (platform, handle)
);
GRANT SELECT, INSERT, DELETE ON ingest_social_optouts TO app_rw;

COMMIT;
