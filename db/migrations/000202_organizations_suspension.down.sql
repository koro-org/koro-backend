-- 000202_organizations_suspension.down.sql (BE-252).
-- DATA LOSS: the time and the reason written for the org of the suspensions in
-- force (the audit trail keeps the internal note and the time, not this text).
-- Roll back only together with the code that uses them.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE organizations
  DROP COLUMN suspension_reason,
  DROP COLUMN suspended_at;
COMMIT;
