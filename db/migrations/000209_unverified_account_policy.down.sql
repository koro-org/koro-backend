-- 000209_unverified_account_policy.down.sql
-- The policy goes unless a destruction record refers to it (destruction_logs
-- is append-only and keeps its policy: the row stays then). Roll back only
-- together with the code of identity.unverified_accounts_cleanup.
BEGIN;
SET LOCAL lock_timeout = '5s';
DELETE FROM public.retention_policies WHERE code = 'unverified_account'
  AND NOT EXISTS (SELECT 1 FROM public.destruction_logs WHERE policy_code = 'unverified_account');
ALTER TABLE users DROP COLUMN unsuspended_at;
COMMIT;
