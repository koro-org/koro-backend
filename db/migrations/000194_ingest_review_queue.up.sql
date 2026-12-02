-- 000194_ingest_review_queue.up.sql (BE-233; user decision Q-82, DOC-004 Ç-2).
-- The review queue of the collected events: an event waits pending_review
-- (not public) unless every rule lets it out at once, and says why.
-- * imported_events.review_reasons: why the event went to the queue, set
--   when it was first stored and kept after the decision (the admin list
--   shows it): low_confidence (under INGEST_PUBLISH_CONFIDENCE),
--   evidence_incomplete (the quote does not show the title or the date, or
--   a field is nowhere on the page), sensitive_club, club_unreviewed (the
--   club's category, maybe a special one, waits for an admin),
--   unverified_club (the source's or the organizer's match to the club is
--   not verified, R-006 §4.7), site_suspect (the page reads like spam or a
--   site that changed hands), person_in_title (the title may name a person;
--   BE-219 sets it). An event waiting for review has at least one.
-- * imported_events.reject_reason: the platform admin's ready-made reason
--   when it rejected an event of the queue; only on a rejected event (a
--   club's own rejection has none).
-- * ingest_sources.club_verified: the source's match to its club is
--   verified (a platform admin added the source for the club, or the
--   university's official list named the site). Every club source of today
--   came that way; a source found otherwise (BE-223) starts unverified and
--   its events wait for review.
-- Existing pending_review rows (000192) waited for their confidence.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events
  ADD COLUMN review_reasons text[] NOT NULL DEFAULT '{}' CONSTRAINT imported_events_review_reasons_chk CHECK (
    review_reasons <@ ARRAY['low_confidence','evidence_incomplete','sensitive_club','club_unreviewed','unverified_club',
                            'site_suspect','person_in_title']::text[] AND cardinality(review_reasons) <= 7),
  ADD COLUMN reject_reason text CONSTRAINT imported_events_reject_reason_chk CHECK (reject_reason IN (
    'not_an_event','incorrect','duplicate','wrong_club','spam','personal_data','other'));
UPDATE imported_events SET review_reasons = ARRAY['low_confidence'] WHERE status = 'pending_review';
ALTER TABLE imported_events
  ADD CONSTRAINT imported_events_review_has_reason_chk CHECK (status <> 'pending_review' OR cardinality(review_reasons) > 0),
  ADD CONSTRAINT imported_events_reject_reason_only_rejected_chk CHECK (status = 'rejected' OR reject_reason IS NULL);
-- The queue, oldest first (id: UUIDv7, the order of arrival).
CREATE INDEX imported_events_review_idx ON imported_events (id) WHERE status = 'pending_review';
ALTER TABLE ingest_sources ADD COLUMN club_verified boolean NOT NULL DEFAULT false;
UPDATE ingest_sources SET club_verified = true WHERE club_org_id IS NOT NULL;
COMMIT;
