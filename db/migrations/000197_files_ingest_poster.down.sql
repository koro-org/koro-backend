-- 000197_files_ingest_poster.down.sql
-- DATA LOSS: every ingest_poster files row (imported_events.image_file_id
-- becomes NULL through its ON DELETE SET NULL; the objects and their public
-- copies stay in the buckets until the buckets are cleaned).
BEGIN;
SET LOCAL lock_timeout = '5s';
DELETE FROM files WHERE purpose = 'ingest_poster';
DROP INDEX files_unpublished_idx;
CREATE INDEX files_unpublished_idx ON files (id)
  WHERE public_key IS NULL AND purpose IN ('org_logo','event_cover') AND status = 'active';
ALTER TABLE files DROP CONSTRAINT files_public_key_format_chk;
ALTER TABLE files ADD CONSTRAINT files_public_key_format_chk CHECK (
  public_key IS NULL OR public_key ~ '^(org_logo|event_cover)/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-[0-9a-f]{32}\.(jpg|png|webp)$');
ALTER TABLE files DROP CONSTRAINT files_public_key_chk;
ALTER TABLE files ADD CONSTRAINT files_public_key_chk CHECK (
  public_key IS NULL OR (purpose IN ('org_logo','event_cover') AND status = 'active' AND scan_status IN ('clean','skipped')));
ALTER TABLE files DROP CONSTRAINT files_purpose_chk;
ALTER TABLE files ADD CONSTRAINT files_purpose_chk CHECK (purpose IN (
  'avatar','cv','edu_document','org_logo','event_cover','post_media',
  'club_claim_evidence','party_document','bank_account_evidence',
  'transfer_receipt','payout_receipt','refund_receipt',
  'invoice_pdf','event_export','dsr_export','delivery_evidence',
  'refund_request_evidence'));
COMMIT;
