-- 000198_sms_reset_grant.down.sql (BE-240).
-- DATA LOSS: every open password reset grant (10 minutes at most). Roll back
-- only together with the code that uses them.
BEGIN;
SET LOCAL lock_timeout = '5s';
DELETE FROM sms_codes WHERE purpose = 'password_reset_grant';
ALTER TABLE sms_codes
  DROP CONSTRAINT sms_codes_purpose_chk,
  ADD CONSTRAINT sms_codes_purpose_chk CHECK (purpose IN ('phone_verify','login','password_reset','phone_change'));
COMMIT;
