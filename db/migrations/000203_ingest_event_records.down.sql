-- 000203_ingest_event_records.down.sql (BE-250): the sources' records go. An
-- event its source withdrew stays hidden (as an admin's hide), one that
-- waits because its source changed it keeps waiting: neither becomes public
-- by a down migration. One statement: a waiting row is never without a reason
-- (imported_events_review_has_reason_chk).
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE imported_event_records;
UPDATE imported_events SET hidden_reason = 'admin' WHERE hidden_reason = 'source_withdrawn';
UPDATE imported_events SET review_reasons = CASE
    WHEN status = 'pending_review' AND cardinality(array_remove(review_reasons, 'source_changed')) = 0
      THEN ARRAY['low_confidence']
    ELSE array_remove(review_reasons, 'source_changed') END
  WHERE 'source_changed' = ANY (review_reasons);
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_review_reasons_chk,
  ADD CONSTRAINT imported_events_review_reasons_chk CHECK (
    review_reasons <@ ARRAY['low_confidence','evidence_incomplete','sensitive_club','club_unreviewed','unverified_club',
                            'site_suspect','person_in_title','possible_duplicate']::text[] AND cardinality(review_reasons) <= 8),
  DROP CONSTRAINT imported_events_hidden_reason_chk,
  ADD CONSTRAINT imported_events_hidden_reason_chk CHECK (hidden_reason IN ('admin','removal_request'));
COMMIT;
