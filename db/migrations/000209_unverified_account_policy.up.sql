-- 000209_unverified_account_policy.up.sql (BE-265, T-462; 02 §5.1, §24.2 doc
-- patch). The retention of the accounts whose address was never verified
-- (pending_email): identity.unverified_accounts_cleanup turns them into the
-- tombstone of an erasure (users are never deleted, 000016) and deletes
-- their e-mail tokens. A job policy like sms_code (data minimisation, never
-- deferred to the legal approval). The anchor (last_seen_at) is the latest
-- of the registration (created_at), the account's last unsuspension
-- (unsuspended_at, below) and its last verification link: an anonymous
-- party (a failed sign-in, a password reset request) cannot move it. The
-- consent, terms and audit rows of the account follow their own policies,
-- now anchored at the erasure.
-- users.unsuspended_at: when a platform admin last lifted the account's
-- suspension (an unverified account goes back to pending_email; its
-- window starts again). Nullable, no default: a catalog-only change.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE users ADD COLUMN unsuspended_at timestamptz;
INSERT INTO public.retention_policies (code, owner_module, target, retention, anchor, method, legal_basis, enabled, description_tr) VALUES
  ('unverified_account', 'identity', 'users', '7 days', 'last_seen_at', 'anonymize', 'Veri minimizasyonu (doğrulanmamış kayıt)', true,
   'E-postası doğrulanmamış hesap; kayıttan, askıdan son çıkarılmadan ya da son doğrulama bağlantısından (hangisi sonraysa) 7 gün sonra anonimleştirilir, e-posta belirteçleri silinir.')
ON CONFLICT (code) DO NOTHING;
COMMIT;
