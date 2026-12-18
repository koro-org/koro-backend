-- 000211_iys_submissions_held.down.sql
-- DATA LOSS: a held submission (its recipient never verified the address)
-- becomes 'skipped' so that the earlier release never delivers it, and a
-- cancelled one 'skipped' too; last_error keeps why.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX iys_submissions_held_idx;
UPDATE iys_submissions SET status = 'skipped', last_error = 'held: the recipient never verified the address (000211 down)'
  WHERE status = 'held';
UPDATE iys_submissions SET status = 'skipped' WHERE status = 'cancelled';
ALTER TABLE iys_submissions DROP CONSTRAINT iys_submissions_cancelled_chk;
ALTER TABLE iys_submissions DROP CONSTRAINT iys_submissions_held_chk;
ALTER TABLE iys_submissions DROP CONSTRAINT iys_submissions_status_chk;
ALTER TABLE iys_submissions ADD CONSTRAINT iys_submissions_status_chk CHECK (
  status IN ('pending','sent','failed','skipped'));
COMMIT;
