-- 000203_ingest_event_records.up.sql (BE-250; R-006 §4.6). An imported event
-- follows its source: cancelled there, or moved to another day, time or
-- place, it changes in Koro too.
-- * imported_event_records: what each source last said of an event. A record
--   is found again by the source's own identity of it (record_key: the
--   SHA-256 of the source and the iCalendar UID with its occurrence, the
--   event's own page, the post; else the day and the title), never by a
--   similar title; group_key is the series it belongs to. A later statement
--   that differs is a change of the source, one that does not is not, so a
--   platform admin's decision on the event outlives the next run. withdrawn:
--   the source cancelled the event or no longer lists it as it was. kind
--   former: the fingerprint an event had before it moved, so that a source
--   that still names the old day does not bring it back. Public event facts
--   (as imported_events), gone with the event or the source.
-- * imported_events.hidden_reason admits source_withdrawn, review_reasons
--   source_changed (the source changed the event, or speaks of a change, in a
--   way that cannot be read for sure).
-- Existing rows have no record: their source's next statement starts one. The
-- two tables are small: the new CHECKs are validated at once.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_hidden_reason_chk,
  ADD CONSTRAINT imported_events_hidden_reason_chk CHECK (hidden_reason IN ('admin','removal_request','source_withdrawn')),
  DROP CONSTRAINT imported_events_review_reasons_chk,
  ADD CONSTRAINT imported_events_review_reasons_chk CHECK (
    review_reasons <@ ARRAY['low_confidence','evidence_incomplete','sensitive_club','club_unreviewed','unverified_club',
                            'site_suspect','person_in_title','possible_duplicate','source_changed']::text[]
    AND cardinality(review_reasons) <= 9);

CREATE TABLE imported_event_records (
  record_key        bytea NOT NULL CONSTRAINT imported_event_records_record_key_chk CHECK (octet_length(record_key) = 32),
  kind              text NOT NULL CONSTRAINT imported_event_records_kind_chk CHECK (kind IN ('record','former')),
  source_id         uuid NOT NULL CONSTRAINT imported_event_records_source_id_fkey
                      REFERENCES ingest_sources (id) ON DELETE CASCADE,
  imported_event_id uuid NOT NULL CONSTRAINT imported_event_records_imported_event_id_fkey
                      REFERENCES imported_events (id) ON DELETE CASCADE,
  group_key         bytea CONSTRAINT imported_event_records_group_key_chk CHECK (octet_length(group_key) = 32),
  title             text NOT NULL CONSTRAINT imported_event_records_title_chk CHECK (char_length(title) BETWEEN 3 AND 200),
  starts_at         timestamptz NOT NULL,
  ends_at           timestamptz,
  all_day           boolean NOT NULL DEFAULT false,
  location_text     text CONSTRAINT imported_event_records_location_text_chk CHECK (char_length(location_text) BETWEEN 1 AND 200),
  withdrawn         boolean NOT NULL DEFAULT false,
  seen_at           timestamptz NOT NULL,
  CONSTRAINT imported_event_records_pkey PRIMARY KEY (kind, record_key)
);
CREATE INDEX imported_event_records_source_idx ON imported_event_records (source_id);
CREATE INDEX imported_event_records_event_idx ON imported_event_records (imported_event_id);
GRANT SELECT, INSERT, UPDATE, DELETE ON imported_event_records TO app_rw;
COMMIT;
