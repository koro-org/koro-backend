-- 000217_account_owner_change.down.sql
-- DATA LOSS: when an owner took an account over and confirmed its details
-- (owner_since, owner_confirmed_at), and the registration's acceptance of a
-- terms version the owner accepted again (the owner's row stays; the
-- append-only guard is opened for this table and this transaction only, as
-- in terms_acceptances_purge). The 'system' withdrawals stay in the
-- append-only ledger, and so do student accounts whose birth date was not
-- given again: the old CHECKs come back NOT VALID and are validated only
-- when no row is left that breaks them.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE consents DROP CONSTRAINT consents_channel_chk;
ALTER TABLE consents ADD CONSTRAINT consents_channel_chk
  CHECK (channel IN ('web','mobile','email_link','admin','import','iys')) NOT VALID;
SELECT set_config('koro.retention_purge', 'public.terms_acceptances', true);
DELETE FROM terms_acceptances t WHERE NOT t.after_owner_change AND EXISTS (
  SELECT 1 FROM terms_acceptances o
   WHERE o.user_id = t.user_id AND o.notice_version_id = t.notice_version_id AND o.after_owner_change);
SELECT set_config('koro.retention_purge', '', true);
ALTER TABLE terms_acceptances DROP CONSTRAINT terms_acceptances_user_notice_uq;
ALTER TABLE terms_acceptances ADD CONSTRAINT terms_acceptances_user_notice_uq UNIQUE (user_id, notice_version_id);
ALTER TABLE terms_acceptances DROP COLUMN after_owner_change;
ALTER TABLE users DROP CONSTRAINT users_student_birth_date_chk;
ALTER TABLE users ADD CONSTRAINT users_student_birth_date_chk CHECK (
  signup_persona <> 'student' OR status = 'erased' OR birth_date IS NOT NULL) NOT VALID;
ALTER TABLE users DROP COLUMN owner_confirmed_at, DROP COLUMN owner_since;
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM consents WHERE channel = 'system') THEN
    ALTER TABLE consents VALIDATE CONSTRAINT consents_channel_chk;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM users WHERE signup_persona = 'student' AND status <> 'erased' AND birth_date IS NULL) THEN
    ALTER TABLE users VALIDATE CONSTRAINT users_student_birth_date_chk;
  END IF;
END $$;
COMMIT;
