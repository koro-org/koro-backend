-- 000229_bind_sms_codes.down.sql (BE-310). Roll back only together with the
-- code that uses the column. Open SMS codes (10 minutes at most) stay valid
-- and are no longer bound to the request that asked for them.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE sms_codes DROP COLUMN bound_to;
COMMIT;
