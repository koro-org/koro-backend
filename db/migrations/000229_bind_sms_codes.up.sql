-- 000229_bind_sms_codes.up.sql (BE-310). An SMS code answers only where it was
-- asked for (identity smsRef): sms_codes.bound_to is a SHA-256 that names the
-- sign-in (purpose login) or the session (phone_verify, phone_change) of the
-- request. NULL: the row is not bound; password_reset and
-- password_reset_grant rows never are, and neither are the codes the release
-- before this one writes. They live 10 minutes at most and stay valid.
-- * ADR-0008: a new nullable column. The release before this one neither
--   writes nor reads it; the migration runs before the image that does. The
--   CHECK is added validated: the table is small (a code is deleted 7 days
--   after its expiry).
-- * KVKK and retention: those of every SMS code (deleted on erasure, never
--   exported; retention sms_code).
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE sms_codes
  ADD COLUMN bound_to bytea CONSTRAINT sms_codes_bound_to_chk CHECK (octet_length(bound_to) = 32);
COMMIT;
