-- 000230_blind_index_key_ids.down.sql (BE-313). Refused while a row names a key:
-- without the column nobody could tell it from the rows of
-- CRYPTO_BLIND_INDEX_KEY, and the release before this one would not find it.
-- First make that key the active one again (clear CRYPTO_BLIND_INDEX_ACTIVE)
-- and wait for `koro keys status` to show no row under another one.
BEGIN;
SET LOCAL lock_timeout = '5s';
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM email_suppressions WHERE email_bidx_key IS NOT NULL)
     OR EXISTS (SELECT 1 FROM legal_parties WHERE tckn_bidx_key IS NOT NULL)
     OR EXISTS (SELECT 1 FROM ingest_instagram_withdrawals WHERE account_key_id IS NOT NULL) THEN
    RAISE EXCEPTION 'blind indexes of a named key are stored: move them back first (koro keys status)'
      USING ERRCODE = 'restrict_violation';
  END IF;
END $$;
ALTER TABLE ingest_instagram_withdrawals DROP COLUMN account_key_id;
ALTER TABLE legal_parties DROP COLUMN tckn_bidx_key;
ALTER TABLE email_suppressions DROP COLUMN email_bidx_key;
COMMIT;
