-- 000197_files_ingest_poster.up.sql (BE-238; user decision Q-84; 02 §3.1
-- doc patch in the ticket). An imported event shows a copy of its club's
-- poster: ingest fetches the post's image from the platform's CDN and
-- stores it through files.PutFetched. The content is untrusted: it goes
-- through the quarantine, the scan and the metadata removal like an upload
-- (rewritten as a JPEG of at most 1080 pixels, no EXIF/GPS), then gets a
-- public media copy like an event cover.
--   * files.purpose gains 'ingest_poster' (images, 10 MB, no org, no
--     person; never uploaded by a browser). The CHECK is replaced NOT
--     VALID and validated afterwards, as in 000137 and 000156.
--   * files_public_key_chk / files_public_key_format_chk accept the
--     poster's public copy (key "ingest_poster/<id>-<hash>.jpg"); one CHECK
--     per rule as in 000149 (06 H-37).
--   * files_unpublished_idx covers it (files.publish_public backfill).
-- imported_events.image_file_id (000196, ON DELETE SET NULL) refers to it;
-- ingest deletes the file with the event, on a removal request and on an
-- account's opt-out.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE files DROP CONSTRAINT files_purpose_chk;
ALTER TABLE files ADD CONSTRAINT files_purpose_chk CHECK (purpose IN (
  'avatar','cv','edu_document','org_logo','event_cover','post_media',
  'club_claim_evidence','party_document','bank_account_evidence',
  'transfer_receipt','payout_receipt','refund_receipt',
  'invoice_pdf','event_export','dsr_export','delivery_evidence',
  'refund_request_evidence','ingest_poster')) NOT VALID;
ALTER TABLE files VALIDATE CONSTRAINT files_purpose_chk;
ALTER TABLE files DROP CONSTRAINT files_public_key_chk;
ALTER TABLE files ADD CONSTRAINT files_public_key_chk CHECK (
  public_key IS NULL OR (purpose IN ('org_logo','event_cover','ingest_poster') AND status = 'active' AND scan_status IN ('clean','skipped'))) NOT VALID;
ALTER TABLE files VALIDATE CONSTRAINT files_public_key_chk;
ALTER TABLE files DROP CONSTRAINT files_public_key_format_chk;
ALTER TABLE files ADD CONSTRAINT files_public_key_format_chk CHECK (
  public_key IS NULL OR public_key ~ '^(org_logo|event_cover|ingest_poster)/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-[0-9a-f]{32}\.(jpg|png|webp)$') NOT VALID;
ALTER TABLE files VALIDATE CONSTRAINT files_public_key_format_chk;
DROP INDEX files_unpublished_idx;
CREATE INDEX files_unpublished_idx ON files (id)
  WHERE public_key IS NULL AND purpose IN ('org_logo','event_cover','ingest_poster') AND status = 'active';
COMMIT;
