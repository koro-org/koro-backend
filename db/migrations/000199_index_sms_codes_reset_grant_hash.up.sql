-- 000199_index_sms_codes_reset_grant_hash.up.sql (BE-240). The second step of
-- the password reset by SMS finds its grant by the SHA-256 of the token
-- (identity ResetGrantByHash, 05 §14.2); a hash names one grant.
-- Live table: one statement, CONCURRENTLY, no BEGIN (05 §7.2).
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS sms_codes_reset_grant_hash_uq
  ON sms_codes (code_hash) WHERE purpose = 'password_reset_grant';
