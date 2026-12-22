-- 000227_session_revoke_reasons.up.sql (BE-302). Two more reasons a session
-- ends for (sessions.revoke_reason):
--   * mfa_change: the account's second step changed (TOTP on or off, new
--     recovery codes, the SMS step on or off, another number under it); every
--     session but the one that made the change closes;
--   * replaced: a sign-in on the same client took the session's place.
-- ADR-0008: the wider CHECK admits every row and every value the release
-- before this one writes; the migration runs before the image that writes the
-- new ones. Added validated, in one statement: the table is small (sessions
-- are deleted 30 days after their end), and NOT VALID followed by VALIDATE in
-- the same transaction would hold the same lock just as long.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE sessions
  DROP CONSTRAINT sessions_revoke_reason_chk,
  ADD CONSTRAINT sessions_revoke_reason_chk CHECK (revoke_reason IN
    ('logout','password_change','admin','erasure','mfa_reset','suspended','role_change','mfa_change','replaced'));
COMMIT;
