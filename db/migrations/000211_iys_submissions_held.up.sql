-- 000211_iys_submissions_held.up.sql (BE-267, T-465; 02 §4.4 doc patch in
-- the ticket). A commercial consent ticked on the registration page is
-- given before anyone proves the address: a bot could register a
-- stranger's address with the box ticked and İYS would record an approval
-- (ONAY) for it. The İYS submission now waits until the account's owner
-- verifies the address.
--   * status gains 'held' (the recipient has not verified the address yet:
--     never delivered; released to 'pending' when the address is verified)
--     and 'cancelled' (terminal: the account was erased before it verified
--     the address, or a later act of the same consent chain superseded the
--     held one; nothing reached İYS, so no refusal is owed). The CHECK is
--     replaced NOT VALID and validated afterwards, as in 000197.
--   * Neither carries İYS's answer: one CHECK per status (06 H-37).
--   * iys_submissions_held_idx: consent.iys_reconcile pages the held rows
--     in ID order (identity's view of each recipient decides: verified →
--     released, erased → cancelled). Built in the transaction: before the
--     pilot the table is small, and the lock lasts as long as the build.
-- The previous release, still running during a rolling deploy, never
-- writes either status and leaves such rows alone (it delivers only
-- 'pending' and 'failed' rows).
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE iys_submissions DROP CONSTRAINT iys_submissions_status_chk;
ALTER TABLE iys_submissions ADD CONSTRAINT iys_submissions_status_chk CHECK (
  status IN ('pending','sent','failed','skipped','held','cancelled')) NOT VALID;
ALTER TABLE iys_submissions VALIDATE CONSTRAINT iys_submissions_status_chk;
ALTER TABLE iys_submissions ADD CONSTRAINT iys_submissions_held_chk CHECK (
  status <> 'held' OR (sent_at IS NULL AND iys_transaction_id IS NULL)) NOT VALID;
ALTER TABLE iys_submissions VALIDATE CONSTRAINT iys_submissions_held_chk;
ALTER TABLE iys_submissions ADD CONSTRAINT iys_submissions_cancelled_chk CHECK (
  status <> 'cancelled' OR (sent_at IS NULL AND iys_transaction_id IS NULL)) NOT VALID;
ALTER TABLE iys_submissions VALIDATE CONSTRAINT iys_submissions_cancelled_chk;
CREATE INDEX iys_submissions_held_idx ON iys_submissions (id) WHERE status = 'held';
COMMIT;
