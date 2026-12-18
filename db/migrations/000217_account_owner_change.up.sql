-- 000217_account_owner_change.up.sql (BE-269, T-469; 02 §4.3, §4.8, §5.1 doc
-- patch in the ticket). A registration is written before anyone proves the
-- address. When a mailed link alone opens the account (a password reset of
-- an unverified account, a verification link after the password of the form
-- was voided), the address's owner takes the account over and nothing shows
-- that the registration was theirs. What it said is then asked again:
--   * users.owner_since: when the owner took the account over (NULL: the
--     registration is the owner's). The birth date is cleared with it, so
--     users_student_birth_date_chk lets a student account without one live
--     from then on: the account is protected as a minor's and getMe asks for
--     the date (birth_date_required, BE-202).
--   * users.owner_confirmed_at: when that owner confirmed the names and
--     signup_persona; until then they may be somebody else's and the persona
--     may be corrected (the application's rule).
--   * terms_acceptances.after_owner_change: an acceptance of the owner after
--     the change is a row of its own, even of a version the registration
--     accepted (the ledger is append-only and the earlier row stays), so
--     the unique key gains the column.
--   * consents.channel gains 'system': the withdrawal Koro appends for every
--     consent of the registration still granted (withdrawal only, like
--     'iys'; the application refuses a grant through it).
-- The release before this one works with this schema (ADR-0008) from BE-274
-- on: its acceptances name no conflict target, so the wider key serves
-- them; an older one fails to record an acceptance (42P10). Apply only
-- while the image in service, and the one a rollback would return to,
-- contain BE-274.
-- Every row fits the new CHECKs (each only widens the old one), but
-- PostgreSQL scans the table to prove it. They are added validated, in one
-- statement each: NOT VALID followed by VALIDATE in the same transaction
-- would hold the same lock just as long. Before the pilot the three tables
-- are small; the key's index is built under the same lock.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE users
  ADD COLUMN owner_since timestamptz,
  ADD COLUMN owner_confirmed_at timestamptz,
  ADD CONSTRAINT users_owner_confirmed_chk CHECK (owner_confirmed_at IS NULL OR owner_since IS NOT NULL),
  DROP CONSTRAINT users_student_birth_date_chk,
  ADD CONSTRAINT users_student_birth_date_chk CHECK (
    signup_persona <> 'student' OR status = 'erased' OR birth_date IS NOT NULL OR owner_since IS NOT NULL);
ALTER TABLE terms_acceptances
  ADD COLUMN after_owner_change boolean NOT NULL DEFAULT false,
  DROP CONSTRAINT terms_acceptances_user_notice_uq,
  ADD CONSTRAINT terms_acceptances_user_notice_uq UNIQUE (user_id, notice_version_id, after_owner_change);
ALTER TABLE consents
  DROP CONSTRAINT consents_channel_chk,
  ADD CONSTRAINT consents_channel_chk CHECK (channel IN ('web','mobile','email_link','admin','import','iys','system'));
COMMIT;
