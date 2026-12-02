-- 000193_create_ingest_usage.up.sql (BE-231; 07 §8.2, Q-76). The usage
-- ledger of the ingest module: one row per call of a paid provider (the
-- language model of the pipeline and of the quick import; the Apify runs of
-- the social collection, BE-221/222), with the provider's counts and its
-- cost frozen at the price of the moment (a later price change never
-- rewrites a past month). The admin's collection screens show the month's
-- spend against the cap (INGEST_MONTHLY_SPEND_CAP_USD) and the month's
-- calls from it.
-- * cost_usd_micros: micro-USD (1 USD = 1 000 000), an integer, never a
--   float; INGEST_LLM_PRICES × the tokens, rounded half away from zero.
-- * input_tokens are the uncached input tokens; cache_read_tokens and
--   cache_write_tokens the prompt cache's (each priced at its own rate).
-- * source_id / run_id name the source and the run of a pipeline call (no
--   FK: the runs are purged after 90 days and a sitemap's one-off pages
--   after 30, the ledger outlives both); NULL for a quick import.
-- * No personal data (02 §0.6 "yok"): no user, no org, no text. Append-only
--   for app_rw (no UPDATE); ingest.purge_expired deletes the rows after
--   INGEST_USAGE_RETENTION (400 days: a year of months to compare).
BEGIN;
SET LOCAL lock_timeout = '5s';

CREATE TABLE ingest_usage (
  id                 uuid PRIMARY KEY DEFAULT uuidv7(),
  occurred_at        timestamptz NOT NULL,
  provider           text NOT NULL CONSTRAINT ingest_usage_provider_chk CHECK (provider ~ '^[a-z0-9_]{1,32}$'),
  purpose            text NOT NULL CONSTRAINT ingest_usage_purpose_chk CHECK (purpose IN ('extract','quick_import','social')),
  model              text CONSTRAINT ingest_usage_model_chk CHECK (char_length(model) BETWEEN 1 AND 100),
  source_id          uuid,
  run_id             uuid,
  calls              integer NOT NULL CONSTRAINT ingest_usage_calls_chk CHECK (calls >= 1),
  input_tokens       integer NOT NULL DEFAULT 0 CONSTRAINT ingest_usage_input_tokens_chk CHECK (input_tokens >= 0),
  output_tokens      integer NOT NULL DEFAULT 0 CONSTRAINT ingest_usage_output_tokens_chk CHECK (output_tokens >= 0),
  cache_read_tokens  integer NOT NULL DEFAULT 0 CONSTRAINT ingest_usage_cache_read_tokens_chk CHECK (cache_read_tokens >= 0),
  cache_write_tokens integer NOT NULL DEFAULT 0 CONSTRAINT ingest_usage_cache_write_tokens_chk CHECK (cache_write_tokens >= 0),
  cost_usd_micros    bigint NOT NULL CONSTRAINT ingest_usage_cost_chk CHECK (cost_usd_micros >= 0)
);
CREATE INDEX ingest_usage_occurred_idx ON ingest_usage (occurred_at);
CREATE INDEX ingest_usage_source_idx ON ingest_usage (source_id, occurred_at) WHERE source_id IS NOT NULL;
GRANT SELECT, INSERT, DELETE ON ingest_usage TO app_rw;

COMMIT;
