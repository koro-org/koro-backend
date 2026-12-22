-- 000227_session_revoke_reasons.down.sql (BE-302). Roll back only together
-- with the code that writes the new reasons. No session opens again: a closed
-- session keeps revoked_at and gets the closest earlier reason.
BEGIN;
SET LOCAL lock_timeout = '5s';
UPDATE sessions SET revoke_reason = 'mfa_reset' WHERE revoke_reason = 'mfa_change';
UPDATE sessions SET revoke_reason = 'logout' WHERE revoke_reason = 'replaced';
ALTER TABLE sessions
  DROP CONSTRAINT sessions_revoke_reason_chk,
  ADD CONSTRAINT sessions_revoke_reason_chk CHECK (revoke_reason IN
    ('logout','password_change','admin','erasure','mfa_reset','suspended','role_change'));
COMMIT;
