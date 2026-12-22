-- 000230_blind_index_key_ids.up.sql (BE-313). Which key made a blind index, so
-- that the key can be changed: crypto.Indexer writes the ID of its active key
-- beside the index, the crypto.reindex job looks for the rows that name another
-- one, and `koro keys status` counts them. NULL: CRYPTO_BLIND_INDEX_KEY, the
-- key without an ID, as in every row before this migration.
-- * notification_deliveries.recipient_bidx gets none: nothing searches it, and
--   the rows leave with their retention.
-- * ADR-0008: new nullable columns. The release before this one neither writes
--   nor reads them, and stays right as long as there is one key; the CHECKs are
--   added validated (small tables).
-- * KVKK: key IDs are configuration, no personal data.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE email_suppressions
  ADD COLUMN email_bidx_key text CONSTRAINT email_suppressions_email_bidx_key_chk CHECK (email_bidx_key ~ '^[A-Za-z0-9._-]{1,64}$');
ALTER TABLE legal_parties
  ADD COLUMN tckn_bidx_key text CONSTRAINT legal_parties_tckn_bidx_key_chk
    CHECK (tckn_bidx_key IS NULL OR (tckn_bidx IS NOT NULL AND tckn_bidx_key ~ '^[A-Za-z0-9._-]{1,64}$'));
ALTER TABLE ingest_instagram_withdrawals
  ADD COLUMN account_key_id text CONSTRAINT ingest_instagram_withdrawals_account_key_id_chk
    CHECK (account_key_id ~ '^[A-Za-z0-9._-]{1,64}$');
COMMIT;
