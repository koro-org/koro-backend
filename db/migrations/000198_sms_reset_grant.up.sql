-- 000198_sms_reset_grant.up.sql (BE-240; koro-design#3 A11). The password
-- reset by SMS in two steps: the SMS code first, then the new password.
-- * sms_codes.purpose password_reset_grant: the proof that a password_reset
--   code was verified (identity verifyPasswordResetSmsCode). It is not a code
--   sent by SMS: the API returns its token once, the row keeps the token's
--   SHA-256 in code_hash (32 bytes, like email_tokens.token_hash) and the
--   number the code went to in phone_e164; single use (consumed_at), 10
--   minutes (expires_at). 000199 indexes the hash.
-- * KVKK and retention: those of every SMS code (identity's provider deletes
--   it on erasure and never exports it; retention sms_code).
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE sms_codes
  DROP CONSTRAINT sms_codes_purpose_chk,
  ADD CONSTRAINT sms_codes_purpose_chk
    CHECK (purpose IN ('phone_verify','login','password_reset','phone_change','password_reset_grant'));
COMMIT;
